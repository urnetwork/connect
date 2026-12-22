package main

import (
	"fmt"
	"sync"
	"time"

	"github.com/urnetwork/connect/extender"
)

// How often one kind of repeating event of the extender is logged at most.
const extenderEventLogInterval = time.Minute

// extenderEventLog logs events that can repeat without end, such as a refused
// connection, at a bounded rate: the first of a kind at once, and then one line
// at the end of each interval for all that followed in it. An interval with none
// ends the run, so the next one is a first again.
//
// Safe for concurrent use: the events arrive on the goroutines of the
// connections they are about.
type extenderEventLog struct {
	interval  time.Duration
	printLine func(line string)

	stateLock sync.Mutex
	closed    bool
	kinds     map[string]*extenderEventKind
}

// One kind that was logged within the last interval.
type extenderEventKind struct {
	// the events since the last line, and what the last of them logs as
	count int64
	line  func(count int64) string
	// ends the interval
	timer *time.Timer
}

func newExtenderEventLog(interval time.Duration, printLine func(line string)) *extenderEventLog {
	return &extenderEventLog{
		interval:  interval,
		printLine: printLine,
		kinds:     map[string]*extenderEventKind{},
	}
}

// Takes one event of a kind. line makes the log line for the events since the
// last one, or an empty string for none. It is called under the log's lock, so
// one at a time, and must not log.
func (self *extenderEventLog) event(kind string, line func(count int64) string) {
	self.print(func() string {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closed {
			return ""
		}
		if eventKind := self.kinds[kind]; eventKind != nil {
			eventKind.count += 1
			eventKind.line = line
			return ""
		}
		self.kinds[kind] = &extenderEventKind{
			timer: time.AfterFunc(self.interval, func() {
				self.intervalEnded(kind)
			}),
		}
		return line(1)
	}())
}

func (self *extenderEventLog) intervalEnded(kind string) {
	self.print(func() string {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		eventKind := self.kinds[kind]
		if self.closed || eventKind == nil {
			return ""
		}
		if eventKind.count == 0 {
			delete(self.kinds, kind)
			return ""
		}
		line := eventKind.line(eventKind.count)
		eventKind.count = 0
		eventKind.timer.Reset(self.interval)
		return line
	}())
}

func (self *extenderEventLog) print(line string) {
	if line != "" {
		self.printLine(line)
	}
}

// Ends every interval. Nothing is logged after.
func (self *extenderEventLog) close() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.closed = true
	for _, eventKind := range self.kinds {
		eventKind.timer.Stop()
	}
	clear(self.kinds)
}

// Sets what the extender's server tells of refused connections and of failures,
// neither of which it logs itself. It tells no client's address in either
// (extender.ExtenderSettings), so no line has one.
func (self *extenderEventLog) configureServer(
	settings *extender.ExtenderSettings,
	connectionStats func() extender.ExtenderConnectionStats,
) {
	// read and written under the log's lock
	var loggedStats extender.ExtenderConnectionStats
	settings.ConnectionRefusedHandler = func() {
		self.event("connection refused", func(int64) string {
			stats := connectionStats()
			line := extenderConnectionRefusedLine(loggedStats, stats)
			loggedStats = stats
			return line
		})
	}
	settings.ErrorHandler = func(stage string, err error) {
		switch stage {
		case extender.ExtenderErrorStageAdmissionSubnets,
			extender.ExtenderErrorStageAdmissionSource,
			extender.ExtenderErrorStageProxyLimit:
			// a refusal by a limit, which has a line with its counts
			return
		}
		self.event(stage, func(count int64) string {
			return fmt.Sprintf("extender %s: %s, %d since the last line", stage, err, count)
		})
	}
}

// What the connection limits refused between two readings as a log line (A9),
// by the limit that refused, with the connections open at the second. Empty
// when they refused nothing.
func extenderConnectionRefusedLine(previous extender.ExtenderConnectionStats, stats extender.ExtenderConnectionStats) string {
	refused := previous
	refused.OpenCount, refused.ProxyOpenCount = stats.OpenCount, stats.ProxyOpenCount
	if refused == stats {
		return ""
	}
	return fmt.Sprintf(
		"extender connections: refused %d by source, %d by total, %d at accept, %d by proxy source, %d by proxy total, "+
			"%d by measurement subnet since the last line; %d open, %d proxied",
		stats.RefusedBySourceCount-previous.RefusedBySourceCount,
		stats.RefusedByTotalCount-previous.RefusedByTotalCount,
		stats.RefusedAtAcceptCount-previous.RefusedAtAcceptCount,
		stats.ProxyRefusedBySourceCount-previous.ProxyRefusedBySourceCount,
		stats.ProxyRefusedByTotalCount-previous.ProxyRefusedByTotalCount,
		stats.MeasurementRefusedBySubnetCount-previous.MeasurementRefusedBySubnetCount,
		stats.OpenCount,
		stats.ProxyOpenCount,
	)
}
