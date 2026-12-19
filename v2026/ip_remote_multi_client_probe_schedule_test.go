package connect

// The probe pass schedule the prober loop and ProbeAllExits share
// (probePassSchedule): the action during a sweep adds passes only for exits
// that have none, drops none of the sweep's, and every pass ends with the
// multi client and is joined on close.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A ProbeAllExits during a prober sweep, while the sweep's passes are in
// flight and queued, schedules the exits the sweep left out and none of the
// sweep's again. Every exit then gets exactly one pass, the sweep's queued
// passes included, with at most ProberConcurrency on the wire at a time; a
// prober scan while they wait doubles none of them.
//
// Real passes against exits that accept sends and never answer, so each pass
// asks its dns and tcp questions and records one failed pass in the exit's
// qualification record; the clock is synctest's.
func TestProbeAllExitsDuringAProberSweepDropsNoProbe(t *testing.T) {
	// Initialize the process-wide pool worker outside the synctest bubble.
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		parent, _, _ := probeTestParent(t)
		log := newRecordingLogger()
		parent.ctx = ctx
		parent.log = log
		parent.proberWake = make(chan struct{}, 1)
		parent.settings.ProviderProbe = true
		parent.settings.ProbeSampleHostCount = 4
		parent.settings.ProberJoinDelay = time.Millisecond
		parent.settings.ProberScanMaxInterval = time.Hour
		concurrency := parent.settings.ProberConcurrency
		window := &multiClientWindow{clients: map[Id]*multiClientChannel{}}
		parent.windows = map[WindowType]*multiClientWindow{WindowTypeQuality: window}

		newExit := func() *multiClientChannel {
			client := probeTestChannel(parent.settings)
			client.ctx = ctx
			client.args.ClientId = NewId()
			client.args.Destination = RequireMultiHopId(NewId())
			client.qualificationRefreshFunc = parent.recordProbePass
			window.clients[client.args.ClientId] = client
			return client
		}
		// never probed: the sweep's, more than one round of the semaphore
		sweepExits := []*multiClientChannel{}
		for range concurrency + 2 {
			sweepExits = append(sweepExits, newExit())
		}
		// freshly qualified: the sweep leaves them out, the action does not
		freshExits := []*multiClientChannel{}
		for range 2 {
			exit := newExit()
			parent.recordProbePass(exit.probeDestination())
			freshExits = append(freshExits, exit)
		}
		passIndex := func(exit *multiClientChannel) int {
			_, _, index := parent.qualificationSnapshot(exit.probeDestination())
			return index
		}
		// the exits with a probe flow registered: a pass on the wire
		activeExits := func() map[*multiClientChannel]bool {
			parent.stateLock.Lock()
			defer parent.stateLock.Unlock()
			active := map[*multiClientChannel]bool{}
			for _, update := range parent.ip4PathUpdates {
				if update.isProbe() {
					active[update.client.Load()] = true
				}
			}
			for _, update := range parent.ip6PathUpdates {
				if update.isProbe() {
					active[update.client.Load()] = true
				}
			}
			return active
		}

		stop := startProberForTest(parent, cancel)
		defer func() {
			stop()
			synctest.Wait()
		}()
		parent.wakeProber()
		time.Sleep(parent.settings.ProberJoinDelay)
		synctest.Wait()
		if active := len(activeExits()); active != concurrency {
			t.Fatalf("the sweep has %d passes on the wire, want %d", active, concurrency)
		}

		// the action during the sweep: only the exits the sweep left out
		if scheduled := parent.ProbeAllExits(); scheduled != len(freshExits) {
			t.Fatalf("ProbeAllExits during the sweep scheduled %d exits, want the %d without a pass", scheduled, len(freshExits))
		}
		synctest.Wait()
		if active := len(activeExits()); active != concurrency {
			t.Fatalf("after ProbeAllExits %d passes are on the wire, want %d", active, concurrency)
		}

		// a scan while every exit has a pass waiting schedules nothing
		parent.wakeProber()
		time.Sleep(parent.settings.ProberJoinDelay)
		synctest.Wait()
		if sweeps := len(log.linesWith("event=probe_sweep ")); sweeps != 1 {
			t.Fatalf("%d sweeps scheduled passes, want only the first: %v", sweeps, log.lines())
		}

		// every pass runs its course, ProberConcurrency at a time
		passTime := 2 * parent.reliabilitySettings().ProbeTimeout
		rounds := (len(sweepExits) + len(freshExits) + concurrency - 1) / concurrency
		for range rounds + 1 {
			time.Sleep(passTime / 2)
			synctest.Wait()
			if active := len(activeExits()); concurrency < active {
				t.Fatalf("%d passes on the wire, want at most ProberConcurrency %d", active, concurrency)
			}
			time.Sleep(passTime / 2)
			synctest.Wait()
		}
		if active := len(activeExits()); active != 0 {
			t.Fatalf("%d passes still on the wire after %d rounds", active, rounds+1)
		}
		for i, exit := range sweepExits {
			if index := passIndex(exit); index != 1 {
				t.Errorf("sweep exit %d had %d passes, want exactly 1", i, index)
			}
		}
		for i, exit := range freshExits {
			// its one earlier pass and the action's
			if index := passIndex(exit); index != 2 {
				t.Errorf("fresh exit %d had %d passes, want exactly 2", i, index)
			}
		}
		results := log.linesWith("event=probe_sweep_result ")
		if len(results) != 1 {
			t.Fatalf("%d sweep results, want 1: %v", len(results), log.lines())
		}
		want := fmt.Sprintf("skipped=0 scheduled=%d", len(sweepExits))
		if !strings.Contains(results[0], want) {
			t.Errorf("the sweep result is %q, want every scheduled pass run (%s)", results[0], want)
		}
	})
}

// Closing the schedule, as Close does, refuses later passes; the queued ones
// end with the multi client's context without running; and Done, which
// CloseAndWait joins, closes only once the pass in flight has ended.
func TestProbePassesEndWithTheMultiClientAndJoinOnClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		exitCount := 3
		window := &multiClientWindow{
			ctx:     ctx,
			clients: map[Id]*multiClientChannel{},
		}
		for i := range exitCount {
			window.clients[Id{byte(i + 1)}] = &multiClientChannel{ctx: ctx}
		}
		release := make(chan struct{})
		var startedCount atomic.Int32
		var releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(release) })
		mc := &RemoteUserNatMultiClient{
			ctx:      ctx,
			cancel:   cancel,
			log:      NewNoopLogger(),
			settings: &MultiClientSettings{ProviderProbe: true, ProberConcurrency: 1},
			windows:  map[WindowType]*multiClientWindow{WindowTypeQuality: window},
			// the pass in flight holds until released, whatever the context
			probePassFunc: func(client *multiClientChannel) {
				startedCount.Add(1)
				<-release
			},
		}

		if scheduled := mc.ProbeAllExits(); scheduled != exitCount {
			t.Fatalf("scheduled %d exits, want %d", scheduled, exitCount)
		}
		synctest.Wait()
		if started := startedCount.Load(); started != 1 {
			t.Fatalf("%d passes started, want 1 at ProberConcurrency 1", started)
		}

		schedule := mc.probePasses()
		schedule.close()
		if scheduled := mc.ProbeAllExits(); scheduled != 0 {
			t.Errorf("a closed schedule admitted %d passes", scheduled)
		}
		cancel()
		synctest.Wait()
		if started := startedCount.Load(); started != 1 {
			t.Errorf("%d passes started after the multi client ended, want only the 1 in flight", started)
		}
		if goroutines := memoryBoundBubbleGoroutines("(*RemoteUserNatMultiClient).ProbeAllExits.func1"); goroutines != 1 {
			t.Errorf("%d pass goroutines remain after cancel, want the 1 in flight", goroutines)
		}
		select {
		case <-schedule.Done():
			t.Fatal("the schedule finished while a pass was in flight")
		default:
		}

		releaseOnce.Do(func() { close(release) })
		synctest.Wait()
		select {
		case <-schedule.Done():
		default:
			t.Fatal("the schedule did not finish after its last pass ended")
		}
		if goroutines := memoryBoundBubbleGoroutines("(*RemoteUserNatMultiClient).ProbeAllExits.func1"); goroutines != 0 {
			t.Errorf("%d pass goroutines remain after the join", goroutines)
		}
	})
}
