package connect

// A close that tells the source its tcp connections are over (sidecar
// DESIGN.md D-BRIDGE-7: a revocation resets both ends at once). A plain Close
// drops the flow table without a word, which is right for a client that
// another replaces and wrong for one whose authority ended: the provider side
// refuses the flows from then on, and an application that only reads would
// wait on its open connection for as long as its own timeouts let it.

import (
	"github.com/urnetwork/connect/protocol"
)

// Resets every tcp flow toward the source, then closes the client. The resets
// are delivered on the caller's goroutine before this returns, through the
// receive callback and in the order of no flow in particular, so the caller
// holds no lock that callback takes. Udp flows end as they do in Close. A
// second close of either kind delivers nothing.
//
// A flow another teardown reset just before is told here too: that teardown
// marks the flow (sourceReset) and leaves its reset to the removal worker,
// which finds no callback once this took it, or to a queue that was full. A
// source that got the first reset ignores the second.
func (self *RemoteUserNatMultiClient) CloseWithTcpReset() {
	defer self.Close()

	// taken while the worker still delivers, so whichever of the two takes a
	// queued reset hands it on
	queued := self.takeQueuedTcpResets()
	// Retire the receive owner first. A segment delivered after the reset's
	// sequence is read would move the sequence the source expects past it, and
	// the source ignores a reset that is not exactly there (ipOosRstSequence).
	holder := self.receivePacketCallback.Swap(nil)
	self.SetReceivePacketsCallback(nil)
	if holder == nil {
		return
	}
	queued = append(queued, self.takeQueuedTcpResets()...)

	deliver := func(ipPath *IpPath, packet []byte) {
		ipPath, delivered := self.tunnelNatIngress(ipPath, packet)
		if !delivered {
			return
		}
		// one callback's panic keeps neither the other flows nor the close
		HandleError(func() {
			holder.callback(TransferPath{}, protocol.ProvideMode_Network, ipPath, packet)
		})
	}

	updates := []*multiClientChannelUpdate{}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, update := range self.ip4PathUpdates {
			updates = append(updates, update)
		}
		for _, update := range self.ip6PathUpdates {
			updates = append(updates, update)
		}
	}()
	told := map[*multiClientChannelUpdate]bool{}
	for _, update := range updates {
		if update == nil || update.IsDone() {
			continue
		}
		update.sourceReset.Store(true)
		packet, ok := ipOosRstSequence(update.ipPath.Reverse(), update.sourceRstSequence())
		if !ok {
			continue
		}
		told[update] = true
		deliver(update.ipPath, packet)
	}

	// a flow a quarantine or the idle reaper took out of the path maps has only
	// the reset it queued
	for _, packet := range queued {
		if told[packet.generation] {
			continue
		}
		func() {
			// never over a newer connection of the same addresses and ports
			lease, admitted := self.acquireAffinityDelivery(packet.IpPath, packet.generation)
			if !admitted {
				return
			}
			defer lease.release()
			deliver(packet.IpPath, packet.Packet)
		}()
	}
}

// Takes what teardowns queued for the removal worker and returns the tcp
// resets. The rest ends with the client: a race's buffered answers, which would
// move the sequence a reset must carry, and udp's signals.
func (self *RemoteUserNatMultiClient) takeQueuedTcpResets() []receivePacket {
	resets := []receivePacket{}
	// at most one queue's worth, whatever is still being queued
	for range cap(self.removalReceiveQueue) {
		select {
		case packet := <-self.removalReceiveQueue:
			if packet.releaseAfterDelivery {
				MessagePoolReturn(packet.Packet)
			} else if packet.IpPath != nil && packet.IpPath.Protocol == IpProtocolTcp {
				resets = append(resets, packet)
			}
		default:
			return resets
		}
	}
	return resets
}
