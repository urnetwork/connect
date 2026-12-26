// Memory bounds of the local user nat's flow tables (ip.go, ip_icmp.go,
// ip_nat_memory.go) as flows churn. The iOS network extension runs for days
// under a jetsam limit of about 50 MB, so the tables keyed by flow and source
// must stay inside a bound the settings fix, however many flows an app opens.
//
// Each test drives one protocol's flows through LocalUserNat.SendPacket in a
// synctest bubble, over in-memory upstreams (net.Pipe for TCP and UDP, a fake
// echo backend for ICMP), in rounds of 4, 16 and 64 times the global cap. The
// measures are structural: the open upstream sockets, overall and per source,
// and the nat's byte ledger (LocalUserNatSettings.MemoryBudget), which every
// flow claims its retained buffers from. After each round the flows go idle,
// and the idle reap must return every socket and every flow claim.
package connect

import (
	"context"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The in-memory upstreams a memory bound nat dials, counted by destination
// host. Each test's sources send to their own destination, so a host count is
// a per-source count.
type memoryBoundNatUpstreams struct {
	stateLock      sync.Mutex
	hostOpenCounts map[string]int
	openCount      int
}

func newMemoryBoundNatUpstreams() *memoryBoundNatUpstreams {
	return &memoryBoundNatUpstreams{
		hostOpenCounts: map[string]int{},
	}
}

// Counts one upstream open to host, and returns its idempotent close.
func (self *memoryBoundNatUpstreams) open(host string) func() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.hostOpenCounts[host] += 1
	self.openCount += 1
	var once sync.Once
	return func() {
		once.Do(func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.hostOpenCounts[host] -= 1
			if self.hostOpenCounts[host] == 0 {
				delete(self.hostOpenCounts, host)
			}
			self.openCount -= 1
		})
	}
}

// The open upstreams, and the most open to one host.
func (self *memoryBoundNatUpstreams) counts() (openCount int, maxHostOpenCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, hostOpenCount := range self.hostOpenCounts {
		maxHostOpenCount = max(maxHostOpenCount, hostOpenCount)
	}
	return self.openCount, maxHostOpenCount
}

// Dials an in-memory upstream whose far end discards what the flow writes.
func (self *memoryBoundNatUpstreams) dial(ctx context.Context, network string, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	local, remote := net.Pipe()
	go io.Copy(io.Discard, remote)
	return &memoryBoundNatConn{
		Conn:    local,
		release: self.open(host),
	}, nil
}

// An upstream that uncounts itself when the flow closes it.
type memoryBoundNatConn struct {
	net.Conn
	release func()
}

func (self *memoryBoundNatConn) Close() error {
	err := self.Conn.Close()
	self.release()
	return err
}

// An echo backend that answers nothing and uncounts itself when the flow
// closes it. A read waits for its deadline, as the socket backend does.
type memoryBoundNatEcho struct {
	closed    chan struct{}
	closeOnce sync.Once
	release   func()
}

func (self *memoryBoundNatEcho) WriteEcho(deadline time.Time, ttl int, sequenceNumber uint16, payload []byte) error {
	return nil
}

func (self *memoryBoundNatEcho) ReadEcho(deadline time.Time) (uint16, []byte, error) {
	var timeout <-chan time.Time
	if !deadline.IsZero() {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case <-timeout:
		return 0, nil, os.ErrDeadlineExceeded
	case <-self.closed:
		return 0, nil, net.ErrClosed
	}
}

func (self *memoryBoundNatEcho) Close() {
	self.closeOnce.Do(func() {
		close(self.closed)
		self.release()
	})
}

// One protocol's flow table under churn: its caps, its idle reap, the claim
// each of its flows takes from the ledger, how its settings route upstreams to
// the counter, and one packet that opens flow index i.
type memoryBoundNatProtocol struct {
	userLimit   int
	globalLimit int
	idleTimeout time.Duration
	flowClaim   func(settings *LocalUserNatSettings) ByteCount
	configure   func(settings *LocalUserNatSettings, upstreams *memoryBoundNatUpstreams)
	packet      func(sourceIp net.IP, destinationIp net.IP, i int) []byte
}

// Drives flows of one protocol through a budgeted nat in rounds of 4, 16 and
// 64 times its global cap, from four sources of which the first opens every
// other flow, so both the per-source and the global cap bind. After every
// packet: open upstreams at most the global cap, at most the per-source cap to
// any one source, and the ledger at most the fixed claim plus a full table of
// flow claims. After every round the flows idle out, and every upstream and
// flow claim is returned. The bound each round reaches is the same: it is a
// function of the settings, not of how many flows were opened.
func testMemoryBoundNatFlowChurn(t *testing.T, natProtocol memoryBoundNatProtocol) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		upstreams := newMemoryBoundNatUpstreams()
		// large enough that only the flow caps bind
		budget := NewTransferMemoryBudget(mib(64))
		settings := DefaultLocalUserNatSettings()
		settings.Log = NewNoopLogger()
		settings.MemoryBudget = budget
		natProtocol.configure(settings, upstreams)
		nat, err := TryNewLocalUserNat(ctx, "memory-bound", settings)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			cancel()
			if err := nat.CloseAndWait(context.Background()); err != nil {
				t.Errorf("nat close: %v", err)
			}
		}()
		if used := budget.UsedByteCount(); used != natMemoryFixedBytes {
			t.Fatalf("a new nat holds %d bytes, want its fixed claim %d", used, natMemoryFixedBytes)
		}
		// the claims of the settings the nat normalized
		flowClaim := natProtocol.flowClaim(nat.settings)
		bound := natMemoryFixedBytes + ByteCount(natProtocol.globalLimit)*flowClaim

		const sourceCount = 4
		sources := make([]TransferPath, sourceCount)
		for s := range sources {
			sources[s] = SourceId(NewId())
		}
		sourceIp := net.IPv4(192, 0, 2, 10).To4()
		destinationIpOf := func(s int) net.IP {
			return net.IPv4(203, 0, 113, byte(1+s)).To4()
		}

		peakOpenCounts := []int{}
		for _, scale := range []int{4, 16, 64} {
			flowCount := scale * natProtocol.globalLimit
			peakOpenCount := 0
			peakHostOpenCount := 0
			peakUsed := ByteCount(0)
			for i := range flowCount {
				s := 0
				if i%2 == 1 {
					s = 1 + (i/2)%(sourceCount-1)
				}
				packet := natProtocol.packet(sourceIp, destinationIpOf(s), i)
				if !nat.SendPacket(sources[s], protocol.ProvideMode_Network, packet, time.Second) {
					MessagePoolReturn(packet)
					t.Fatalf("x%d flow %d: the nat refused the packet", scale, i)
				}
				synctest.Wait()

				openCount, maxHostOpenCount := upstreams.counts()
				used := budget.UsedByteCount()
				if natProtocol.globalLimit < openCount {
					t.Fatalf("x%d flow %d: %d upstreams open, over the global cap %d", scale, i, openCount, natProtocol.globalLimit)
				}
				if natProtocol.userLimit < maxHostOpenCount {
					t.Fatalf("x%d flow %d: %d upstreams open for one source, over the source cap %d", scale, i, maxHostOpenCount, natProtocol.userLimit)
				}
				if bound < used {
					t.Fatalf("x%d flow %d: the nat holds %d bytes, over the bound %d (fixed %d + %d flows of %d)", scale, i, used, bound, natMemoryFixedBytes, natProtocol.globalLimit, flowClaim)
				}
				peakOpenCount = max(peakOpenCount, openCount)
				peakHostOpenCount = max(peakHostOpenCount, maxHostOpenCount)
				peakUsed = max(peakUsed, used)
			}
			// the caps, not the input, are what bind
			if peakOpenCount != natProtocol.globalLimit || peakHostOpenCount != natProtocol.userLimit {
				t.Fatalf("x%d: peak %d upstreams and %d for one source, want the caps %d and %d", scale, peakOpenCount, peakHostOpenCount, natProtocol.globalLimit, natProtocol.userLimit)
			}
			peakOpenCounts = append(peakOpenCounts, peakOpenCount)
			t.Logf("x%d (%d flows): peak %d upstreams, %d for one source, ledger %d of bound %d", scale, flowCount, peakOpenCount, peakHostOpenCount, peakUsed, bound)

			// idle flows are reaped with every claim they held
			time.Sleep(2 * natProtocol.idleTimeout)
			synctest.Wait()
			if openCount, _ := upstreams.counts(); openCount != 0 {
				t.Fatalf("x%d: %d upstreams still open after the idle timeout", scale, openCount)
			}
			if used := budget.UsedByteCount(); used != natMemoryFixedBytes {
				t.Fatalf("x%d: the idle nat holds %d bytes, want its fixed claim %d", scale, used, natMemoryFixedBytes)
			}
		}
		for _, peakOpenCount := range peakOpenCounts[1:] {
			if peakOpenCount != peakOpenCounts[0] {
				t.Fatalf("peak upstreams by round %v grew with the input", peakOpenCounts)
			}
		}
	})
}

// UDP flows: every datagram from a new source port opens a flow.
func TestMemoryBoundNatLocalUdpFlowChurn(t *testing.T) {
	testMemoryBoundNatFlowChurn(t, memoryBoundNatProtocol{
		userLimit:   4,
		globalLimit: 8,
		idleTimeout: DefaultUdpBufferSettings().IdleTimeout,
		flowClaim: func(settings *LocalUserNatSettings) ByteCount {
			return natUdpFlowMemoryByteCount(settings.UdpBufferSettings)
		},
		configure: func(settings *LocalUserNatSettings, upstreams *memoryBoundNatUpstreams) {
			settings.UdpBufferSettings.UserLimit = 4
			settings.UdpBufferSettings.GlobalLimit = 8
			// net.Pipe has no pollable descriptor: the portable per-flow reader
			settings.UdpBufferSettings.SocketReadShardCount = 0
			settings.UdpBufferSettings.SharedSocketLifecycle = false
			settings.UdpBufferSettings.DialContextSettings = &DialContextSettings{DialContext: upstreams.dial}
		},
		packet: func(sourceIp net.IP, destinationIp net.IP, i int) []byte {
			return MessagePoolCopy(ipOosUdpPacket(&IpPath{
				Version:         4,
				Protocol:        IpProtocolUdp,
				SourceIp:        sourceIp,
				SourcePort:      10000 + i,
				DestinationIp:   destinationIp,
				DestinationPort: 443,
			}, []byte("ping")))
		},
	})
}

// TCP flows: every SYN from a new source port opens a flow.
func TestMemoryBoundNatLocalTcpFlowChurn(t *testing.T) {
	testMemoryBoundNatFlowChurn(t, memoryBoundNatProtocol{
		userLimit:   4,
		globalLimit: 8,
		idleTimeout: DefaultTcpBufferSettings().IdleTimeout,
		flowClaim: func(settings *LocalUserNatSettings) ByteCount {
			// the funded claim, at least the cold claim a flow opens with
			return natTcpFundedFlowMemoryByteCount(settings.TcpBufferSettings)
		},
		configure: func(settings *LocalUserNatSettings, upstreams *memoryBoundNatUpstreams) {
			settings.TcpBufferSettings.UserLimit = 4
			settings.TcpBufferSettings.GlobalLimit = 8
			settings.TcpBufferSettings.DialContextSettings = &DialContextSettings{DialContext: upstreams.dial}
		},
		packet: func(sourceIp net.IP, destinationIp net.IP, i int) []byte {
			return MessagePoolCopy(ipOosTcpPacketSequence(&IpPath{
				Version:         4,
				Protocol:        IpProtocolTcp,
				SourceIp:        sourceIp,
				SourcePort:      10000 + i,
				DestinationIp:   destinationIp,
				DestinationPort: 443,
			}, tcpFlagSyn, 1000, nil))
		},
	})
}

// ICMP echo flows: every echo request with a new identifier opens a flow.
func TestMemoryBoundNatLocalIcmpFlowChurn(t *testing.T) {
	testMemoryBoundNatFlowChurn(t, memoryBoundNatProtocol{
		userLimit:   4,
		globalLimit: 8,
		idleTimeout: DefaultIcmpBufferSettings().IdleTimeout,
		flowClaim: func(settings *LocalUserNatSettings) ByteCount {
			return natIcmpFlowMemoryByteCount(settings.IcmpBufferSettings)
		},
		configure: func(settings *LocalUserNatSettings, upstreams *memoryBoundNatUpstreams) {
			settings.IcmpBufferSettings.UserLimit = 4
			settings.IcmpBufferSettings.GlobalLimit = 8
			settings.IcmpBufferSettings.newEgressForTest = func(ctx context.Context, ipVersion int, destinationIp net.IP, settings *IcmpBufferSettings) (icmpEgress, error) {
				return &memoryBoundNatEcho{
					closed:  make(chan struct{}),
					release: upstreams.open(destinationIp.String()),
				}, nil
			}
		},
		packet: func(sourceIp net.IP, destinationIp net.IP, i int) []byte {
			return MessagePoolCopy(testingIcmp4EchoPacket(sourceIp.String(), destinationIp.String(), 1000+i, 1, []byte("ping")))
		},
	})
}
