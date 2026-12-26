package connect

import (
	"slices"
	"strings"
	"time"
)

// When an activation offers the webrtc carrier (EXTENDER.md G3, S8).
//
// The operator's webrtc test reaches the extender through its client's connection
// to the platform, so a post that offers the carrier before that connection is up
// is refused in a moment: there is nobody to relay the offer to. A host that starts
// posts as soon as its listeners are bound, which is often before its client has
// connected, and a host behind nat, which only the webrtc test can accept, then
// waited out the refusal: ten minutes, or its next daily tick on a private family.
//
// So a post that would offer the carrier waits for the connection. A host that
// serves tcp as well may be accepted on it alone, so its post waits at most
// WebRtcSignalingTimeout and then goes without webrtc. One the operator refused
// that way is posted again when the connection comes up, whatever its hold: the
// test that could have accepted it never ran. A host with webrtc alone has nothing
// to post before the connection.
//
// All of it runs on the loop goroutine.

// How the operator refuses the webrtc test of an extender whose client has no
// connection it can relay an offer through (server
// ErrExtenderWebRtcClientNotConnected). The client's own view of its connection is
// a moment ahead of the operator's, so a post may still meet it.
const extenderActivateSignalingNotConnected = "client is not connected to the exchange"

// What the status says of a post held back until the webrtc carrier can be offered.
const extenderActivateNoSignalingMessage = "the webrtc carrier waits for this device's connection to the platform"

// Reads whether the webrtc carrier can be offered, for the pass that begins, and
// returns the channel that closes when that may change, nil while it can.
func (self *ExtenderActivator) readWebRtcSignaling() <-chan struct{} {
	self.webRtcSignaling = true
	if self.settings.WebRtcSignaling == nil {
		return nil
	}
	connected, change := self.settings.WebRtcSignaling()
	self.webRtcSignaling = connected
	if connected {
		// a connection lost makes nothing due
		return nil
	}
	return change
}

// Whether the webrtc carrier is serving and left off the posts for want of its
// signaling.
func (self *ExtenderActivator) webRtcHeldBack() bool {
	return !self.webRtcSignaling &&
		!self.webRtcUnknown.Load() &&
		self.settings.Carriers != nil &&
		slices.Contains(self.settings.Carriers(), ExtenderCarrierWebRtc)
}

// The due families less those whose post waits for the webrtc carrier's signaling,
// each of which comes due again when its wait ends or the signaling connects.
func (self *ExtenderActivator) holdForSignaling(now time.Time, due []int) []int {
	if !self.webRtcHeldBack() || extenderActivateCarrierFailure(self.carriers()) != "" {
		// with no other carrier to be accepted on, activate holds the post
		return due
	}
	return slices.DeleteFunc(due, func(key int) bool {
		schedule := self.schedules[key]
		if schedule.signalingWaitTime.IsZero() {
			schedule.signalingWaitTime = now
		}
		endTime := schedule.signalingWaitTime.Add(self.settings.WebRtcSignalingTimeout)
		if !now.Before(endTime) {
			return false
		}
		schedule.nextActivateTime = endTime
		schedule.signalingHeld = true
		return true
	})
}

// Makes the families held for the webrtc carrier's signaling due, once it is
// connected.
func (self *ExtenderActivator) scheduleSignalingHeldFamilies() {
	if !self.webRtcSignaling {
		return
	}
	for _, schedule := range self.schedules {
		if schedule.signalingHeld {
			schedule.nextActivateTime = time.Time{}
			schedule.signalingHeld = false
		}
		schedule.signalingWaitTime = time.Time{}
	}
}

// Whether a post that left the webrtc carrier off is owed again once it can be
// offered: one that was held back, or that the operator refused on its test of
// another carrier. A refusal that names a wait, or of the key, judged no carrier.
func extenderActivateOwedForSignaling(answer extenderActivateAnswer) bool {
	switch answer.outcome {
	case extenderActivateCarrierHeld:
		return true
	case extenderActivateRefused:
		return answer.retryAfter <= 0 && !answer.keyOtherNetwork
	}
	return false
}

// Why these carriers cannot be offered (extenderActivateCarrierFailure), which is
// the signaling when it is what keeps webrtc off them.
func (self *ExtenderActivator) carrierFailure(carriers []string) string {
	message := extenderActivateCarrierFailure(carriers)
	if message != "" && self.webRtcHeldBack() {
		return extenderActivateNoSignalingMessage
	}
	return message
}

// Whether the answer refuses the activation because the operator could not reach
// the extender's client, which its next connection cures.
func (self *ExtenderActivateResult) signalingNotConnected() bool {
	return self != nil && !self.Activated && strings.Contains(self.Error, extenderActivateSignalingNotConnected)
}
