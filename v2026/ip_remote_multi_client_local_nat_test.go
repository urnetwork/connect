package connect

// The multi client's local nat takes its profile and ledger from the client's
// owner (MultiClientSettings.LocalUserNatSettings): its fixed claim, its flows
// and its queued packets are charged to the owner's ledger, a full ledger
// refuses a new local flow, and a nat the ledger refuses at construction is
// admitted by a later local send once the ledger has room. Without the setting
// the nat keeps connect's default profile with no ledger.
//
// The flows go over in-memory upstreams through the client's local dial seam,
// under a route-local rule for every destination, with an empty generator, so
// nothing reaches a provider. The nat's dispatch hook orders the test after
// each packet's admission: a flow the ledger admits is charged by then, and a
// flow it refuses has no sequence and never dials.

import (
	"context"
	"errors"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

var multiClientLocalNatDestinationIp = net.ParseIP("203.0.113.40")

type multiClientLocalNatClient struct {
	multi  *RemoteUserNatMultiClient
	source TransferPath
	// each dialed address
	dials chan string
	// one for each packet the nat admitted at construction has handled
	processed chan struct{}

	stateLock sync.Mutex
	upstreams []net.Conn
}

// A multi client whose local route is every destination, dialing in-memory
// upstreams that read and discard.
func newMultiClientLocalNatClient(t *testing.T, configure func(*MultiClientSettings)) *multiClientLocalNatClient {
	t.Helper()
	client := &multiClientLocalNatClient{
		source:    SourceId(NewId()),
		dials:     make(chan string, 64),
		processed: make(chan struct{}, 64),
	}
	settings := DefaultMultiClientSettings()
	settings.EventEpoch = 10 * time.Millisecond
	settings.HeartbeatInterval = 0
	settings.ProviderProbe = false
	settings.IpAssocSettings = nil
	settings.SecurityPolicyGenerator = DefaultSecurityPolicyWithStats
	settings.LocalDialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			local, remote := net.Pipe()
			go func() {
				defer remote.Close()
				buffer := make([]byte, 2048)
				for {
					if _, err := remote.Read(buffer); err != nil {
						return
					}
				}
			}()
			func() {
				client.stateLock.Lock()
				defer client.stateLock.Unlock()
				client.upstreams = append(client.upstreams, remote)
			}()
			client.dials <- address
			return local, nil
		},
	}
	configure(settings)
	client.multi = NewRemoteUserNatMultiClient(
		context.Background(),
		&testingEmptyMultiClientGenerator{},
		func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, _ []byte) {},
		protocol.ProvideMode_Public,
		settings,
	)
	if nat := client.multi.localUserNat; nat != nil {
		// before any packet is published
		nat.afterSendPacketForTest = func() { client.processed <- struct{}{} }
	}
	client.multi.SetBlockActionOverrides([]*BlockActionOverride{{
		OverrideId:    NewId(),
		Hosts:         []string{"0.0.0.0/0"},
		BlockOverride: &BlockOverride{Block: false},
		RouteOverride: &RouteOverride{Local: true},
	}})
	t.Cleanup(func() {
		client.close(t)
	})
	return client
}

// Joins the client and its nat, and closes the upstreams. Idempotent.
func (self *multiClientLocalNatClient) close(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := self.multi.CloseAndWait(ctx); err != nil {
		t.Errorf("join the multi client: %v", err)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, upstream := range self.upstreams {
		upstream.Close()
	}
	self.upstreams = nil
}

// Sends one flow's opening packet to the destination port, udp or a tcp syn,
// and returns whether the client took it.
func (self *multiClientLocalNatClient) send(ipProtocol IpProtocol, sourcePort int, destinationPort int) bool {
	var packet []byte
	if ipProtocol == IpProtocolTcp {
		packet = neverLocalSweepPacket(IpProtocolTcp, multiClientLocalNatDestinationIp, destinationPort, sourcePort, true, nil)
	} else {
		packet = neverLocalSweepPacket(IpProtocolUdp, multiClientLocalNatDestinationIp, destinationPort, sourcePort, false, []byte("hello"))
	}
	pooled := MessagePoolCopy(packet)
	if !self.multi.SendPacket(self.source, protocol.ProvideMode_Network, pooled, 0) {
		MessagePoolReturn(pooled)
		return false
	}
	return true
}

// Waits for the nat admitted at construction to handle one packet.
func (self *multiClientLocalNatClient) waitProcessed(t *testing.T) {
	t.Helper()
	select {
	case <-self.processed:
	case <-time.After(5 * time.Second):
		t.Fatal("the local nat did not handle the packet")
	}
}

func (self *multiClientLocalNatClient) waitDial(t *testing.T, destinationPort int) {
	t.Helper()
	want := net.JoinHostPort(multiClientLocalNatDestinationIp.String(), strconv.Itoa(destinationPort))
	select {
	case got := <-self.dials:
		if got != want {
			t.Fatalf("dialed %s, want %s", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("nothing dialed %s", want)
	}
}

func (self *multiClientLocalNatClient) requireNoDial(t *testing.T) {
	t.Helper()
	select {
	case got := <-self.dials:
		t.Fatalf("dialed %s, want no dial", got)
	default:
	}
}

// The owner's profile: connect's default with its own flow caps, per-source
// caps and a ledger.
func multiClientLocalNatOwnerSettings(budget *TransferMemoryBudget) *LocalUserNatSettings {
	settings := DefaultLocalUserNatSettings()
	settings.MemoryBudget = budget
	settings.UdpBufferSettings.UserLimit = 3
	settings.UdpBufferSettings.GlobalLimit = 7
	settings.TcpBufferSettings.UserLimit = 5
	settings.TcpBufferSettings.GlobalLimit = 11
	return settings
}

// Without the owner's settings the nat keeps connect's default profile: no
// ledger, the default caps with no per-source cap, the default queue depth,
// and the client's dial seam.
func TestMultiClientLocalNatWithoutOwnerSettingsKeepsTheDefaultProfile(t *testing.T) {
	client := newMultiClientLocalNatClient(t, func(*MultiClientSettings) {})
	if client.multi.localUserNat == nil || client.multi.localUserNatAdmission != nil {
		t.Fatal("the client did not build its local nat at construction")
	}
	natSettings := client.multi.localUserNat.settings
	defaults := DefaultLocalUserNatSettings()
	if natSettings.MemoryBudget != nil || natSettings.UdpBufferSettings.MemoryBudget != nil || natSettings.TcpBufferSettings.MemoryBudget != nil {
		t.Fatal("the nat has a ledger")
	}
	if natSettings.SequenceBufferSize != defaults.SequenceBufferSize ||
		natSettings.UdpBufferSettings.GlobalLimit != defaults.UdpBufferSettings.GlobalLimit ||
		natSettings.TcpBufferSettings.GlobalLimit != defaults.TcpBufferSettings.GlobalLimit ||
		natSettings.UdpBufferSettings.SequenceBufferSize != defaults.UdpBufferSettings.SequenceBufferSize ||
		natSettings.TcpBufferSettings.SequenceBufferSize != defaults.TcpBufferSettings.SequenceBufferSize {
		t.Fatalf("the nat's profile (queue %d, udp cap %d, tcp cap %d) is not the default's (queue %d, udp cap %d, tcp cap %d)",
			natSettings.SequenceBufferSize, natSettings.UdpBufferSettings.GlobalLimit, natSettings.TcpBufferSettings.GlobalLimit,
			defaults.SequenceBufferSize, defaults.UdpBufferSettings.GlobalLimit, defaults.TcpBufferSettings.GlobalLimit)
	}
	if natSettings.UdpBufferSettings.UserLimit != 0 || natSettings.TcpBufferSettings.UserLimit != 0 {
		t.Fatal("the nat has a per-source cap")
	}
	if natSettings.Log == nil || natSettings.NoEgress {
		t.Fatalf("the nat has log %v and no egress %t", natSettings.Log, natSettings.NoEgress)
	}

	if !client.send(IpProtocolUdp, 41000, 443) {
		t.Fatal("the client refused a local packet")
	}
	client.waitProcessed(t)
	client.waitDial(t, 443)
}

// With the owner's settings the nat is built from a copy of them: the owner's
// caps and ledger, no per-source cap, and the client's dial seam. Its fixed
// claim, then each local flow, is charged to the ledger. A flow the full ledger
// refuses never dials and charges nothing, while the flows it admitted stay
// open. The joined client leaves the ledger as it found it, and the owner's
// settings unchanged.
func TestMultiClientLocalNatChargesItsOwnersLedger(t *testing.T) {
	budget := NewTransferMemoryBudget(16 * 1024 * 1024)
	ownerSettings := multiClientLocalNatOwnerSettings(budget)
	ownerUdpBufferSettings, ownerTcpBufferSettings := ownerSettings.UdpBufferSettings, ownerSettings.TcpBufferSettings
	client := newMultiClientLocalNatClient(t, func(settings *MultiClientSettings) {
		settings.LocalUserNatSettings = ownerSettings
	})
	nat := client.multi.localUserNat
	if nat == nil {
		t.Fatal("the ledger refused the nat")
	}
	if used := budget.UsedByteCount(); used != natMemoryFixedBytes {
		t.Fatalf("the ledger holds %d bytes for the nat, want its fixed claim %d", used, natMemoryFixedBytes)
	}
	natSettings := nat.settings
	if natSettings.MemoryBudget != budget || natSettings.UdpBufferSettings.MemoryBudget != budget || natSettings.TcpBufferSettings.MemoryBudget != budget {
		t.Fatal("the nat does not charge the owner's ledger")
	}
	if natSettings.UdpBufferSettings.GlobalLimit != 7 || natSettings.TcpBufferSettings.GlobalLimit != 11 ||
		natSettings.UdpBufferSettings.UserLimit != 0 || natSettings.TcpBufferSettings.UserLimit != 0 {
		t.Fatalf("the nat has caps udp %d/%d and tcp %d/%d, want the owner's 7 and 11 with no per-source cap",
			natSettings.UdpBufferSettings.GlobalLimit, natSettings.UdpBufferSettings.UserLimit,
			natSettings.TcpBufferSettings.GlobalLimit, natSettings.TcpBufferSettings.UserLimit)
	}
	if ownerSettings.UdpBufferSettings != ownerUdpBufferSettings || ownerSettings.TcpBufferSettings != ownerTcpBufferSettings ||
		ownerUdpBufferSettings.UserLimit != 3 || ownerTcpBufferSettings.UserLimit != 5 ||
		ownerUdpBufferSettings.DialContextSettings == client.multi.settings.LocalDialContextSettings ||
		ownerSettings.Log != nil {
		t.Fatal("the client wrote the owner's settings")
	}

	// room for one udp and one tcp flow beside the fixed claim and the room
	// flows leave for data, and less than half a flow more for their packets
	udpClaim := natUdpFlowMemoryByteCount(natSettings.UdpBufferSettings)
	tcpClaim := natTcpFlowMemoryByteCount(natSettings.TcpBufferSettings)
	budget.SetTotalByteCount(natMemoryFixedBytes + natFlowDataRoomBytes + udpClaim + tcpClaim + min(udpClaim, tcpClaim)/2)

	for i, c := range []struct {
		ipProtocol IpProtocol
		port       int
		claim      ByteCount
		admitted   bool
	}{
		{ipProtocol: IpProtocolUdp, port: 1001, claim: udpClaim, admitted: true},
		{ipProtocol: IpProtocolTcp, port: 1002, claim: tcpClaim, admitted: true},
		{ipProtocol: IpProtocolUdp, port: 1003, claim: udpClaim, admitted: false},
		{ipProtocol: IpProtocolTcp, port: 1004, claim: tcpClaim, admitted: false},
	} {
		// an earlier flow may release its opening packet's claim meanwhile, so
		// a flow's charge is told by half its claim; the flows' full claims are
		// checked once they are all open
		before := budget.UsedByteCount()
		if !client.send(c.ipProtocol, 42000+i, c.port) {
			t.Fatalf("flow %d: the client refused the packet", i)
		}
		client.waitProcessed(t)
		charged := budget.UsedByteCount() - before
		if c.admitted {
			if charged < c.claim/2 {
				t.Fatalf("flow %d (%v): the ledger was charged %d for a flow of %d", i, c.ipProtocol, charged, c.claim)
			}
			client.waitDial(t, c.port)
		} else if c.claim/2 <= charged {
			t.Fatalf("flow %d (%v): the full ledger was charged %d for a flow of %d", i, c.ipProtocol, charged, c.claim)
		}
		if total := budget.TotalByteCount(); total < budget.UsedByteCount() {
			t.Fatalf("flow %d: the ledger holds %d of %d", i, budget.UsedByteCount(), total)
		}
	}
	// the refused flows have no sequence to dial
	client.requireNoDial(t)
	if used := budget.UsedByteCount(); used < natMemoryFixedBytes+udpClaim+tcpClaim {
		t.Fatalf("the ledger holds %d, want the nat and its two open flows, %d", used, natMemoryFixedBytes+udpClaim+tcpClaim)
	}

	client.close(t)
	if used := budget.UsedByteCount(); used != 0 {
		t.Fatalf("the joined client leaves %d bytes in the ledger", used)
	}
	if reserved, released := budget.Counts(); reserved != released {
		t.Fatalf("the ledger reserved %d and released %d", reserved, released)
	}
}

// A ledger that refuses the nat at construction leaves the client with no local
// route: a local send is refused and dials nothing, and charges nothing. The
// first local send after the ledger has room admits the nat, charges its fixed
// claim and takes the packet. The joined client releases it.
func TestMultiClientLocalNatRefusedAtConstructionIsAdmittedOnceItsLedgerHasRoom(t *testing.T) {
	budget := NewTransferMemoryBudget(natMemoryFixedBytes - 1)
	client := newMultiClientLocalNatClient(t, func(settings *MultiClientSettings) {
		settings.LocalUserNatSettings = multiClientLocalNatOwnerSettings(budget)
	})
	if client.multi.localUserNat != nil || client.multi.localUserNatAdmission == nil {
		t.Fatal("the ledger did not refuse the nat at construction")
	}
	for i := range 2 {
		if client.send(IpProtocolUdp, 43000+i, 2000+i) {
			t.Fatalf("send %d: the client took a local packet with no local nat", i)
		}
	}
	client.requireNoDial(t)
	if used := budget.UsedByteCount(); used != 0 {
		t.Fatalf("the refused nat holds %d bytes", used)
	}

	budget.SetTotalByteCount(4 * 1024 * 1024)
	if !client.send(IpProtocolUdp, 43010, 2010) {
		t.Fatal("the client refused a local packet once its ledger had room")
	}
	client.waitDial(t, 2010)
	nat := client.multi.localNat()
	if nat == nil || nat != client.multi.localUserNatAdmission.nat.Load() {
		t.Fatal("the admitted nat is not the client's local nat")
	}
	udpClaim := natUdpFlowMemoryByteCount(nat.settings.UdpBufferSettings)
	if used := budget.UsedByteCount(); used < natMemoryFixedBytes+udpClaim {
		t.Fatalf("the ledger holds %d, want the nat's fixed claim and its flow, %d", used, natMemoryFixedBytes+udpClaim)
	}

	client.close(t)
	if used := budget.UsedByteCount(); used != 0 {
		t.Fatalf("the joined client leaves %d bytes in the ledger", used)
	}
}

// A client closed while its ledger refuses its nat admits none after, however
// much room the ledger then has, and joins cleanly.
func TestMultiClientLocalNatRefusedAtConstructionIsNotAdmittedAfterClose(t *testing.T) {
	budget := NewTransferMemoryBudget(natMemoryFixedBytes - 1)
	client := newMultiClientLocalNatClient(t, func(settings *MultiClientSettings) {
		settings.LocalUserNatSettings = multiClientLocalNatOwnerSettings(budget)
	})
	if client.multi.localUserNatAdmission == nil {
		t.Fatal("the ledger did not refuse the nat at construction")
	}
	client.close(t)
	budget.SetTotalByteCount(4 * 1024 * 1024)
	if nat := client.multi.localNat(); nat != nil {
		t.Fatal("the closed client admitted its local nat")
	}
	if used := budget.UsedByteCount(); used != 0 {
		t.Fatalf("the closed client holds %d bytes", used)
	}
	client.requireNoDial(t)
}

// A client with no local route builds the owner's nat with no egress too, so
// its dials refuse with ErrNatNoEgress and never reach the dial seam; a client
// with a local route keeps the owner's egress. The owner's own no egress is
// kept either way.
func TestMultiClientNeverRouteLocallyOwnerLocalNatHasNoEgress(t *testing.T) {
	for _, c := range []struct {
		neverLocal    bool
		ownerNoEgress bool
	}{
		{neverLocal: true, ownerNoEgress: false},
		{neverLocal: false, ownerNoEgress: false},
		{neverLocal: false, ownerNoEgress: true},
	} {
		ownerSettings := multiClientLocalNatOwnerSettings(NewTransferMemoryBudget(4 * 1024 * 1024))
		ownerSettings.NoEgress = c.ownerNoEgress
		client := newNeverLocalSweepClient(t, c.neverLocal, func(settings *MultiClientSettings) {
			settings.LocalUserNatSettings = ownerSettings
		})
		noEgress := c.neverLocal || c.ownerNoEgress
		natSettings := client.multi.localUserNat.settings
		if natSettings.NoEgress != noEgress || natSettings.IcmpBufferSettings.noEgress != noEgress {
			t.Fatalf("never local %t, owner no egress %t: nat no egress %t, echo no egress %t",
				c.neverLocal, c.ownerNoEgress, natSettings.NoEgress, natSettings.IcmpBufferSettings.noEgress)
		}
		if ownerSettings.NoEgress != c.ownerNoEgress {
			t.Fatal("the client wrote the owner's no egress")
		}
		for _, dial := range []func(context.Context, string, string) (net.Conn, error){
			natSettings.TcpBufferSettings.DialContext,
			natSettings.UdpBufferSettings.DialContext,
		} {
			for _, network := range []string{"tcp", "udp"} {
				before := client.dialCount.Load()
				conn, err := dial(context.Background(), network, "198.51.100.3:25")
				if conn != nil {
					conn.Close()
					t.Fatalf("never local %t: a %s dial connected", c.neverLocal, network)
				}
				reached := client.dialCount.Load() != before
				if noEgress && (!errors.Is(err, ErrNatNoEgress) || reached) {
					t.Fatalf("never local %t, owner no egress %t: a %s dial: err %v, reached the dial seam %t",
						c.neverLocal, c.ownerNoEgress, network, err, reached)
				}
				if !noEgress && !reached {
					t.Fatalf("a %s dial of a client with a local route did not reach the dial seam", network)
				}
			}
		}
	}
}
