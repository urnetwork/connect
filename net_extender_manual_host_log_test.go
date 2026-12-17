package connect

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// Bounds a run whose line never comes. A passing run sees its line at once.
const testingFoundLogWatchdogTimeout = 10 * time.Second

// A recording logger that closes found once it has recorded a line with
// substring, so a test waits on the line rather than polling for it.
type testingFoundLogger struct {
	*recordingLogger
	substring string
	found     chan struct{}
	foundOnce sync.Once
}

func newTestingFoundLogger(substring string) *testingFoundLogger {
	return &testingFoundLogger{
		recordingLogger: newRecordingLogger(),
		substring:       substring,
		found:           make(chan struct{}),
	}
}

func (self *testingFoundLogger) Infof(format string, args ...any) {
	self.recordingLogger.Infof(format, args...)
	if 0 < len(self.linesWith(self.substring)) {
		self.foundOnce.Do(func() {
			close(self.found)
		})
	}
}

// A manual extender host is a name the person entered, and the device looks it
// up. At the default level its failure used to be logged with the host, and
// with the resolver's error, which names the host again; the device's log
// names neither now (owner, 2026-12-08: "Mask them everywhere").
func TestExtenderManualHostErrorLogNamesNoHostByDefault(t *testing.T) {
	host := "synthetic-manual-extender.com"
	log := newTestingFoundLogger("[extender]manual host")
	clock := newTestClock()
	newTestExtenderNetworkClient(t, clock, func(settings *ExtenderNetworkClientSettings) {
		settings.Log = log
		settings.ManualHosts = []string{host}
		settings.ResolveDns = func(ctx context.Context, name string) ([]netip.Addr, error) {
			if name == host {
				return nil, fmt.Errorf("lookup %s on 192.0.2.53:53: no such host", name)
			}
			return []netip.Addr{netip.MustParseAddr("192.0.2.61")}, nil
		}
	})

	select {
	case <-log.found:
	case <-time.After(testingFoundLogWatchdogTimeout):
		t.Fatalf("the manual host's failure was never logged (lines %q)", log.lines())
	}
	for _, line := range log.linesWith("[extender]manual host") {
		if strings.Contains(line, host) || strings.Contains(line, "synthetic-manual-extender") {
			t.Errorf("at the default level, the log names the manual host: %q", line)
		}
		if !strings.Contains(line, "no such host") {
			t.Errorf("the line lost the resolver's reason: %q", line)
		}
	}
}
