package connect

// ip_remote_multi_client_carrier_sleep.go -- what a window client's carrier owes the
// first packet that an app sends after a sleep of the host.
//
// The platform ends a connection it has not heard from for its read timeout, so
// after a longer sleep the carrier has to be dialed again. An app's packet ends the
// wait before that dial (PlatformTransport.waitSpread); what the device sends by
// itself, its probes, controls and idle connections' pings, does not.
//
// The host may never hear of that end, as when it changed networks in its sleep. The
// carrier then stays registered, and packets went out on it until the silence watch had
// it re-dialed (ip_remote_multi_client_carrier_silence.go). An app's packet does not
// wait for that: the first one on such a carrier has it re-dialed. After a shorter sleep
// the platform still holds the connection, and the silence watch alone judges it.
//
// A host clock that is set forward reads as a sleep (hostSlept). The carrier lives
// then and is replaced all the same, once; what is open goes on over the new one.

import (
	"time"
)

// Called for each packet that an app sends on this channel, before it is sent, with
// no lock held. Without an allocation, but for the first packet after a sleep of the
// host, and lock-free, but from a sleep until the carrier shows that it lives.
func (self *multiClientChannel) noteAppSend(now time.Time) {
	if self.client == nil {
		return
	}
	routeManager := self.client.RouteManager()
	routeManager.noteAppSend(now)
	if self.carrierRedial == nil {
		return
	}
	sleep := routeManager.carrierSleptUnheard(now)
	if sleep <= 0 || sleep < self.noSendAckTimeout() || !self.takeCarrierSleep(now) {
		return
	}
	redialed := self.carrierRedial.RedialClientCarrier(self.client)
	self.log.Infof("%s\n", relEvent(
		"carrier",
		"exit", self.ClientId(),
		"state", "slept",
		"sleep", sleep,
		"redial", redialed,
	))
}

// Whether this is the first packet to ask for a re-dial since the host last slept: a
// second re-dial would end the first one's dial.
func (self *multiClientChannel) takeCarrierSleep(now time.Time) bool {
	taken := self.carrierSleepTakenTime.Load()
	if taken != nil && taken.slept(now) < carrierMinSleep {
		return false
	}
	if self.carrierSleepTakeForTest != nil {
		self.carrierSleepTakeForTest(now)
	}
	next := hostTimeOf(now)
	return self.carrierSleepTakenTime.CompareAndSwap(taken, &next)
}
