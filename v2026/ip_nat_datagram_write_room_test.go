package connect

// A datagram write the kernel refuses for want of room now drops that
// datagram, counted as at a full queue, and keeps its flow. Darwin and the
// BSDs refuse a datagram whose interface output queue is full with ENOBUFS,
// even on a nonblocking socket, where Linux makes a full send buffer EAGAIN;
// Go's net writes wait only on EAGAIN (internal/poll FD.Write) and return
// ENOBUFS to the caller. Each test refuses one write with ENOBUFS through a
// seam, since no loopback socket fills.

import (
	"context"
	"encoding/binary"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

const natWriteRoomTestBound = 10 * time.Second

func natWriteRoomTestNoRoom() error {
	return &net.OpError{Op: "write", Net: "udp", Err: os.NewSyscallError("write", syscall.ENOBUFS)}
}

// A loopback UDP socket whose next write, once armed, the kernel refuses for
// want of room: as net.Conn.Write for the portable send loop, and through its
// descriptor's RawConn for the shared lifecycle's write.
type natWriteRoomTestConn struct {
	*net.UDPConn
	refuseNext *atomic.Bool
}

func (self *natWriteRoomTestConn) Write(b []byte) (int, error) {
	if self.refuseNext.CompareAndSwap(true, false) {
		return 0, natWriteRoomTestNoRoom()
	}
	return self.UDPConn.Write(b)
}

func (self *natWriteRoomTestConn) SyscallConn() (syscall.RawConn, error) {
	rawConn, err := self.UDPConn.SyscallConn()
	if err != nil {
		return nil, err
	}
	return &natWriteRoomTestRawConn{RawConn: rawConn, refuseNext: self.refuseNext}, nil
}

type natWriteRoomTestRawConn struct {
	syscall.RawConn
	refuseNext *atomic.Bool
}

func (self *natWriteRoomTestRawConn) Write(f func(uintptr) bool) error {
	if self.refuseNext.CompareAndSwap(true, false) {
		// as the descriptor's write(2) fails it
		return syscall.ENOBUFS
	}
	return self.RawConn.Write(f)
}

// A UDP flow, on the shared lifecycle and on the portable send loop, whose
// write is refused for want of room keeps its socket: its next datagram goes
// out on it, with no second dial. Before, the refusal was a write error that
// closed the flow, so its next datagram opened a new flow and dialed again,
// or was lost behind the closing one.
func TestNatUdpWriteWithoutKernelRoomKeepsTheFlow(t *testing.T) {
	for _, shared := range []bool{true, false} {
		name := "portable"
		if shared {
			name = "shared"
		}
		t.Run(name, func(t *testing.T) {
			testNatUdpWriteWithoutKernelRoomKeepsTheFlow(t, shared)
		})
	}
}

func testNatUdpWriteWithoutKernelRoomKeepsTheFlow(t *testing.T, shared bool) {
	assertMessagePoolOwnership(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	echo, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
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

	budget := NewTransferMemoryBudget(mib(1))
	settings := DefaultUdpBufferSettingsWithBufferSize(4)
	settings.Log = NewNoopLogger()
	settings.MemoryBudget = budget
	if shared {
		settings.SocketReadShardCount = 1
		settings.SharedSocketLifecycle = true
	}
	var refuseNext atomic.Bool
	var dialCount atomic.Int64
	settings.DialContextSettings = &DialContextSettings{DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
		dialCount.Add(1)
		conn, err := net.DialUDP("udp4", nil, echo.LocalAddr().(*net.UDPAddr))
		if err != nil {
			return nil, err
		}
		return &natWriteRoomTestConn{UDPConn: conn, refuseNext: &refuseNext}, nil
	}}
	echoes := make(chan string, 16)
	buffer := NewUdp4Buffer(ctx, func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
		ipProtocol, remoteIp, deviceIp, transport, ok := parseIpv4(packet)
		var udp parsedUdp
		if ok && ipProtocol == ipProtocolNumberUdp && parseUdpPacket(remoteIp, deviceIp, transport, &udp) {
			echoes <- string(udp.payload)
		}
	}, settings)
	var counters natFlowCounters
	counters.init()
	buffer.flowCounters = &counters.udp
	defer func() {
		cancel()
		buffer.waitForLifecycle()
		if stats := budget.Stats(); stats.UsedByteCount != 0 || stats.ReservedByteCount != stats.ReleasedByteCount {
			t.Errorf("the buffer's charges did not balance: %+v", stats)
		}
	}()

	source := SourceId(NewId())
	send := func(payload string) {
		packet := MessagePoolGet(64)
		n := copy(packet, payload)
		udp := &parsedUdp{
			sourceIp:        net.IPv4(192, 0, 2, 2).To4(),
			destinationIp:   net.IPv4(203, 0, 113, 89).To4(),
			ttl:             64,
			sourcePort:      42000,
			destinationPort: 443,
			payload:         packet[:n],
		}
		if success, _ := buffer.send(source, protocol.ProvideMode_Network, udp, 0, packet); !success {
			MessagePoolReturn(packet)
		}
	}
	roundTrip := func(payload string) {
		t.Helper()
		send(payload)
		timer := time.NewTimer(natWriteRoomTestBound)
		defer timer.Stop()
		for {
			select {
			case echoed := <-echoes:
				if echoed == payload {
					return
				}
			case <-timer.C:
				t.Fatalf("%q had no echo in %s", payload, natWriteRoomTestBound)
			}
		}
	}

	roundTrip("open")
	refuseNext.Store(true)
	send("refused")
	// the flow writes in order, so the refusal came before this write
	roundTrip("after")
	if refuseNext.Load() {
		t.Fatal("no write was refused")
	}
	if drops := counters.flowQueueFullDropCount.Load(); drops != 1 {
		t.Errorf("%d datagrams dropped for want of room, want 1", drops)
	}
	if dials := dialCount.Load(); dials != 1 {
		t.Errorf("the flow dialed %d times, want once: the refusal closed it", dials)
	}
}

// An echo backend whose next write, once armed, the kernel refuses for want
// of room; it answers every other echo itself.
type natWriteRoomTestEcho struct {
	ctx        context.Context
	refuseNext *atomic.Bool
	replies    chan uint16
}

func (self *natWriteRoomTestEcho) WriteEcho(_ time.Time, _ int, sequenceNumber uint16, _ []byte) error {
	if self.refuseNext.CompareAndSwap(true, false) {
		return natWriteRoomTestNoRoom()
	}
	select {
	case self.replies <- sequenceNumber:
	default:
	}
	return nil
}

func (self *natWriteRoomTestEcho) ReadEcho(time.Time) (uint16, []byte, error) {
	select {
	case sequenceNumber := <-self.replies:
		return sequenceNumber, nil, nil
	case <-self.ctx.Done():
		return 0, nil, net.ErrClosed
	}
}

func (self *natWriteRoomTestEcho) Close() {}

// An ICMP flow whose echo write is refused for want of room keeps its
// egress: its next echo goes out on it. Before, the refusal ended the flow,
// so its next echo opened a second egress, or was lost behind the closing
// flow.
func TestIcmpEchoWriteWithoutKernelRoomKeepsTheFlow(t *testing.T) {
	assertMessagePoolOwnership(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	settings := DefaultIcmpBufferSettingsWithBufferSize(4)
	settings.Log = NewNoopLogger()
	var refuseNext atomic.Bool
	var egressCount atomic.Int64
	settings.newEgressForTest = func(ctx context.Context, _ int, _ net.IP, _ *IcmpBufferSettings) (icmpEgress, error) {
		egressCount.Add(1)
		return &natWriteRoomTestEcho{ctx: ctx, refuseNext: &refuseNext, replies: make(chan uint16, 16)}, nil
	}
	replies := make(chan uint16, 16)
	buffer := NewIcmp4Buffer(ctx, func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
		ipProtocol, _, _, transport, ok := parseIpv4(packet)
		if ok && ipProtocol == ipProtocolNumberIcmp4 && IcmpHeaderSize <= len(transport) {
			replies <- binary.BigEndian.Uint16(transport[6:8])
		}
	}, settings)
	var counters natFlowCounters
	counters.init()
	buffer.flowCounters = &counters.icmp
	defer func() {
		cancel()
		buffer.waitForLifecycle()
	}()

	source := SourceId(NewId())
	send := func(sequenceNumber uint16) {
		packet := MessagePoolGet(32)
		icmp := &parsedIcmp{
			sourceIp:       net.IPv4(192, 0, 2, 2).To4(),
			destinationIp:  net.IPv4(203, 0, 113, 89).To4(),
			echoRequest:    true,
			identifier:     42000,
			sequenceNumber: sequenceNumber,
			ttl:            64,
			payload:        packet[:4],
		}
		if success, _ := buffer.send(source, protocol.ProvideMode_Network, icmp, 0, packet); !success {
			MessagePoolReturn(packet)
		}
	}
	roundTrip := func(sequenceNumber uint16) {
		t.Helper()
		send(sequenceNumber)
		timer := time.NewTimer(natWriteRoomTestBound)
		defer timer.Stop()
		for {
			select {
			case reply := <-replies:
				if reply == sequenceNumber {
					return
				}
			case <-timer.C:
				t.Fatalf("echo %d had no reply in %s", sequenceNumber, natWriteRoomTestBound)
			}
		}
	}

	roundTrip(1)
	refuseNext.Store(true)
	send(2)
	// the flow writes in order, so the refusal came before this write
	roundTrip(3)
	if refuseNext.Load() {
		t.Fatal("no write was refused")
	}
	if drops := counters.flowQueueFullDropCount.Load(); drops != 1 {
		t.Errorf("%d echoes dropped for want of room, want 1", drops)
	}
	if egresses := egressCount.Load(); egresses != 1 {
		t.Errorf("the flow opened %d egresses, want one: the refusal closed it", egresses)
	}
}
