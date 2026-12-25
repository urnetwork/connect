package connect

// ip_remote_multi_client_carrier_sleep.go -- what a window client's carrier owes the
// first packet that an app sends after a sleep of the host.
//
// The platform ends a connection it has not heard from for its read timeout, so
// after a longer sleep the carrier has to be dialed again. An app's packet ends the
// wait before that dial (PlatformTransport.waitSpread); what the device sends by
// itself, its probes, controls and idle connections' pings, does not.

import (
	"time"
)

// Called for each packet that an app sends on this channel, before it is sent.
// Lock-free and without an allocation.
func (self *multiClientChannel) noteAppSend(now time.Time) {
	if self.client != nil {
		self.client.RouteManager().noteAppSend(now)
	}
}
