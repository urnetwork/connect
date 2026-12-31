package extender

import (
	"sync/atomic"

	"github.com/urnetwork/connect/v2026"
)

// ExtenderConnectionStats is what the connection limits of one extender hold
// and have refused (A9), and the connections a failure ended. The open counts are
// the ones the limits are counted against right now; the others are cumulative for
// the life of the server. Nothing here says who was refused.
type ExtenderConnectionStats struct {
	// open over every carrier
	OpenCount int
	// refused by MaxConnectionCountPerSource
	RefusedBySourceCount int64
	// refused by MaxConnectionCount
	RefusedByTotalCount int64
	// closed before their handshake, their subnet having spent its refusals of
	// the minute (A12). A quic client that sends its first packet again is
	// counted again
	RefusedAtAcceptCount int64
	// connections a failure of this program ended (containConnection), a query of
	// the dns forwarder and a direction of a datagram relay each counted as one
	FailedCount int64

	// open in the reverse proxy (A5)
	ProxyOpenCount int
	// refused by ProxyMaxConnectionCountPerSource
	ProxyRefusedBySourceCount int64
	// refused by ProxyMaxConnectionCount
	ProxyRefusedByTotalCount int64

	// refused by the share one subnet has of the measurement connections
	// (lag.dev/PLAN.md M2)
	MeasurementRefusedBySubnetCount int64
}

// The refused counts of one server, by the limit that refused.
type extenderConnectionRefusals struct {
	bySourceCount            atomic.Int64
	byTotalCount             atomic.Int64
	atAcceptCount            atomic.Int64
	proxyBySourceCount       atomic.Int64
	proxyByTotalCount        atomic.Int64
	measurementBySubnetCount atomic.Int64
}

// A snapshot of the open connections and of what their limits refused. Each
// refused count is read independently.
func (self *ExtenderServer) ConnectionStats() ExtenderConnectionStats {
	return ExtenderConnectionStats{
		OpenCount:                       self.ConnectionCount(),
		RefusedBySourceCount:            self.connectionRefusals.bySourceCount.Load(),
		RefusedByTotalCount:             self.connectionRefusals.byTotalCount.Load(),
		RefusedAtAcceptCount:            self.connectionRefusals.atAcceptCount.Load(),
		FailedCount:                     self.connectionFailureCount.Load(),
		ProxyOpenCount:                  self.proxy.openCount(),
		ProxyRefusedBySourceCount:       self.connectionRefusals.proxyBySourceCount.Load(),
		ProxyRefusedByTotalCount:        self.connectionRefusals.proxyByTotalCount.Load(),
		MeasurementRefusedBySubnetCount: self.connectionRefusals.measurementBySubnetCount.Load(),
	}
}

// Counts one refused connection under the limit that refused it, and tells the
// handler. Called with no lock held, since the handler reads ConnectionStats.
func (self *ExtenderServer) connectionRefused(refusedCount *atomic.Int64) {
	refusedCount.Add(1)
	if self.settings.ConnectionRefusedHandler != nil {
		connect.HandleError(self.settings.ConnectionRefusedHandler)
	}
}
