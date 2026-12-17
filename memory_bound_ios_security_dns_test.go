package connect

// Count caps of the device's own security policy and of its upgrade mux that
// the sdk's iOS policy leaves at connect's defaults, and that no ledger
// charges: the multi client's smtp guard, its dmca flow table and its security
// statistics, and the upgrade mux's reverse index, sni reassembly and dns
// flights. Local apps grow every one of them through the tun. Each test builds
// the owner as the iOS device builds it, grows its input in rounds past the
// cap, and judges what the owners retain, and what the cap allows them to
// retain, against memoryBoundIosUnledgeredByteCount
// (memory_bound_ios_caps_test.go).

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"unsafe"

	"github.com/urnetwork/connect/protocol"
)

// The least stack a goroutine is charged here. A goroutine starts smaller, but
// one that has run a dns or tls path keeps more, and the phone measured 35 to
// 59 KiB on the transfer workers.
const memoryBoundIosSecurityDnsGoroutineStackByteCount = 8 * 1024

// One round's measures, taken in its bubble where it has one and judged
// outside it, so a round past the bound does not hide the rounds after it
// (synctest.Test ends the test when its bubble fails).
type memoryBoundIosSecurityDnsRound struct {
	inputCount        int
	limit             int
	ownerCount        int
	retainedByteCount int64
}

func (self memoryBoundIosSecurityDnsRound) perOwnerByteCount() int64 {
	return self.retainedByteCount / int64(max(1, self.ownerCount))
}

// Judges the rounds: the owners are exactly min(input, limit), so nothing
// bounds them earlier, and both what they retain and what the limit allows
// them to retain fit the unledgered allowance.
func judgeMemoryBoundIosSecurityDnsRounds(t *testing.T, owner string, setting string, rounds []memoryBoundIosSecurityDnsRound) {
	t.Helper()
	for _, round := range rounds {
		t.Logf("[memory-bound-ios] %s input=%d limit=%d owners=%d retained=%d per_owner=%d limit_bound=%d allowance=%d",
			owner, round.inputCount, round.limit, round.ownerCount, round.retainedByteCount,
			round.perOwnerByteCount(), int64(round.limit)*round.perOwnerByteCount(), memoryBoundIosUnledgeredByteCount)
	}
	for _, round := range rounds {
		if round.ownerCount != min(round.inputCount, round.limit) {
			t.Errorf("%d %s for an input of %d under a cap of %d", round.ownerCount, owner, round.inputCount, round.limit)
		}
		if memoryBoundIosUnledgeredByteCount < round.retainedByteCount {
			t.Errorf("an input of %d %s retains %d bytes, past the %d an unledgered count may hold on iOS",
				round.inputCount, owner, round.retainedByteCount, memoryBoundIosUnledgeredByteCount)
		}
		if bound := int64(round.limit) * round.perOwnerByteCount(); memoryBoundIosUnledgeredByteCount < bound {
			t.Errorf("%s %d allows %d bytes of %s (%d each), past the %d an unledgered count may hold on iOS",
				setting, round.limit, bound, owner, round.perOwnerByteCount(), memoryBoundIosUnledgeredByteCount)
		}
	}
}

// The goroutines of the caller's synctest bubble.
func memoryBoundIosSecurityDnsBubbleGoroutineCount(t *testing.T) int {
	t.Helper()
	stacks := make([]byte, 1024*1024)
	for {
		n := runtime.Stack(stacks, true)
		if n < len(stacks) {
			stacks = stacks[:n]
			break
		}
		stacks = make([]byte, 2*len(stacks))
	}
	goroutines := strings.Split(string(stacks), "\n\n")
	// the first goroutine is the caller
	header, _, _ := strings.Cut(goroutines[0], "\n")
	start := strings.Index(header, "synctest bubble ")
	if start < 0 {
		t.Fatalf("goroutine scan outside a synctest bubble: %s", header)
	}
	bubble := header[start:]
	bubble = bubble[:strings.IndexAny(bubble, "],")]
	count := 0
	for _, goroutine := range goroutines {
		header, _, _ := strings.Cut(goroutine, "\n")
		if strings.Contains(header, bubble+"]") || strings.Contains(header, bubble+",") {
			count += 1
		}
	}
	return count
}

// A tcp segment of a local app's flow, as the tun hands it to the device.
func memoryBoundIosSecurityDnsTcpPacket(source netip.AddrPort, destination netip.AddrPort, flags byte, sequenceNumber uint32, payload []byte) []byte {
	return ipOosTcpPacketSequence(&IpPath{
		Version:         4,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.IP(source.Addr().AsSlice()),
		SourcePort:      int(source.Port()),
		DestinationIp:   net.IP(destination.Addr().AsSlice()),
		DestinationPort: int(destination.Port()),
	}, flags, sequenceNumber, payload)
}

// A dns name of the full 253 bytes, unique to index and nameIndex.
func memoryBoundIosSecurityDnsLongName(index int, nameIndex int) string {
	const nameByteCount = 253
	const suffix = ".example"
	name := fmt.Sprintf("n%06d-%d", index, nameIndex)
	for {
		labelByteCount := min(63, nameByteCount-len(suffix)-len(name)-1)
		if labelByteCount <= 0 {
			break
		}
		name += "." + strings.Repeat("a", labelByteCount)
	}
	return name + suffix
}

// The multi client's smtp guard (RemoteUserNatMultiClient.smtpEgressGuard) has
// no memory budget, so only its settings (MultiClientSettings.SmtpGuardSettings)
// bound its flows, and a TCP/465 flow keeps every byte of an unfinished TLS
// ClientHello, up to smtpMaxTlsClientHelloWireBytes, until FIN, RST or a
// five-minute idle reap that runs only on a later smtp packet. The settings
// are the multi client's default under the packet tunnel's process memory
// budget, as the iOS device builds them. Rounds of half the negotiating cap,
// the cap, and 256 past MaxFlowCount flows from local apps, each sending its
// SYN and then a ClientHello that declares a 64-KiB body, one byte short of
// complete, through the multi client's SendPacket: the negotiating flows are
// exactly min(flows, MaxNegotiatingFlowCount), and the prefixes they keep (cap
// of each stream, with the flow's state and map slot) must fit
// memoryBoundIosUnledgeredByteCount, as must the cap times one flow's. The
// destinations are documentation addresses, which the device's default policy
// refuses after the smtp guard has kept the bytes, so nothing leaves. The
// guard's only clock is its idle reap, which no flow here reaches, so the
// rounds need no bubble.
func TestMemoryBoundIosSmtpClientNegotiatingFlowsFitTheUnledgeredAllowance(t *testing.T) {
	// a 64-KiB ClientHello body over five records, all but its last byte
	clientHelloBodyByteCount := 64 * 1024
	handshake := make([]byte, smtpTlsHandshakeHeaderBytes+clientHelloBodyByteCount)
	handshake[0] = tlsHandshakeClientHello
	handshake[1] = byte(clientHelloBodyByteCount >> 16)
	handshake[2] = byte(clientHelloBodyByteCount >> 8)
	handshake[3] = byte(clientHelloBodyByteCount)
	prefix := []byte{}
	for offset := 0; offset < len(handshake); offset += smtpMaxTlsRecordBytes {
		end := min(offset+smtpMaxTlsRecordBytes, len(handshake))
		prefix = append(prefix, tlsRecordTypeHandshake, tlsVersionMajor, 0x01, byte((end-offset)>>8), byte(end-offset))
		prefix = append(prefix, handshake[offset:end]...)
	}
	prefix = prefix[:len(prefix)-1]
	const segmentByteCount = 1400
	destination := netip.AddrPortFrom(netip.MustParseAddr("203.0.113.25"), smtpImplicitTlsPort)

	var guardSettings *SmtpGuardSettings
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		guardSettings = DefaultMultiClientSettings().SmtpGuardSettings
	})
	limit := guardSettings.MaxNegotiatingFlowCount

	rounds := []memoryBoundIosSecurityDnsRound{}
	for _, flowCount := range []int{max(1, limit/2), limit, guardSettings.MaxFlowCount + 256} {
		var settings *MultiClientSettings
		withMemoryBoundIosProcessMemoryBudget(t, func() {
			settings = DefaultMultiClientSettings()
		})
		settings.HeartbeatInterval = 0
		settings.ProviderProbe = false
		settings.IpAssocSettings = nil
		settings.LocalDialContextSettings, _ = testRefusingLocalDialContextSettings()
		multi := NewRemoteUserNatMultiClient(
			context.Background(),
			&testingEmptyMultiClientGenerator{},
			func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {},
			protocol.ProvideMode_Public,
			settings,
		)
		source := SourceId(NewId())
		for flowIndex := range flowCount {
			app := netip.AddrPortFrom(
				netip.AddrFrom4([4]byte{192, 0, 2, byte(1 + flowIndex/30000)}),
				uint16(20000+flowIndex%30000),
			)
			const synSequenceNumber = uint32(1000)
			multi.SendPacket(source, protocol.ProvideMode_Public, memoryBoundIosSecurityDnsTcpPacket(app, destination, tcpFlagSyn, synSequenceNumber, nil), 0)
			for offset := 0; offset < len(prefix); offset += segmentByteCount {
				end := min(offset+segmentByteCount, len(prefix))
				segment := memoryBoundIosSecurityDnsTcpPacket(app, destination, tcpFlagAck|tcpFlagPsh, synSequenceNumber+1+uint32(offset), prefix[offset:end])
				multi.SendPacket(source, protocol.ProvideMode_Public, segment, 0)
			}
		}
		round := memoryBoundIosSecurityDnsRound{
			inputCount: flowCount,
			limit:      settings.SmtpGuardSettings.MaxNegotiatingFlowCount,
		}
		func() {
			multi.smtpEgressGuard.stateLock.Lock()
			defer multi.smtpEgressGuard.stateLock.Unlock()
			for _, flow := range multi.smtpEgressGuard.flows {
				if flow.stream == nil || flow.secure || flow.rejected {
					continue
				}
				round.ownerCount += 1
				round.retainedByteCount += int64(cap(flow.stream)) +
					int64(unsafe.Sizeof(smtpFlowState{})+unsafe.Sizeof(smtpFlowKey{})+unsafe.Sizeof(uintptr(0)))
			}
		}()
		multi.Close()
		rounds = append(rounds, round)
	}
	judgeMemoryBoundIosSecurityDnsRounds(t, "negotiating smtp flows", "SmtpGuardSettings.MaxNegotiatingFlowCount", rounds)
}

// A mail client's connections through the multi client's SendPacket, built
// as the iOS device builds it, each closed by the app first: SYN, the ACK of
// the server's SYN-ACK, a TLS ClientHello on 465 (EHLO, STARTTLS, then a
// ClientHello on 587), the app's FIN, then its last ACK, of the server's FIN,
// which arrives after the FIN ended the smtp guard's flow. One more
// connection than SmtpGuardSettings.MaxNegotiatingFlowCount must pass the
// guard with no refusal (sendSmtpDropCount), and the guard holds no flow of a
// closed connection. The destinations are documentation addresses, which the
// device's default policy refuses after the guard, so nothing leaves.
func TestMemoryBoundIosSmtpClientClosedConnectionsAdmitTheNext(t *testing.T) {
	var settings *MultiClientSettings
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		settings = DefaultMultiClientSettings()
	})
	settings.HeartbeatInterval = 0
	settings.ProviderProbe = false
	settings.IpAssocSettings = nil
	settings.LocalDialContextSettings, _ = testRefusingLocalDialContextSettings()
	multi := NewRemoteUserNatMultiClient(
		context.Background(),
		&testingEmptyMultiClientGenerator{},
		func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {},
		protocol.ProvideMode_Public,
		settings,
	)
	defer multi.Close()
	source := SourceId(NewId())
	limit := settings.SmtpGuardSettings.MaxNegotiatingFlowCount
	for index := range limit + 1 {
		serverPort := uint16(smtpImplicitTlsPort)
		if index%2 == 1 {
			serverPort = smtpStartTlsPort
		}
		app := netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, 2, 1}), uint16(33000+index))
		destination := netip.AddrPortFrom(netip.MustParseAddr("203.0.113.25"), serverPort)
		sequence := uint32(1000)
		send := func(flags byte, payload []byte) {
			multi.SendPacket(source, protocol.ProvideMode_Public, memoryBoundIosSecurityDnsTcpPacket(app, destination, flags, sequence, payload), 0)
			sequence += uint32(len(payload))
			if flags&(tcpFlagSyn|tcpFlagFin) != 0 {
				sequence += 1
			}
		}
		send(tcpFlagSyn, nil)
		send(tcpFlagAck, nil)
		if serverPort == smtpStartTlsPort {
			send(tcpFlagAck|tcpFlagPsh, []byte("EHLO device.example\r\n"))
			send(tcpFlagAck|tcpFlagPsh, []byte("STARTTLS\r\n"))
		}
		send(tcpFlagAck|tcpFlagPsh, smtpTestClientHello)
		send(tcpFlagFin|tcpFlagAck, nil)
		send(tcpFlagAck, nil)
		if dropCount := multi.sendSmtpDropCount.Load(); dropCount != 0 {
			t.Fatalf("connection %d of %d (%d negotiating at most): the smtp guard refused %d packets",
				index+1, limit+1, limit, dropCount)
		}
	}
	if flowCount, negotiatingFlowCount := smtpTestGuardFlowCounts(&multi.smtpEgressGuard); flowCount != 0 || negotiatingFlowCount != 0 {
		t.Fatalf("the smtp guard holds %d flows, %d negotiating, of closed connections", flowCount, negotiatingFlowCount)
	}
}

// The multi client's security policy (MultiClientSettings.SecurityPolicyGenerator,
// DefaultSecurityPolicyWithStats) keeps a dmca flow state for every TCP or UDP
// flow to a destination port of 1024 or more, decided or not, for FlowTtl
// (five minutes) after its last packet; only DmcaSecurityPolicySettings.MaxFlows
// evicts earlier, a low-tier count of the process memory budget, so under the
// packet tunnel's 32 MiB it is 4096. Rounds of 1024, 8192 and 65536 UDP flows
// from local apps, one packet each, through the policy as the multi client
// inspects its egress (inspectEgressDetailed, then RefreshEgress): the flows
// kept are exactly min(flows, MaxFlows), and their states with their map slots
// must fit memoryBoundIosUnledgeredByteCount, as must MaxFlows times one
// flow's. The destination is the public resolver the security tests use; the
// bytes here leave out the maps' own overhead (431 bytes a flow in all by heap).
func TestMemoryBoundIosDmcaClientFlowsFitTheUnledgeredAllowance(t *testing.T) {
	GetMessagePoolAggregateStats()
	payload := make([]byte, 64)
	for i := range payload {
		payload[i] = byte(7 * i)
	}
	rounds := []memoryBoundIosSecurityDnsRound{}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		for _, flowCount := range []int{1024, 8192, 65536} {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				policy := DefaultMultiClientSettings().SecurityPolicyGenerator(ctx, DefaultSecurityPolicyStatsCollector())
				detector := policy.(*securityPolicy).dmca
				relationship := egressRelationship(protocol.ProvideMode_Public, protocol.ProvideMode_Public)
				for flowIndex := range flowCount {
					ipPath := &IpPath{
						Version:         4,
						Protocol:        IpProtocolUdp,
						SourceIp:        net.ParseIP("192.0.2.7").To4(),
						SourcePort:      1024 + flowIndex%60000,
						DestinationIp:   net.ParseIP(testPublicResolver(4)).To4(),
						DestinationPort: 50000 + flowIndex/60000,
					}
					if _, _, err := inspectEgressDetailed(policy, relationship, ipPath, payload); err != nil {
						t.Fatalf("flow %d: %v", flowIndex, err)
					}
					policy.RefreshEgress(ipPath)
				}
				flowStateByteCount := int64(unsafe.Sizeof(dmcaFlowState{}) + unsafe.Sizeof(dmcaFlowKey{}) + unsafe.Sizeof(uintptr(0)))
				ownerCount := detector.flowCount()
				rounds = append(rounds, memoryBoundIosSecurityDnsRound{
					inputCount:        flowCount,
					limit:             detector.settings.MaxFlows,
					ownerCount:        ownerCount,
					retainedByteCount: int64(ownerCount) * flowStateByteCount,
				})
				cancel()
				synctest.Wait()
			})
		}
	})
	judgeMemoryBoundIosSecurityDnsRounds(t, "dmca flows", "DmcaSecurityPolicySettings.MaxFlows", rounds)
}
