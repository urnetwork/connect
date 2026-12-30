package connect

// A nat on its source's own host offers a flow's source what the flow's queue
// holds (TcpBufferSettings.WindowFitsQueue). The source is an app a moment
// away, so it sends all it is offered at once. Offered more, it had the queue
// drop what did not fit whenever the upstream was slower than the app, and the
// app's tcp took each drop for a full line and slowed down.

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// An app that uploads over a multi client's local nat, with a window scale. It
// keeps the last acknowledgement and window it was given.
type localWindowApp struct {
	path   *IpPath
	source TransferPath

	stateLock   sync.Mutex
	established bool
	windowScale uint32
	ackNumber   uint32
	windowEnd   uint32
}

func (self *localWindowApp) receive(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
	_, sourceIp, destinationIp, transport, ok := parseIpv4(packet)
	var tcp parsedTcp
	if !ok || !parseTcpPacket(sourceIp, destinationIp, transport, &tcp) {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if tcp.syn {
		self.established, self.windowScale = true, tcp.windowScale
		self.ackNumber, self.windowEnd = tcp.ackNumber, tcp.ackNumber+uint32(tcp.windowSize)
		return
	}
	if 0 <= int32(tcp.ackNumber-self.ackNumber) {
		self.ackNumber, self.windowEnd = tcp.ackNumber, tcp.ackNumber+uint32(tcp.windowSize)<<self.windowScale
	}
}

func (self *localWindowApp) window() (established bool, windowEnd uint32) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.established, self.windowEnd
}

// On a phone's ledger, whose queues are short.
func TestPhonesLocalNatOffersAnAppWhatItsQueueHolds(t *testing.T) {
	testLocalNatOffersAnAppWhatItsQueueHolds(t, mib(2))
}

// On a computer, without a ledger, where the window grows far past the queue.
func TestComputersLocalNatOffersAnAppWhatItsQueueHolds(t *testing.T) {
	testLocalNatOffersAnAppWhatItsQueueHolds(t, 0)
}

// The upstream takes a while of the upload and then stops, as a line that is
// slower than the app does. The app sends full segments up to the end of its
// window. The nat keeps every one of them, and the upstream gets them all, in
// order, with none sent twice, once it reads again.
func testLocalNatOffersAnAppWhatItsQueueHolds(t *testing.T, budgetByteCount ByteCount) {
	t.Helper()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		local, upstream := net.Pipe()
		defer upstream.Close()
		owner := DefaultLocalUserNatSettings()
		if 0 < budgetByteCount {
			owner.MemoryBudget = NewTransferMemoryBudget(budgetByteCount)
		}
		owner.TcpBufferSettings.DialContextSettings = &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
			return local, nil
		}}
		settings := multiClientLocalUserNatSettings(&MultiClientSettings{LocalUserNatSettings: owner}, NewNoopLogger())
		nat, err := TryNewLocalUserNat(ctx, "local-window", settings)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			cancel()
			upstream.Close()
			nat.CloseAndWait(context.Background())
		}()
		app := &localWindowApp{source: SourceId(NewId()), path: &IpPath{Version: 4, Protocol: IpProtocolTcp,
			SourceIp: net.IPv4(10, 0, 0, 1).To4(), SourcePort: 40001, DestinationIp: net.IPv4(203, 0, 113, 1).To4(), DestinationPort: 443}}
		nat.AddReceivePacketCallback(app.receive)
		// each packet has reached its flow's queue before the next
		send := func(packet []byte) {
			packet = MessagePoolCopy(packet)
			if !nat.SendPacket(app.source, protocol.ProvideMode_Network, packet, 0) {
				MessagePoolReturn(packet)
				t.Fatal("the nat's own queue refused a packet")
			}
			synctest.Wait()
		}
		send(downloadStartTestPacket(app.path, 100, 0, 65535, tcpFlagSyn, 7, nil))
		if established, _ := app.window(); !established {
			t.Fatal("the flow's handshake did not complete")
		}

		payload := testingEgressPayload(7, DefaultMtu-Ipv6HeaderSize-TcpHeaderSizeWithoutExtensions)
		seq := uint32(101)
		// one segment within the window; false when the window is full
		sendSegment := func() bool {
			if _, windowEnd := app.window(); int32(windowEnd-seq) < int32(len(payload)) {
				return false
			}
			send(downloadStartTestPacket(app.path, seq, 1, 65535, tcpFlagAck, -1, payload))
			seq += uint32(len(payload))
			return true
		}

		// while the upstream reads, the window grows as far as it goes
		readByteCount := 3 * int(owner.TcpBufferSettings.MaxWindowSize)
		readByteCount -= readByteCount % len(payload)
		taken := bytes.NewBuffer(nil)
		readDone := make(chan error, 1)
		go func() {
			_, err := io.CopyN(taken, upstream, int64(readByteCount))
			readDone <- err
		}()
		for int(seq-101) < readByteCount {
			if !sendSegment() {
				t.Fatalf("ledger %d: the window closed after %d bytes with an upstream that reads", budgetByteCount, seq-101)
			}
		}
		if err := <-readDone; err != nil {
			t.Fatal(err)
		}

		// the upstream takes nothing more, and the app fills its window
		// until the nat gives it no more room
		stalledSeq := seq
		for {
			sent := false
			for sendSegment() {
				sent = true
			}
			// an acknowledgement held back for more to join it comes by now
			time.Sleep(time.Second)
			synctest.Wait()
			if !sent {
				break
			}
		}
		heldByteCount := int(seq - stalledSeq)
		stats := nat.FlowStats()
		if stats.FlowQueueFullDropCount != 0 || stats.PacketLedgerRefusalCount != 0 {
			t.Errorf("ledger %d: the app sent the %d bytes it was offered, and its flow's queue dropped %d packets and the ledger refused %d, want 0 and 0",
				budgetByteCount, heldByteCount, stats.FlowQueueFullDropCount, stats.PacketLedgerRefusalCount)
			return
		}
		if heldByteCount < 8*len(payload) {
			t.Errorf("ledger %d: the app was offered %d bytes in all, too little to keep a line busy", budgetByteCount, heldByteCount)
		}

		// what the app sent arrives without a repeat
		taken.Reset()
		go func() {
			_, err := io.CopyN(taken, upstream, int64(heldByteCount))
			readDone <- err
		}()
		synctest.Wait()
		select {
		case err := <-readDone:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("ledger %d: the upstream did not get the %d bytes the app sent", budgetByteCount, heldByteCount)
		}
		if !bytes.Equal(taken.Bytes(), bytes.Repeat(payload, heldByteCount/len(payload))) {
			t.Errorf("ledger %d: the upstream got other bytes than the app sent", budgetByteCount)
		}
	})
}

// Only the offer to the app changes: a nat without the setting, such as a
// provider's exit whose clients are far away, offers its window as set, and
// with it the sizes that serve the upstream's socket and the returned data stay
// as they are.
func TestWindowFitsQueueLeavesTheOtherSizes(t *testing.T) {
	settings := boundedNatMemorySettings(&LocalUserNatSettings{MemoryBudget: NewTransferMemoryBudget(mib(4)),
		UdpBufferSettings: DefaultUdpBufferSettings(), TcpBufferSettings: DefaultTcpBufferSettings(), IcmpBufferSettings: DefaultIcmpBufferSettings()}).TcpBufferSettings
	if minWindowSize, maxWindowSize := settings.offeredWindowSizes(); minWindowSize != settings.MinWindowSize || maxWindowSize != settings.MaxWindowSize {
		t.Errorf("without the setting a flow is offered %d to %d, want %d to %d", minWindowSize, maxWindowSize, settings.MinWindowSize, settings.MaxWindowSize)
	}
	fitted := *settings
	fitted.WindowFitsQueue = true
	_, maxWindowSize := fitted.offeredWindowSizes()
	if queueByteCount := fitted.SequenceBufferSize * (fitted.Mtu - Ipv6HeaderSize - TcpHeaderSizeWithoutExtensions); queueByteCount < int(maxWindowSize) || int(maxWindowSize) <= queueByteCount/2 {
		t.Errorf("a queue of %d packets offers %d bytes, want the most of its %d that a halved window reaches", fitted.SequenceBufferSize, maxWindowSize, queueByteCount)
	}
	if fitted.MaxWindowSize != settings.MaxWindowSize || fitted.MinWindowSize != settings.MinWindowSize {
		t.Errorf("the setting changed the window sizes to %d and %d", fitted.MinWindowSize, fitted.MaxWindowSize)
	}
	exit := DefaultProviderLocalUserNatSettings()
	if exit.TcpBufferSettings.WindowFitsQueue {
		t.Error("a provider's exit offers its far clients a window held to its queue")
	}
}
