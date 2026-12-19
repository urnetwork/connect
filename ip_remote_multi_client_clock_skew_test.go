package connect

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// A window that cannot reach the platform on a device whose clock is measured
// wrong names the clock (device-clock-wrong), with the same hold as
// platform-unreachable, so the app asks the user to set the clock instead of
// offering a connection region. Before, it said platform-unreachable, and
// every app offered "Can't reach URnetwork".
func TestWindowStallNamesWrongDeviceClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		log := newRecordingLogger()
		window, up, down := holdTestWindow(ctx, log)
		clock := NewPlatformClock(nil)
		settings := *window.settings
		settings.PlatformClock = clock
		window.settings = &settings

		// a right clock, or none measured: platform-unreachable
		down()
		AssertEqual(t, window.stallReason(), WindowStallPlatformUnreachable)

		// the window clients measured the device 8 hours fast
		sendTime := time.Now()
		clock.Observe(time.Now().Add(-8*time.Hour), time.Millisecond, sendTime, time.Now())
		AssertEqual(t, window.stallReason(), WindowStallDeviceClockWrong)

		// held as platform-unreachable is, then published
		window.publishStallStatus()
		AssertEqual(t, window.monitor.WindowExpandEvent().Reason, WindowStallEvaluating)
		time.Sleep(settings.WindowPlatformUnreachableHold)
		synctest.Wait()
		window.publishStallStatus()
		AssertEqual(t, window.monitor.WindowExpandEvent().Reason, WindowStallDeviceClockWrong)

		// the platform failures' diagnosis names it too, with the transports up
		up()
		window.recordEvaluationFailure(windowFailurePlatform, nil)
		AssertEqual(t, window.stallReason(), WindowStallDeviceClockWrong)

		// a diagnosis that is not about reaching the platform keeps its name
		for range 3 {
			window.recordEvaluationFailure(windowFailureProvider, nil)
		}
		AssertEqual(t, window.stallReason(), WindowStallProvidersUnresponsive)
		cancel()
	})
}

// The connection's reason names the clock when every trying window cannot
// reach the platform and any names the clock; one window that still works
// keeps it off, as it keeps platform-unreachable off.
func TestMergedMonitorNamesWrongDeviceClock(t *testing.T) {
	quality := NewRemoteUserNatMultiClientMonitorWithDefaults()
	speed := NewRemoteUserNatMultiClientMonitorWithDefaults()
	merged := NewMergedMultiClientMonitor([]MultiClientMonitor{quality, speed})
	quality.AddWindowExpandEvent(false, 4, false)
	speed.AddWindowExpandEvent(false, 1, false)

	quality.SetStallStatus(WindowStallDeviceClockWrong, false)
	speed.SetStallStatus(WindowStallPlatformUnreachable, false)
	AssertEqual(t, merged.WindowExpandEvent().Reason, WindowStallDeviceClockWrong)

	speed.SetStallStatus(WindowStallDeviceClockWrong, false)
	AssertEqual(t, merged.WindowExpandEvent().Reason, WindowStallDeviceClockWrong)

	speed.SetStallStatus(WindowStallProvidersUnresponsive, false)
	AssertEqual(t, merged.WindowExpandEvent().Reason, WindowStallProvidersUnresponsive)
}
