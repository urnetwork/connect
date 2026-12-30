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
//
// The close of an app's connection waits beyond the places too, under a bound of
// its own (closePackBound). It is offered without a wait as well, and a refused one
// kept the connection half open until the app's tcp sent it again, 0.2 s later and
// then twice as long each time. A tcp sends its reset only once: a refused one left
// the server's end open until the server gave it up.
//
// An upload's packets don't take this way. They wait in line for the places
// (transfer_upload_line.go), so a question or a close has only the places before it.
package connect

import (
	"slices"
	"sync"
	"sync/atomic"
)

// The most of the tunnel's packets that wait beyond the places of their lanes,
// over all lanes of all exits, and of the apps' closes, counted apart so that
// neither takes the other's room. Past it one is refused as before. A full packet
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

// The Packs that wait for their sequence beside its channel, which has room for
// one Pack in each place only: those beyond the places, the datagrams of a flow that
// share one, and any that finds the channel full, since uploads have places of their
// own. Once one waits here the next ones of its connection follow it, whether or not
// they have a place, so none passes an earlier one: also a new connect from the same
// port, which the last connection's reset would end. The zero value is ready. Safe for
// concurrent use.
type tunnelPackQueue struct {
	stateLock sync.Mutex
	packs     []*SendPack
	count     atomic.Int32
}

// Takes sendPack when it entered beyond the places, when it shares its place, or
// when an earlier one of its connection waits here.
func (self *tunnelPackQueue) push(sendPack *SendPack) bool {
	belongs := sendPack.tunnelPackBound != nil || sendPack.sharesPlace
	if !belongs && self.Len() == 0 {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !belongs && !slices.ContainsFunc(self.packs, func(pack *SendPack) bool {
		return pack.schedulingKey == sendPack.schedulingKey
	}) {
		return false
	}
	self.addWithLock(sendPack)
	return true
}

func (self *tunnelPackQueue) add(sendPack *SendPack) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.addWithLock(sendPack)
}

func (self *tunnelPackQueue) addWithLock(sendPack *SendPack) {
	self.packs = append(self.packs, sendPack)
	self.count.Store(int32(len(self.packs)))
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

// Gives up what waits in the channel, and then every Pack that waits beside it: those
// came after what the channel holds of their connections. Nothing joins them
// meanwhile, so none leaves before an earlier one that came into the channel as it
// was read. Also returns whether the channel is closed. between is for a test, nil
// otherwise, and runs between the two reads.
func (self *tunnelPackQueue) takeAfter(channel <-chan *SendPack, between func()) (packs []*SendPack, closed bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for waiting := true; waiting && !closed; {
		select {
		case sendPack, ok := <-channel:
			if closed = !ok; ok {
				packs = append(packs, sendPack)
			}
		default:
			waiting = false
		}
	}
	if between != nil {
		between()
	}
	packs = append(packs, self.packs...)
	self.packs = nil
	self.count.Store(0)
	return packs, closed
}

func (self *tunnelPackQueue) Len() int {
	return int(self.count.Load())
}

// The bound that a refused packet of the tunnel or close of an app may enter
// under; nil for an app's other packets, a bare acknowledgement, and a connect,
// which another exit may take.
func (self *parsedPacketGroup) beyondPlacesBound() *tunnelPackBound {
	update := self.collapseAdmission.update
	if update == nil || self.ipPath.Syn || self.onlyPureTcpAcks() {
		return nil
	}
	parent := update.sequenceParentSnapshot()
	if parent == nil {
		return nil
	}
	if self.marks&groupMarkTunnel != 0 {
		return &parent.tunnelPackBound
	}
	if !self.closesTcp() || !update.mayCloseBeyondPlaces(self) {
		return nil
	}
	return &parent.closePackBound
}

// Reports whether the group ends its connection and carries nothing else: a fin or
// a reset, and at most acknowledgements before it.
func (self *parsedPacketGroup) closesTcp() bool {
	closes := false
	for index := range self.packets {
		path := self.packets[index].ipPath
		if path.Protocol != IpProtocolTcp || path.Syn || path.TcpPayloadByteCount != 0 {
			return false
		}
		closes = closes || path.Fin || path.Rst
	}
	return closes
}

// Reports whether the group has data of an open connection. An opening may carry data
// too, and a reset, but neither is what an upload sends.
func (self *parsedPacketGroup) hasTcpData() bool {
	return slices.ContainsFunc(self.packets, func(packet parsedPacket) bool {
		path := packet.ipPath
		return path.Protocol == IpProtocolTcp && !path.Syn && !path.Rst && path.TcpPayloadByteCount != 0
	})
}

// Reports whether a close or a reset of the connection may wait beyond the places.
// The server has answered the connection, and closing goes to the exit that
// carries it: a reset of one that is still being opened, or at an exit that lost
// the race for it, is refused as before and has a way of its own (synRetry,
// loserReset). A close also needs that lanes took every byte between what the
// server has acknowledged and the close: what was written (sequenceCovered), and
// what still waits (sequenceClaims, where only admitted packets are). Otherwise it
// would pass data that a lane refused, which the app's tcp sends again, and the
// close after it. A reset gives the bytes up.
func (self *multiClientChannelUpdate) mayCloseBeyondPlaces(closing *parsedPacketGroup) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.ingressAckSeen || self.client.Load() != closing.completionClient {
		return false
	}
	path := closing.packets[len(closing.packets)-1].ipPath
	if path.Rst {
		return true
	}
	took := self.ingressAckSequence
	extend := func(from uint32, to uint32) {
		if tcpSequenceAtOrAfter(took, from) && tcpSequenceAtOrAfter(to, took) {
			took = to
		}
	}
	if self.sequenceCovered {
		extend(self.sequenceCoveredFrom, self.sequenceCoveredTo)
	}
	for group := self.sequenceClaims; group != nil; group = group.collapseNext {
		for index := range group.packets {
			sent := group.packets[index].ipPath
			extend(sent.SequenceNumber, tcpPacketNextSequenceNumberWithPayloadByteCount(sent, sent.TcpPayloadByteCount))
		}
	}
	return tcpSequenceAtOrAfter(took, path.SequenceNumber)
}

// Has a refused Pack wait beyond the places of admission when it is one of the
// tunnel's or an app's close, or in line for a place when it is of an upload
// (enterUploadLine). Its place in the bound ends with releaseAdmission.
func (self *SendPack) enterBeyondPlaces(admission *sendPackAdmission, admissionKey sendSchedulingKey) bool {
	group, ok := self.ackTarget.(*parsedPacketGroup)
	if !ok {
		return false
	}
	bound := group.beyondPlacesBound()
	if bound == nil {
		return self.enterUploadLine(admission, admissionKey, group)
	}
	if !bound.take() {
		return false
	}
	if !admission.enterBeyond() {
		bound.release()
		return false
	}
	admissionKey.upload = false
	self.admission, self.admissionKey = admission, admissionKey
	self.tunnelPackBound = bound
	return true
}

// Hands an admitted Pack over beside the channel when it must wait there. The
// caller holds packMutex, so Close sees every Pack.
func (self *SendSequence) handOffTunnelPack(sendPack *SendPack) bool {
	if !self.tunnelPacks.push(sendPack) {
		return false
	}
	self.wakeForTunnelPacks()
	return true
}

// Has a Pack that found the channel full wait beside it.
func (self *SendSequence) waitBesideChannel(sendPack *SendPack) {
	self.tunnelPacks.add(sendPack)
	self.wakeForTunnelPacks()
}

func (self *SendSequence) wakeForTunnelPacks() {
	select {
	case self.retainedAdmissionWake <- struct{}{}:
	default:
	}
}
