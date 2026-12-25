// The prober's checks step aside for what an app is opening.
//
// A check of an exit asks for many names and then opens connections, on the line
// that a page needs for its first byte. So before each of its two stages a check
// of the prober waits while an app is opening something: until none has opened a
// connection or asked for a name for ProberAppQuietTimeout. A sweep's checks
// step aside until ProberStepAsideTimeout after its scan at most, so on a device
// whose apps never rest they go on that much later, and on one that nobody uses
// no later. Nothing of an app waits for a check. A check that a person asked for
// (ProbeAllExits) doesn't step aside itself, but it needs a turn as every check
// does (ProberConcurrency), and while a sweep's checks step aside with all of
// them it waits for the first that ends.
package connect

import "time"

// scheduledProbePass is what a check that the prober scheduled knows of its
// sweep.
type scheduledProbePass struct {
	// when the exit last proved out, as of the scan
	previousQualification time.Time
	// until when the check steps aside
	stepAsideUntil time.Time
}

// noteAppOpening records that an app opened a connection or asked for a name now.
func (self *RemoteUserNatMultiClient) noteAppOpening(now time.Time) {
	self.appOpeningTime.Store(int64(monotonicTimeOf(now)))
}

// stepAside waits while an app is opening something, at most until the given
// time, and ends early with the exit or the multi client.
func (self *RemoteUserNatMultiClient) stepAside(client *multiClientChannel, until time.Time) {
	var clientDone <-chan struct{}
	if client.ctx != nil {
		clientDone = client.ctx.Done()
	}
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		openingTime := self.appOpeningTime.Load()
		if openingTime == 0 {
			return
		}
		now := time.Now()
		quiet := time.Duration(monotonicTimeOf(now) - monotonicTime(openingTime))
		wait := min(self.settings.ProberAppQuietTimeout-quiet, until.Sub(now))
		if wait <= 0 {
			return
		}
		select {
		case <-self.ctx.Done():
			return
		case <-clientDone:
			return
		case <-resetOrCreateTimer(&timer, wait):
		}
	}
}
