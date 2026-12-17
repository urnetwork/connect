package connect

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

// The latency of a round trip set: the median, and the mean distance from it.
func TestRoundTripLatencyIsTheMedian(t *testing.T) {
	cases := []struct {
		roundTrips []time.Duration
		latency    float64
		jitter     float64
	}{
		{roundTrips: nil, latency: 0, jitter: 0},
		{roundTrips: []time.Duration{40 * time.Millisecond}, latency: 40, jitter: 0},
		{roundTrips: []time.Duration{50 * time.Millisecond, 10 * time.Millisecond, 30 * time.Millisecond}, latency: 30, jitter: 40.0 / 3},
		{roundTrips: []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond, 100 * time.Millisecond}, latency: 25, jitter: (15 + 5 + 5 + 75) / 4.0},
	}
	for _, c := range cases {
		latency, jitter := roundTripLatency(c.roundTrips)
		if latency != c.latency || jitter != c.jitter {
			t.Errorf("%v: %v %v, want %v %v", c.roundTrips, latency, jitter, c.latency, c.jitter)
		}
	}
}

// One pass measures every live exit of every window by its provider: an
// answered ping counts, a lost or refused one does not, and nothing else about
// the window changes.
func TestMeasureExitsTimesEveryExit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultMultiClientSettings()
	settings.Log = NewNoopLogger()
	quality := capabilityTestWindow(ctx, nil, settings, WindowTypeQuality)
	speed := capabilityTestWindow(ctx, nil, settings, WindowTypeSpeed)

	answering := familyTestChannel(t, ctx, settings, IpFamilyV4Only)
	answering.measureSendForTest = func(timeout time.Duration, ackCallback func(error)) (bool, error) {
		ackCallback(nil)
		return true, nil
	}
	refusing := familyTestChannel(t, ctx, settings, IpFamilyV4Only)
	refusing.measureSendForTest = func(time.Duration, func(error)) (bool, error) {
		return false, nil
	}
	silent := familyTestChannel(t, ctx, settings, IpFamilyV4Only)
	silent.measureSendForTest = func(time.Duration, func(error)) (bool, error) {
		return true, nil
	}
	quality.clients[answering.ClientId()] = answering
	quality.clients[refusing.ClientId()] = refusing
	speed.clients[silent.ClientId()] = silent
	parent := capabilityTestParent(ctx, cancel, nil, settings, map[WindowType]*multiClientWindow{
		WindowTypeQuality: quality,
		WindowTypeSpeed:   speed,
	})

	measureSettings := DefaultExitMeasureSettings()
	measureSettings.SampleCount = 3
	measureSettings.SampleTimeout = 50 * time.Millisecond
	measurements := parent.MeasureExits(ctx, measureSettings)
	if len(measurements) != 3 {
		t.Fatalf("%d measurements", len(measurements))
	}
	if !slices.IsSortedFunc(measurements, func(a *ExitMeasurement, b *ExitMeasurement) int {
		return a.ProviderClientId.Cmp(b.ProviderClientId)
	}) {
		t.Fatal("not ordered by provider")
	}
	byProvider := map[Id]*ExitMeasurement{}
	for _, measurement := range measurements {
		byProvider[measurement.ProviderClientId] = measurement
	}
	cases := []struct {
		name    string
		channel *multiClientChannel
		samples int
		lost    int
	}{
		{name: "answering", channel: answering, samples: 3, lost: 0},
		{name: "refusing", channel: refusing, samples: 0, lost: 3},
		{name: "silent", channel: silent, samples: 0, lost: 3},
	}
	for _, c := range cases {
		measurement := byProvider[c.channel.Destination().Tail()]
		if measurement == nil {
			t.Fatalf("%s: not measured by its provider", c.name)
		}
		if measurement.SampleCount != c.samples || measurement.LostCount != c.lost {
			t.Fatalf("%s: %d samples, %d lost", c.name, measurement.SampleCount, measurement.LostCount)
		}
		if c.samples == 0 && measurement.LatencyMillis != 0 {
			t.Fatalf("%s: a latency with no round trip", c.name)
		}
		if c.channel.IsDone() {
			t.Fatalf("%s: the pass ended the exit", c.name)
		}
	}

	// a canceled pass measures nothing more and returns
	canceled, cancelPass := context.WithCancel(ctx)
	cancelPass()
	for _, measurement := range parent.MeasureExits(canceled, measureSettings) {
		if measurement.SampleCount != 0 {
			t.Fatal("a canceled pass sent pings")
		}
	}
}

// The exit readout carries the scorer's round trip, jitter and goodput, with
// an unmeasured exit reporting not ok rather than a zero that reads as best.
func TestExitsReportTheScorersLatency(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultMultiClientSettings()
	settings.Log = NewNoopLogger()
	quality := capabilityTestWindow(ctx, nil, settings, WindowTypeQuality)
	measured := familyTestChannel(t, ctx, settings, IpFamilyV4Only)
	measured.addSendRttSample(20 * time.Millisecond)
	measured.addSendRttSample(40 * time.Millisecond)
	unmeasured := familyTestChannel(t, ctx, settings, IpFamilyV4Only)
	quality.clients[measured.ClientId()] = measured
	quality.clients[unmeasured.ClientId()] = unmeasured
	parent := capabilityTestParent(ctx, cancel, nil, settings, map[WindowType]*multiClientWindow{
		WindowTypeQuality: quality,
	})

	exits := parent.Exits()
	if len(exits) != 2 {
		t.Fatalf("%d exits", len(exits))
	}
	for _, exit := range exits {
		switch exit.ProviderClientId {
		case measured.Destination().Tail():
			rtt, jitter, _, _ := measured.rttEwmaSnapshot()
			if !exit.RttOk || !exit.JitterOk || exit.RttMillis != rtt || exit.JitterMillis != jitter {
				t.Fatalf("measured exit %+v", exit)
			}
		case unmeasured.Destination().Tail():
			if exit.RttOk || exit.JitterOk || exit.RttMillis != 0 || exit.JitterMillis != 0 {
				t.Fatalf("unmeasured exit %+v", exit)
			}
		default:
			t.Fatalf("an exit of no provider: %+v", exit)
		}
		if exit.GoodputBytesPerSecond != 0 {
			t.Fatalf("goodput with no traffic: %+v", exit)
		}
	}
}

// The observer hears each exit start, each of its pings done, answered or not,
// and then its measurement, the same one the pass returns.
func TestMeasureExitsObservedReportsEachExit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultMultiClientSettings()
	settings.Log = NewNoopLogger()
	quality := capabilityTestWindow(ctx, nil, settings, WindowTypeQuality)
	answering := familyTestChannel(t, ctx, settings, IpFamilyV4Only)
	answering.measureSendForTest = func(timeout time.Duration, ackCallback func(error)) (bool, error) {
		ackCallback(nil)
		return true, nil
	}
	refusing := familyTestChannel(t, ctx, settings, IpFamilyV4Only)
	refusing.measureSendForTest = func(time.Duration, func(error)) (bool, error) {
		return false, nil
	}
	quality.clients[answering.ClientId()] = answering
	quality.clients[refusing.ClientId()] = refusing
	parent := capabilityTestParent(ctx, cancel, nil, settings, map[WindowType]*multiClientWindow{
		WindowTypeQuality: quality,
	})

	var stateLock sync.Mutex
	events := map[Id][]string{}
	observed := map[Id]*ExitMeasurement{}
	observer := &ExitMeasureObserver{
		Started: func(providerClientId Id) {
			stateLock.Lock()
			defer stateLock.Unlock()
			events[providerClientId] = append(events[providerClientId], "started")
		},
		Measured: func(measurement *ExitMeasurement) {
			stateLock.Lock()
			defer stateLock.Unlock()
			events[measurement.ProviderClientId] = append(events[measurement.ProviderClientId], "measured")
			observed[measurement.ProviderClientId] = measurement
		},
		Sampled: func(providerClientId Id, doneCount int, sampleCount int) {
			stateLock.Lock()
			defer stateLock.Unlock()
			events[providerClientId] = append(events[providerClientId], fmt.Sprintf("%d/%d", doneCount, sampleCount))
		},
	}
	measureSettings := DefaultExitMeasureSettings()
	measureSettings.SampleCount = 2
	measureSettings.SampleTimeout = 50 * time.Millisecond
	measurements := parent.MeasureExitsObserved(ctx, measureSettings, observer)
	if len(measurements) != 2 {
		t.Fatalf("%d measurements", len(measurements))
	}
	stateLock.Lock()
	defer stateLock.Unlock()
	for _, measurement := range measurements {
		if got := events[measurement.ProviderClientId]; !slices.Equal(got, []string{"started", "1/2", "2/2", "measured"}) {
			t.Fatalf("events %v", got)
		}
		if observed[measurement.ProviderClientId] != measurement {
			t.Fatal("the observer heard another measurement than the pass returned")
		}
	}
	if answered := observed[answering.Destination().Tail()]; answered == nil || answered.SampleCount != 2 {
		t.Fatalf("answering: %+v", answered)
	}
	if refused := observed[refusing.Destination().Tail()]; refused == nil || refused.SampleCount != 0 || refused.LostCount != 2 {
		t.Fatalf("refusing: %+v", refused)
	}
}
