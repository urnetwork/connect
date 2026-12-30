package connect

import (
	"net"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
)

type packetBufferSpy struct {
	net.PacketConn
	readBufferByteCount  int
	writeBufferByteCount int
}

func (self *packetBufferSpy) SetReadBuffer(byteCount int) error {
	self.readBufferByteCount = byteCount
	return nil
}

func (self *packetBufferSpy) SetWriteBuffer(byteCount int) error {
	self.writeBufferByteCount = byteCount
	return nil
}

func TestPlatformPacketConnClampsQuicSocketRequests(t *testing.T) {
	forEachIpVersion(t, func(t *testing.T, ipVersion int) {
		packetConn, err := net.ListenPacket(testUdpNetwork(ipVersion), testLoopbackHostPort(ipVersion, 0))
		if err != nil {
			t.Fatal(err)
		}
		defer packetConn.Close()
		spy := &packetBufferSpy{PacketConn: packetConn}
		capped := capPlatformPacketConn(spy, 256, 128)
		readSetter := capped.(interface{ SetReadBuffer(int) error })
		writeSetter := capped.(interface{ SetWriteBuffer(int) error })
		if err := readSetter.SetReadBuffer(7 * 1024 * 1024); err != nil {
			t.Fatal(err)
		}
		if err := writeSetter.SetWriteBuffer(7 * 1024 * 1024); err != nil {
			t.Fatal(err)
		}
		if spy.readBufferByteCount != 256 || spy.writeBufferByteCount != 128 {
			t.Fatalf(
				"socket buffers = (%d, %d), want capped (256, 128)",
				spy.readBufferByteCount,
				spy.writeBufferByteCount,
			)
		}
	})
}

// The SDK desktop DeviceLocal target is intentionally repeated here instead
// of importing the parent SDK package into Connect. This pins the exact cap
// which quic-go's fixed 7 MiB request must not override in the simulator.
func TestPlatformPacketConnClampsQuicRequestToDeviceMemoryTarget(t *testing.T) {
	const deviceMemoryTargetByteCount = ByteCount(20 * 1024 * 1024)
	const quicSocketBufferRequestByteCount = 7 * 1024 * 1024

	settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(
		deviceMemoryTargetByteCount,
	)
	// the phone sizes since R20: a carrier per peer, each with small sockets
	wantReadBufferByteCount := kib(32)
	wantWriteBufferByteCount := kib(16)
	if settings.H3SocketReadBufferByteCount != wantReadBufferByteCount ||
		settings.H3SocketWriteBufferByteCount != wantWriteBufferByteCount {
		t.Fatalf(
			"device-target socket caps = (%d, %d), want (%d, %d)",
			settings.H3SocketReadBufferByteCount,
			settings.H3SocketWriteBufferByteCount,
			wantReadBufferByteCount,
			wantWriteBufferByteCount,
		)
	}

	spy := &packetBufferSpy{}
	capped := capPlatformPacketConn(
		spy,
		settings.H3SocketReadBufferByteCount,
		settings.H3SocketWriteBufferByteCount,
	)
	readSetter := capped.(interface{ SetReadBuffer(int) error })
	writeSetter := capped.(interface{ SetWriteBuffer(int) error })
	if err := readSetter.SetReadBuffer(quicSocketBufferRequestByteCount); err != nil {
		t.Fatal(err)
	}
	if err := writeSetter.SetWriteBuffer(quicSocketBufferRequestByteCount); err != nil {
		t.Fatal(err)
	}
	if spy.readBufferByteCount != int(wantReadBufferByteCount) ||
		spy.writeBufferByteCount != int(wantWriteBufferByteCount) {
		t.Fatalf(
			"quic-go socket requests resolved to (%d, %d), want capped (%d, %d)",
			spy.readBufferByteCount,
			spy.writeBufferByteCount,
			wantReadBufferByteCount,
			wantWriteBufferByteCount,
		)
	}
}

func TestPlatformPacketConnPreservesUDPFastPath(t *testing.T) {
	forEachIpVersion(t, func(t *testing.T, ipVersion int) {
		udpConn, err := net.ListenUDP(testUdpNetwork(ipVersion), &net.UDPAddr{IP: testUnspecifiedIp(ipVersion)})
		if err != nil {
			t.Fatal(err)
		}
		defer udpConn.Close()

		packetConn := capPlatformPacketConn(udpConn, 256, 128)
		capped, ok := packetConn.(*cappedUDPConn)
		if !ok {
			t.Fatalf("UDP cap wrapper = %T, want *cappedUDPConn", packetConn)
		}
		if capped.readBufferByteCount != 256 || capped.writeBufferByteCount != 128 {
			t.Fatalf(
				"UDP limits = (%d, %d), want (256, 128)",
				capped.readBufferByteCount,
				capped.writeBufferByteCount,
			)
		}
		if _, ok := packetConn.(interface {
			SyscallConn() (syscall.RawConn, error)
			SetReadBuffer(int) error
			ReadMsgUDP([]byte, []byte) (int, int, int, *net.UDPAddr, error)
			WriteMsgUDP([]byte, []byte, *net.UDPAddr) (int, int, error)
		}); !ok {
			t.Fatalf("UDP cap wrapper %T lost QUIC OOB/ECN methods", packetConn)
		}
	})
}

// Packets quic-go writes through a capped socket allocate nothing: the cap
// names its socket to quic-go (quic.NetUDPConner), which writes it directly
// with no socket address allocated for each packet, where it wrote through the
// cap's WriteMsgUDP (memory_bound_scratch_transport_test.go, the h3 message).
//
// The count is the writes' own. The first write starts the transport's
// reader, which takes the packet buffers it reads into from quic-go's
// process-wide free list, and the list makes them when it has none (64
// buffers, 128 allocations, in one count of 100 writes). The reader runs
// inside AllocsPerRun's runs whenever the measuring goroutine yields, so the
// count begins once the reader is parked in its read.
func TestPlatformPacketConnLetsQuicWriteWithoutAllocating(t *testing.T) {
	forEachIpVersion(t, func(t *testing.T, ipVersion int) {
		udpConn, err := net.ListenUDP(testUdpNetwork(ipVersion), &net.UDPAddr{IP: net.ParseIP(testLoopbackIp(ipVersion))})
		if err != nil {
			t.Fatal(err)
		}
		defer udpConn.Close()
		peer, err := net.ListenUDP(testUdpNetwork(ipVersion), &net.UDPAddr{IP: net.ParseIP(testLoopbackIp(ipVersion))})
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()

		transport := &quic.Transport{Conn: capPlatformPacketConn(udpConn, 256*1024, 256*1024)}
		defer transport.Close()
		packet := make([]byte, 100)
		to := peer.LocalAddr()
		if _, err := transport.WriteTo(packet, to); err != nil {
			t.Fatal(err)
		}
		waitQuicTransportReading(t)
		allocations := testing.AllocsPerRun(100, func() {
			if _, err := transport.WriteTo(packet, to); err != nil {
				panic(err)
			}
		})
		if allocations != 0 {
			t.Fatalf("a packet written allocated %f objects, want 0", allocations)
		}
	})
}

// Waits until a quic-go transport's reader is parked in its socket read,
// having taken the packet buffer it reads into.
func waitQuicTransportReading(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n == len(buf) {
			buf = make([]byte, 2*len(buf))
			continue
		}
		for _, goroutine := range strings.Split(string(buf[:n]), "\n\n") {
			header, _, _ := strings.Cut(goroutine, "\n")
			if strings.Contains(header, "[IO wait") && strings.Contains(goroutine, "quic-go.(*Transport).listen(") {
				return
			}
		}
		if !time.Now().Before(deadline) {
			t.Fatal("the transport's reader never parked in its read")
		}
		time.Sleep(time.Millisecond)
	}
}
