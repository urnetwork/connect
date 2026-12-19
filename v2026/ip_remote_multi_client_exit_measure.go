package connect

// An active latency pass over the exits of every window (the sdk's speed
// check, the Advanced editor's "Test connected providers"): each exit is sent
// a few timed pings (protocol.IpPing, receipt only) one after another, and the
// time to each one's transfer receipt is its round trip through the exit.
// The median is the exit's latency and the mean distance from it the jitter.
// Beside them each exit reports the throughput connect measured from its
// traffic (exitMetricsSnapshot's goodput): a pass sends too little to measure
// speed, and an exit that carried nothing has none to report.
//
// The pass never judges an exit: a lost ping is counted, not convicted, and
// nothing about the window changes. Exits are measured a few at a time
// (ExitMeasureSettings.Concurrency), each with its pings in sequence, so a
// pass adds at most that many small messages in flight. An observer hears each
// exit as its pings start and as its measurement completes
// (MeasureExitsObserved), for a view that shows the pass as it goes.

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

type ExitMeasureSettings struct {
	// Timed round trips per exit. The median of 5 shrugs off one slow
	// receipt. Non-positive sends none.
	SampleCount int
	// The longest one round trip may take before it counts as lost. 5s is the
	// window's own ping write budget class. Non-positive waits for the pass's
	// context only.
	SampleTimeout time.Duration
	// How many exits are measured at once. 4 keeps a full window's pass to a
	// few seconds without a burst. Non-positive measures one at a time.
	Concurrency int
}

func DefaultExitMeasureSettings() *ExitMeasureSettings {
	return &ExitMeasureSettings{
		SampleCount:   5,
		SampleTimeout: 5 * time.Second,
		Concurrency:   4,
	}
}

// One exit's measurement.
type ExitMeasurement struct {
	// the exit's provider: the destination's egress client id
	ProviderClientId Id
	// round trips that came back, and that did not
	SampleCount int
	LostCount   int
	// the median round trip and the mean distance from it, in milliseconds;
	// meaningful only when SampleCount is positive
	LatencyMillis float64
	JitterMillis  float64
	// what the exit carried, in bytes per second, as the scorer measured it
	// from traffic; 0 for an exit that carried nothing
	GoodputBytesPerSecond float64
}

// What a measurement of the exits reports as it goes. Each function is
// called on the measuring goroutine of the exit, with no lock held, and may be
// nil.
type ExitMeasureObserver struct {
	// the exit's pings start
	Started func(providerClientId Id)
	// the exit's measurement completed, as MeasureExits returns it
	Measured func(measurement *ExitMeasurement)
	// one more of the exit's pings is done, answered or not: doneCount of
	// sampleCount
	Sampled func(providerClientId Id, doneCount int, sampleCount int)
}

// Measures every exit in the windows once (see the file comment) and returns
// one measurement per exit, ordered by provider client id. Blocks until every
// exit's pings are answered, lost or ctx is done; an exit ctx interrupts
// reports the round trips it completed.
func (self *RemoteUserNatMultiClient) MeasureExits(ctx context.Context, settings *ExitMeasureSettings) []*ExitMeasurement {
	return self.MeasureExitsObserved(ctx, settings, nil)
}

// MeasureExits with an observer of each exit's start and measurement. A nil
// observer observes nothing.
func (self *RemoteUserNatMultiClient) MeasureExitsObserved(
	ctx context.Context,
	settings *ExitMeasureSettings,
	observer *ExitMeasureObserver,
) []*ExitMeasurement {
	if self == nil {
		return nil
	}
	if observer == nil {
		observer = &ExitMeasureObserver{}
	}
	if settings == nil {
		settings = DefaultExitMeasureSettings()
	}
	clients := []*multiClientChannel{}
	for _, window := range self.windows {
		if window == nil {
			continue
		}
		for _, client := range window.unorderedClients() {
			if !client.IsDone() {
				clients = append(clients, client)
			}
		}
	}

	concurrency := max(1, settings.Concurrency)
	sem := make(chan struct{}, concurrency)
	measurements := make([]*ExitMeasurement, len(clients))
	var wait sync.WaitGroup
	for i, client := range clients {
		wait.Add(1)
		go HandleError(func() {
			defer wait.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				measurements[i] = self.exitMeasurement(client, nil, settings.SampleCount)
				if observer.Measured != nil {
					observer.Measured(measurements[i])
				}
				return
			}
			defer func() { <-sem }()
			if observer.Started != nil {
				observer.Started(client.providerClientId())
			}
			var sampled func(doneCount int)
			if observer.Sampled != nil {
				providerClientId := client.providerClientId()
				sampled = func(doneCount int) {
					observer.Sampled(providerClientId, doneCount, settings.SampleCount)
				}
			}
			measurements[i] = self.exitMeasurement(client, self.measureExitRoundTrips(ctx, client, settings, sampled), settings.SampleCount)
			if observer.Measured != nil {
				observer.Measured(measurements[i])
			}
		})
	}
	wait.Wait()

	measurements = slices.DeleteFunc(measurements, func(measurement *ExitMeasurement) bool {
		return measurement == nil
	})
	slices.SortFunc(measurements, func(a *ExitMeasurement, b *ExitMeasurement) int {
		return a.ProviderClientId.Cmp(b.ProviderClientId)
	})
	self.logAction("measure_exits", "exits", len(measurements))
	return measurements
}

// The exit's round trips: sampleCount pings in sequence, each timed to its
// receipt. A ping that is refused, fails or outlasts SampleTimeout is left out.
// sampled, when set, hears the count of pings done after each one.
func (self *RemoteUserNatMultiClient) measureExitRoundTrips(
	ctx context.Context,
	client *multiClientChannel,
	settings *ExitMeasureSettings,
	sampled func(doneCount int),
) []time.Duration {
	send := client.measureSendForTest
	if send == nil {
		send = func(timeout time.Duration, ackCallback func(error)) (bool, error) {
			return client.SendDetailedMessage(&protocol.IpPing{ReceiptOnly: true}, timeout, ackCallback)
		}
	}
	roundTrips := []time.Duration{}
	for i := range max(0, settings.SampleCount) {
		if ctx.Err() != nil {
			break
		}
		if !self.measureExitRoundTrip(ctx, client, settings, send, &roundTrips) {
			return roundTrips
		}
		if sampled != nil {
			sampled(i + 1)
		}
	}
	return roundTrips
}

// One timed ping of the exit, its round trip added when answered. Returns
// false when the exit ended.
func (self *RemoteUserNatMultiClient) measureExitRoundTrip(
	ctx context.Context,
	client *multiClientChannel,
	settings *ExitMeasureSettings,
	send func(timeout time.Duration, ackCallback func(error)) (bool, error),
	roundTrips *[]time.Duration,
) bool {
	// one buffered result: a receipt after the wait gave up finishes without
	// a goroutine waiting on it
	done := make(chan error, 1)
	startTime := time.Now()
	ackCallback := func(err error) {
		select {
		case done <- err:
		default:
		}
	}
	if success, err := send(settings.SampleTimeout, ackCallback); !success || err != nil {
		return true
	}
	var timeout <-chan time.Time
	if 0 < settings.SampleTimeout {
		timeout = time.After(settings.SampleTimeout)
	}
	select {
	case err := <-done:
		if err == nil {
			*roundTrips = append(*roundTrips, time.Since(startTime))
		}
	case <-timeout:
	case <-ctx.Done():
	case <-client.ctx.Done():
		return false
	}
	return true
}

// The measurement of the exit's round trips, with its goodput.
func (self *RemoteUserNatMultiClient) exitMeasurement(client *multiClientChannel, roundTrips []time.Duration, sampleCount int) *ExitMeasurement {
	measurement := &ExitMeasurement{
		ProviderClientId: client.providerClientId(),
		SampleCount:      len(roundTrips),
		LostCount:        max(0, sampleCount-len(roundTrips)),
	}
	measurement.LatencyMillis, measurement.JitterMillis = roundTripLatency(roundTrips)
	// packetStats is set at construction; a bare fixture channel has none
	if client.packetStats != nil {
		if metrics := exitMetricsSnapshot(client, 0); !math.IsNaN(metrics.GoodputBytesPerSec) {
			measurement.GoodputBytesPerSecond = metrics.GoodputBytesPerSec
		}
	}
	return measurement
}

// The median round trip and the mean absolute distance from it, in
// milliseconds; both 0 for none.
func roundTripLatency(roundTrips []time.Duration) (latencyMillis float64, jitterMillis float64) {
	if len(roundTrips) == 0 {
		return 0, 0
	}
	millis := make([]float64, 0, len(roundTrips))
	for _, roundTrip := range roundTrips {
		millis = append(millis, float64(roundTrip)/float64(time.Millisecond))
	}
	slices.Sort(millis)
	n := len(millis)
	if n%2 == 1 {
		latencyMillis = millis[n/2]
	} else {
		latencyMillis = (millis[n/2-1] + millis[n/2]) / 2
	}
	for _, m := range millis {
		jitterMillis += math.Abs(m - latencyMillis)
	}
	jitterMillis /= float64(n)
	return latencyMillis, jitterMillis
}
