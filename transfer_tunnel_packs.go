// The tunnel's own packets at a full lane: the DNS questions of the mux's
// internal tun and their connections' ends. A lane has few places
// (sendPackAdmission), 2 at 24 MiB, and an app's transfer holds them for as
// long as the lane's write waits. The tunnel's packets are offered without a
// wait, by the one goroutine that carries all of them (IpMux.pump), so a
// refused one was dropped and its tcp sent it again after a third of a second,
// and every question behind it on the connection waited as long.
//
// So one with data enters the lane beyond its places, keeps its order behind what
// the lane already took, and leaves with the lane's next write. It passes the
// places only: the resend queue's limit comes before them (Pack) and holds for
// it as for every other. It is counted as every waiting Pack is
// (SendPack.countQueued), and one bound holds all of them together.
//
// A bare acknowledgement keeps to the places. The next one covers a refused
// one, and a sequence has only as many of them on their way as it has places
// (immediateSendLimit), so a row of 60 would hold the places of connects and
// of the apps' acknowledgements for seconds.
package connect

import (
	"sync"
	"sync/atomic"
)

// The most of the tunnel's packets that wait beyond the places of their lanes,
// over all lanes of all exits. Past it one is refused as before. A full packet
// counts as one too: a page's questions gather in packets of up to the tun's
// mtu while its tcp waits. Nothing but the DNS client dials on that tun, so no
// upload takes the room from the questions (IpMux.pump).
const tunnelPackMaxCount = 64

// The count of the packets beyond the places. The zero value is ready.
// Safe for concurrent use.
type tunnelPackBound struct {
	count atomic.Int32
}

func (self *tunnelPackBound) take() bool {
	if tunnelPackMaxCount < self.count.Add(1) {
		self.count.Add(-1)
		return false
	}
	return true
}

func (self *tunnelPackBound) release() {
	self.count.Add(-1)
}

// The Packs of the tunnel that wait for their sequence beside its channel,
// which has room for the places only. Once one waits here the tunnel's next
// ones follow it, whether or not they have a place, so none passes an earlier
// one of its connection. The zero value is ready. Safe for concurrent use.
type tunnelPackQueue struct {
	stateLock sync.Mutex
	packs     []*SendPack
	count     atomic.Int32
}

// Takes sendPack when it entered beyond the places or when others wait here.
func (self *tunnelPackQueue) push(sendPack *SendPack) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if sendPack.tunnelPackBound == nil && len(self.packs) == 0 {
		return false
	}
	self.packs = append(self.packs, sendPack)
	self.count.Store(int32(len(self.packs)))
	return true
}

// Gives up every waiting Pack, in order.
func (self *tunnelPackQueue) take() []*SendPack {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	packs := self.packs
	self.packs = nil
	self.count.Store(0)
	return packs
}

func (self *tunnelPackQueue) Len() int {
	return int(self.count.Load())
}

// The bound that a refused packet of the tunnel may enter under; nil for a
// packet of an app, a bare acknowledgement, and a connect, which another exit
// may take.
func (self *parsedPacketGroup) beyondPlacesBound() *tunnelPackBound {
	if self.marks&groupMarkTunnel == 0 || self.ipPath.Syn || self.onlyPureTcpAcks() ||
		self.collapseAdmission.update == nil {
		return nil
	}
	parent := self.collapseAdmission.update.sequenceParentSnapshot()
	if parent == nil {
		return nil
	}
	return &parent.tunnelPackBound
}

// Has a refused Pack wait beyond the places of admission when it is one of the
// tunnel's. Its place in the bound ends with releaseAdmission.
func (self *SendPack) enterBeyondPlaces(admission *sendPackAdmission) bool {
	group, ok := self.ackTarget.(*parsedPacketGroup)
	if !ok {
		return false
	}
	bound := group.beyondPlacesBound()
	if bound == nil || !bound.take() {
		return false
	}
	if !admission.enterBeyond() {
		bound.release()
		return false
	}
	self.admission = admission
	self.tunnelPackBound = bound
	return true
}

// Hands an admitted Pack of the tunnel over beside the channel when it must
// wait there. The caller holds packMutex, so Close sees every Pack.
func (self *SendSequence) handOffTunnelPack(sendPack *SendPack) bool {
	group, ok := sendPack.ackTarget.(*parsedPacketGroup)
	if !ok || group.marks&groupMarkTunnel == 0 || !self.tunnelPacks.push(sendPack) {
		return false
	}
	select {
	case self.retainedAdmissionWake <- struct{}{}:
	default:
	}
	return true
}
