package connect

// A provider UDP flow on the shared readers (SocketReadShardCount,
// SharedSocketLifecycle) never makes the local nat's send shard wait: not for
// its socket's open, however slow its dialer, nor for a write its kernel send
// buffer cannot take. The shard is the one goroutine that hands every flow its
// packets, so a wait in one flow held every other flow's packets behind it.

import (
	"context"
	"errors"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

const (
	natUdpShardTestStalledPort = 1001
	natUdpShardTestHealthyPort = 1002
	// how long a healthy datagram's echo may take; a held shard holds it
	// until the stalled flow's wait ends, an hour (WriteTimeout) or never
	natUdpShardTestBound = 10 * time.Second
)

// One local nat, its single send shard and single readiness reader shared by
// a stalled flow and a healthy one. The healthy flow's upstream is a loopback
// echo; the stalled flow's is what dialStalled returns.
type natUdpShardTest struct {
	t      *testing.T
	nat    *LocalUserNat
	source TransferPath
	echoes chan string
}

func newNatUdpShardTest(t *testing.T, ctx context.Context, dialStalled func(ctx context.Context) (net.Conn, error)) *natUdpShardTest {
	t.Helper()
	echo, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		buffer := make([]byte, 2048)
		for {
			n, address, err := echo.ReadFromUDP(buffer)
			if err != nil {
				return
			}
			echo.WriteToUDP(buffer[:n], address)
		}
	}()

	budget := NewTransferMemoryBudget(mib(4))
	settings := DefaultLocalUserNatSettings()
	settings.Log = NewNoopLogger()
	settings.MemoryBudget = budget
	settings.SendShardCount = 1
	udp := settings.UdpBufferSettings
	udp.SocketReadShardCount = 1
	udp.SharedSocketLifecycle = true
	// the bound of a flow's queue, its datagrams held while it opens
	udp.SequenceBufferSize = 4
	// a write the kernel cannot take waited this long
	udp.WriteTimeout = time.Hour
	udp.DialContextSettings = &DialContextSettings{DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
		_, port, _ := net.SplitHostPort(address)
		switch port {
		case strconv.Itoa(natUdpShardTestHealthyPort):
			return (&net.Dialer{}).DialContext(ctx, "udp4", echo.LocalAddr().String())
		case strconv.Itoa(natUdpShardTestStalledPort):
			return dialStalled(ctx)
		}
		return nil, errors.New("unexpected dial")
	}}

	nat, err := TryNewLocalUserNat(ctx, "udp-shard", settings)
	if err != nil {
		echo.Close()
		t.Fatal(err)
	}
	self := &natUdpShardTest{
		t:      t,
		nat:    nat,
		source: SourceId(NewId()),
		echoes: make(chan string, 16),
	}
	nat.AddReceivePacketCallback(func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
		ipProtocol, remoteIp, deviceIp, transport, ok := parseIpv4(packet)
		var udp parsedUdp
		if !ok || ipProtocol != ipProtocolNumberUdp || !parseUdpPacket(remoteIp, deviceIp, transport, &udp) {
			return
		}
		if udp.sourcePort == natUdpShardTestHealthyPort {
			select {
			case self.echoes <- string(udp.payload):
			default:
			}
		}
	})
	t.Cleanup(func() {
		// bounded: a held shard may never let the nat end
		closeCtx, closeCancel := context.WithTimeout(context.Background(), natUdpShardTestBound)
		defer closeCancel()
		if err := nat.CloseAndWait(closeCtx); err != nil {
			t.Error(err)
		}
		echo.Close()
		if stats := budget.Stats(); stats.UsedByteCount != 0 || stats.ReservedByteCount != stats.ReleasedByteCount {
			t.Errorf("the nat's charges did not balance: %+v", stats)
		}
	})
	return self
}

func (self *natUdpShardTest) send(destinationIp net.IP, destinationPort int, payload string) {
	self.t.Helper()
	packet := MessagePoolCopy(ipOosUdpPacket(&IpPath{
		Version:         4,
		Protocol:        IpProtocolUdp,
		SourceIp:        net.IPv4(192, 0, 2, 1).To4(),
		SourcePort:      40000 + destinationPort,
		DestinationIp:   destinationIp,
		DestinationPort: destinationPort,
	}, []byte(payload)))
	if !self.nat.SendPacket(self.source, protocol.ProvideMode_Network, packet, 0) {
		MessagePoolReturn(packet)
		self.t.Fatalf("the nat's dispatch queue refused %q", payload)
	}
}

func (self *natUdpShardTest) sendStalled(payload string) {
	self.t.Helper()
	self.send(net.IPv4(198, 51, 100, 1).To4(), natUdpShardTestStalledPort, payload)
}

// The healthy flow's datagram and its echo, through the shard and the
// readiness reader the stalled flow shares.
func (self *natUdpShardTest) roundTrip(payload string) {
	self.t.Helper()
	self.send(net.IPv4(203, 0, 113, 1).To4(), natUdpShardTestHealthyPort, payload)
	timer := time.NewTimer(natUdpShardTestBound)
	defer timer.Stop()
	for {
		select {
		case echoed := <-self.echoes:
			if echoed == payload {
				return
			}
		case <-timer.C:
			self.t.Fatalf("the healthy flow's %q had no echo in %s", payload, natUdpShardTestBound)
		}
	}
}

// Reads datagrams from upstream until want have arrived, in order.
func natUdpShardTestReceive(t *testing.T, upstream net.Conn, want ...string) {
	t.Helper()
	upstream.SetReadDeadline(time.Now().Add(natUdpShardTestBound))
	buffer := make([]byte, 2048)
	for _, payload := range want {
		n, err := upstream.Read(buffer)
		if err != nil {
			t.Fatalf("the stalled flow's upstream did not receive %q: %v", payload, err)
		}
		if got := string(buffer[:n]); got != payload {
			t.Fatalf("the stalled flow's upstream received %q, want %q", got, payload)
		}
	}
}

// A flow whose dialer blocks opens off the shard: the healthy flow's
// datagrams and echoes move while the dial waits, the datagrams that arrive
// for the opening flow are held up to its queue's bound and the rest dropped
// and counted, and once its socket opens the held ones go out first, in
// order. Before, the shard dialed inline, holding the UDP buffer's lock, so
// one dial that waited held every flow's packets.
func TestNatUdpSlowDialNeverHoldsTheShard(t *testing.T) {
	assertMessagePoolOwnership(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	upstream, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	dialing := make(chan struct{}, 1)
	release := make(chan struct{})
	f := newNatUdpShardTest(t, ctx, func(ctx context.Context) (net.Conn, error) {
		select {
		case dialing <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return (&net.Dialer{}).DialContext(ctx, "udp4", upstream.LocalAddr().String())
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	queueBound := f.nat.settings.UdpBufferSettings.SequenceBufferSize

	f.roundTrip("before")
	dropsBefore := f.nat.FlowStats().FlowQueueFullDropCount
	stalledCount := queueBound + 2
	for i := range stalledCount {
		f.sendStalled(strconv.Itoa(i))
	}
	select {
	case <-dialing:
	case <-time.After(natUdpShardTestBound):
		t.Fatal("the stalled flow did not dial")
	}
	f.roundTrip("during")
	// the shard has handed on every stalled datagram, sent before the echo
	if drops := f.nat.FlowStats().FlowQueueFullDropCount - dropsBefore; drops != uint64(stalledCount-queueBound) {
		t.Fatalf("%d datagrams for the opening flow dropped, want the %d past its queue's bound of %d",
			drops, stalledCount-queueBound, queueBound)
	}

	close(release)
	held := make([]string, queueBound)
	for i := range held {
		held[i] = strconv.Itoa(i)
	}
	natUdpShardTestReceive(t, upstream, held...)
	f.sendStalled("after")
	natUdpShardTestReceive(t, upstream, "after")
	f.roundTrip("end")
}
