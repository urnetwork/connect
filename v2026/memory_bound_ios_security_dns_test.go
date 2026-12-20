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
	"time"
	"unsafe"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/v2026/protocol"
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

// The upgrade mux keeps the names it answered for each address in its reverse
// index (UpgradeMux.reverse) for DnsUpgradeSettings.ReverseTtl (an hour) after
// the address was last active; only ReverseMaxEntries evicts earlier, at
// maxServerNamesPerIp names an address. The mux takes its defaults under the
// packet tunnel's process memory budget, as the iOS device's mux does
// (DefaultUpgradeMuxSettings, the low-memory tier's 1024 where connect's
// default is 4096). Local apps choose the names, and a name that encodes an
// address resolves to one address each. Rounds of 256, 4096 and 4608
// addresses, each the AAAA answer of four distinct 253-byte names, asked
// through the mux: the addresses kept are exactly min(addresses,
// ReverseMaxEntries), and their records (the address, the entry, the name
// slots and each name's bytes once) must fit memoryBoundIosUnledgeredByteCount,
// as must the cap times one address's.
// This mux has no memory target, so the count alone bounds it; the device's dns
// target also charges each record
// (TestMemoryBoundIosDnsReverseIndexFitsTheDnsLedger).
func TestMemoryBoundIosDnsReverseIndexFitsTheUnledgeredAllowance(t *testing.T) {
	rounds := []memoryBoundIosSecurityDnsRound{}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		for _, addressCount := range []int{256, defaultReverseMaxEntries, defaultReverseMaxEntries + 512} {
			dnsFailoverSynctest(t, func(t *testing.T) {
				servers := newDnsFailoverServers(t)
				servers.ride(dnsFailoverServerA, dnsFailoverHealthyExit)
				servers.ride(dnsFailoverServerB, dnsFailoverHealthyExit)
				harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, nil)
				defer harness.close()
				mux := harness.mux
				id := uint16(0)
				for addressIndex := range addressCount {
					address := netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 14: byte(addressIndex >> 8), 15: byte(addressIndex)})
					for nameIndex := range maxServerNamesPerIp {
						name := memoryBoundIosSecurityDnsLongName(addressIndex, nameIndex)
						servers.answer(name, dnsFailoverAnswer{
							addrs: []netip.Addr{address},
							ttl:   300,
						})
						id += 1
						harness.send(name, dnsmessage.TypeAAAA, id)
					}
					// answer every 4 addresses, 16 questions, inside the
					// low-memory tier's 32 flights (MaxInflightQueries), which
					// drops the questions past them
					if addressIndex%4 == 3 {
						synctest.Wait()
					}
				}
				synctest.Wait()
				round := memoryBoundIosSecurityDnsRound{
					inputCount: addressCount,
					limit:      mux.reverseMaxEntries(),
				}
				func() {
					mux.reverse.lock.Lock()
					defer mux.reverse.lock.Unlock()
					names := map[*byte]bool{}
					round.ownerCount = len(mux.reverse.entries)
					for _, entry := range mux.reverse.entries {
						round.retainedByteCount += int64(unsafe.Sizeof(netip.Addr{})+unsafe.Sizeof(reverseEntry{})) +
							int64(cap(entry.serverNames))*int64(unsafe.Sizeof(""))
						for _, name := range entry.serverNames {
							if data := unsafe.StringData(name); !names[data] {
								names[data] = true
								round.retainedByteCount += int64(len(name))
							}
						}
					}
				}()
				rounds = append(rounds, round)
			})
		}
	})
	judgeMemoryBoundIosSecurityDnsRounds(t, "reverse index addresses", "ReverseMaxEntries", rounds)
}

// The multi client's security statistics (DefaultSecurityPolicyStatsCollector,
// with the settings DefaultMultiClientSettings gives NewRemoteUserNatMultiClient)
// count every egress packet by destination port under its result and under its
// reason, at most SecurityPolicyStatsSettings.MaxDestinationsPerResult ports a
// result or reason, and the iOS app never reads or resets them, so they last
// the multi client's life. The collector takes its defaults under the packet
// tunnel's process memory budget, as the iOS device's does (the low-memory
// tier's 128 where connect's default is 1024). A port sweep from a local app
// fills the inspecting and allow maps, and private and privileged destinations
// their own; payloads shaped for each detector fill the rest. Rounds of 64,
// 1024 and 1280 ports under every result and reason, through
// addDestinationReason as the policy's egress inspection records them: the
// destinations kept are exactly min(ports, the cap) a map, and what the maps
// retain must fit memoryBoundIosUnledgeredByteCount, as must the cap times one
// destination's. A map's slots have no structural measure, so the bytes are the
// heap the collector keeps, about 0.5 MiB at the low-memory cap (4 MiB at
// connect's default) and far above this process's noise.
func TestMemoryBoundIosSecurityStatsFitTheUnledgeredAllowance(t *testing.T) {
	results := []SecurityPolicyResult{
		SecurityPolicyResultAllow,
		SecurityPolicyResultDrop,
		SecurityPolicyResultIncident,
	}
	mapCount := len(results) + int(securityPolicyReasonEnd)
	rounds := []memoryBoundIosSecurityDnsRound{}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		for _, portCount := range []int{64, securityPolicyStatsMaxDestinationsPerResult, securityPolicyStatsMaxDestinationsPerResult + 256} {
			before := readMemoryBoundIosRetained()
			collector := DefaultSecurityPolicyStatsCollector()
			for reason := SecurityPolicyReasonUnknown; reason < securityPolicyReasonEnd; reason += 1 {
				for _, result := range results {
					for portIndex := range portCount {
						ipPath := &IpPath{
							Version:         4,
							Protocol:        IpProtocolUdp,
							SourceIp:        net.ParseIP("192.0.2.7").To4(),
							SourcePort:      40000,
							DestinationIp:   net.ParseIP("203.0.113.9").To4(),
							DestinationPort: 1024 + portIndex,
						}
						collector.addDestinationReason(ipPath, result, reason, 1)
					}
				}
			}
			retained := readMemoryBoundIosRetained().since(before)
			maxDestinationCount := func() int {
				collector.stateLock.Lock()
				defer collector.stateLock.Unlock()
				return collector.maxDestinationsWithLock()
			}()
			round := memoryBoundIosSecurityDnsRound{
				inputCount:        mapCount * portCount,
				limit:             mapCount * maxDestinationCount,
				retainedByteCount: retained.heapByteCount,
			}
			for _, destinationCounts := range collector.Stats(false) {
				round.ownerCount += len(destinationCounts)
			}
			for _, destinationCounts := range collector.Reasons(false) {
				round.ownerCount += len(destinationCounts)
			}
			runtime.KeepAlive(collector)
			rounds = append(rounds, round)
		}
	})
	judgeMemoryBoundIosSecurityDnsRounds(t, "security statistics destinations", "SecurityPolicyStatsSettings.MaxDestinationsPerResult", rounds)
}

// While the tunnel's DoH stalls, the upgrade mux holds every question it
// claimed as a flight (UpgradeMux.inflight) for up to ResolveTimeout (60 s):
// at most DnsUpgradeSettings.MaxInflightQueries flights, each with up to
// MaxRespondersPerQuestion client queries waiting on it and its pipeline
// goroutines. Only the DoH requests under them reserve from the dns memory
// target. The mux takes its defaults under the packet tunnel's process memory
// budget, as the iOS device's mux does (DefaultUpgradeMuxSettings, the
// low-memory tier's 32 flights and 8 responders where connect's defaults are
// 96 and 32). Rounds of 12 questions with 4 queries each, 96 with 32 and 128
// with 40, A, AAAA and HTTPS in turn, from local apps through the mux against
// servers on a stalled exit: the flights are exactly min(questions,
// MaxInflightQueries), each with min(queries, MaxRespondersPerQuestion)
// responders, and the flights, their responders (each with its reversed path)
// and the goroutines the bubble gained
// (memoryBoundIosSecurityDnsGoroutineStackByteCount each) must fit
// memoryBoundIosUnledgeredByteCount, as must the cap times one flight's.
func TestMemoryBoundIosDnsFlightsFitTheUnledgeredAllowance(t *testing.T) {
	cases := []struct {
		questionCount  int
		responderCount int
	}{
		{questionCount: 12, responderCount: 4},
		{questionCount: defaultMaxInflightDnsQueries, responderCount: defaultMaxDnsRespondersPerQuestion},
		{questionCount: defaultMaxInflightDnsQueries + 32, responderCount: defaultMaxDnsRespondersPerQuestion + 8},
	}
	rounds := []memoryBoundIosSecurityDnsRound{}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		for _, c := range cases {
			maxResponderCount := 0
			responderLimit := 0
			dnsFailoverSynctest(t, func(t *testing.T) {
				servers := newDnsFailoverServers(t)
				servers.ride(dnsFailoverServerA, dnsFailoverStalledExit)
				servers.ride(dnsFailoverServerB, dnsFailoverStalledExit)
				servers.stall(dnsFailoverStalledExit)
				harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, nil)
				defer func() {
					servers.restore(dnsFailoverStalledExit)
					harness.close()
				}()
				mux := harness.mux
				synctest.Wait()
				goroutineCount := memoryBoundIosSecurityDnsBubbleGoroutineCount(t)
				id := uint16(0)
				for questionIndex := range c.questionCount {
					name := fmt.Sprintf("flight-%03d.example", questionIndex)
					qType := []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA, dnsTypeHttps}[questionIndex%3]
					for range c.responderCount {
						id += 1
						harness.send(name, qType, id)
					}
				}
				synctest.Wait()
				goroutineGain := memoryBoundIosSecurityDnsBubbleGoroutineCount(t) - goroutineCount
				round := memoryBoundIosSecurityDnsRound{
					inputCount: c.questionCount,
					limit:      mux.settings.Load().Dns.MaxInflightQueries,
				}
				responderLimit = mux.settings.Load().Dns.MaxRespondersPerQuestion
				func() {
					mux.inflightLock.Lock()
					defer mux.inflightLock.Unlock()
					round.ownerCount = len(mux.inflight)
					for _, flight := range mux.inflight {
						maxResponderCount = max(maxResponderCount, len(flight.responders))
						round.retainedByteCount += int64(unsafe.Sizeof(dnsFlight{})) +
							int64(cap(flight.responders))*int64(unsafe.Sizeof(dnsResponder{}))
						for _, responder := range flight.responders {
							round.retainedByteCount += int64(unsafe.Sizeof(IpPath{})) +
								int64(cap(responder.reverse.SourceIp)+cap(responder.reverse.DestinationIp))
						}
					}
				}()
				round.retainedByteCount += int64(goroutineGain) * memoryBoundIosSecurityDnsGoroutineStackByteCount
				t.Logf("[memory-bound-ios] dns flights questions=%d queries=%d goroutines=%d max_responders=%d",
					c.questionCount, c.responderCount, goroutineGain, maxResponderCount)
				rounds = append(rounds, round)
			})
			if maxResponderCount != min(c.responderCount, responderLimit) {
				t.Errorf("%d responders on one flight for %d queries a question under a cap of %d",
					maxResponderCount, c.responderCount, responderLimit)
			}
		}
	})
	judgeMemoryBoundIosSecurityDnsRounds(t, "dns flights", "MaxInflightQueries", rounds)
}

// The low-memory tier's flight cap delays a burst's tail and loses nothing: a
// question past MaxInflightQueries is dropped unanswered, as a lost UDP query,
// and its client's retransmit lands in a freed slot. A page's burst of 96
// questions, A, AAAA and HTTPS for 32 names, all asked at once through the mux
// of the iOS packet tunnel's defaults, and each asked again a second later
// while unanswered, as a stub resolver retransmits. Each round holds the
// servers' exit until every question has reached the mux, so the cap alone
// decides which are admitted: each round admits exactly min(unanswered,
// MaxInflightQueries) flights, answers every one of them, and three rounds
// answer the whole burst.
func TestMemoryBoundIosDnsFlightsAnswerEveryQuestionOnRetry(t *testing.T) {
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		dnsFailoverSynctest(t, func(t *testing.T) {
			servers := newDnsFailoverServers(t)
			servers.ride(dnsFailoverServerA, dnsFailoverHealthyExit)
			servers.ride(dnsFailoverServerB, dnsFailoverHealthyExit)
			harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, nil)
			defer harness.close()
			mux := harness.mux
			maxInflight := mux.settings.Load().Dns.MaxInflightQueries
			if maxInflight != 32 {
				t.Fatalf("MaxInflightQueries %d under the packet tunnel's budget, want 32", maxInflight)
			}
			type question struct {
				name  string
				qType dnsmessage.Type
				id    uint16
			}
			questions := []question{}
			for nameIndex := range 32 {
				name := fmt.Sprintf("burst-%02d.example", nameIndex)
				servers.answer(name, dnsFailoverAnswer{
					addrs: []netip.Addr{
						netip.AddrFrom4([4]byte{203, 0, 113, byte(nameIndex)}),
						netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 15: byte(nameIndex)}),
					},
					httpsHint: netip.AddrFrom4([4]byte{203, 0, 113, byte(nameIndex)}),
					ttl:       300,
				})
				for _, qType := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA, dnsTypeHttps} {
					questions = append(questions, question{name: name, qType: qType, id: uint16(1 + len(questions))})
				}
			}
			unanswered := questions
			for round := 0; 0 < len(unanswered); round += 1 {
				if 3 <= round {
					t.Fatalf("%d of %d questions unanswered after %d rounds", len(unanswered), len(questions), round)
				}
				servers.stall(dnsFailoverHealthyExit)
				for _, q := range unanswered {
					harness.send(q.name, q.qType, q.id)
				}
				synctest.Wait()
				inflightCount := func() int {
					mux.inflightLock.Lock()
					defer mux.inflightLock.Unlock()
					return len(mux.inflight)
				}()
				if inflightCount != min(len(unanswered), maxInflight) {
					t.Fatalf("round %d: %d flights for %d unanswered questions under a cap of %d",
						round, inflightCount, len(unanswered), maxInflight)
				}
				servers.restore(dnsFailoverHealthyExit)
				synctest.Wait()
				next := []question{}
				for _, q := range unanswered {
					reply, ok := harness.reply(q.id)
					if !ok {
						next = append(next, q)
						continue
					}
					if parsed := dnsFailoverParse(t, reply.payload); parsed.rcode != dnsmessage.RCodeSuccess || parsed.count != 1 {
						t.Fatalf("round %d: %s %v answered %v with %d records", round, q.name, q.qType, parsed.rcode, parsed.count)
					}
				}
				if answeredCount := len(unanswered) - len(next); answeredCount != inflightCount {
					t.Fatalf("round %d: %d answered of %d admitted", round, answeredCount, inflightCount)
				}
				unanswered = next
				// the stub resolvers' retransmit
				time.Sleep(1 * time.Second)
			}
		})
	})
}

// The upgrade mux reassembles each TCP/443 ClientHello split across segments
// to read its sni (UpgradeMux.sni), up to sniMaxClientHelloBytes a flow, for at
// most SniSettings.MaxFlows flows, and what the partials hold together is
// bounded by SniSettings.MaxBufferedByteCount, oldest dropped first; a partial
// past SniSettings.FlowTimeout goes at the next segment the sniffer locks for.
// Rounds of 16, MaxFlows and MaxFlows+32 flows from local apps through the
// mux, each a ClientHello record that declares 65535 bytes, sent in 1448-byte
// segments to one byte short of the cap: the partials kept are exactly as
// many as MaxFlows and the byte budget admit at one partial's capacity, and
// their buffers (cap of each, with its state and map slot) must fit
// memoryBoundIosUnledgeredByteCount, as must that count times one partial's.
// Past FlowTimeout, a new flow's first segment must leave none of them held.
// This mux has no memory target, so its settings alone bound the partials; the
// device's dns target also charges each
// (TestMemoryBoundIosSniPartialsFitTheDnsLedger).
func TestMemoryBoundIosSniPartialsFitTheUnledgeredAllowance(t *testing.T) {
	const segmentByteCount = 1448
	first := make([]byte, segmentByteCount)
	first[0] = tlsRecordTypeHandshake
	first[1] = tlsVersionMajor
	first[2] = 0x01
	first[3] = 0xff
	first[4] = 0xff
	first[5] = tlsHandshakeClientHello
	continuation := make([]byte, segmentByteCount)
	destination := netip.AddrPortFrom(netip.MustParseAddr("203.0.113.43"), 443)
	// the iOS device's mux starts from connect's defaults (sdk
	// DeviceLocal.upgradeMuxSettings)
	settings := DefaultUpgradeMuxSettings().Sni

	rounds := []memoryBoundIosSecurityDnsRound{}
	expiredHeldCounts := []int{}
	for _, flowCount := range []int{16, settings.MaxFlows, settings.MaxFlows + 32} {
		dnsFailoverSynctest(t, func(t *testing.T) {
			servers := newDnsFailoverServers(t)
			harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA}, nil, nil)
			defer harness.close()
			mux := harness.mux
			send := func(app netip.AddrPort, sequenceNumber uint32, payload []byte) {
				// tls is observed and passed through, never claimed: the
				// caller keeps the packet
				mux.SendPacket(TransferPath{}, protocol.ProvideMode_Public, memoryBoundIosSecurityDnsTcpPacket(app, destination, tcpFlagAck|tcpFlagPsh, sequenceNumber, payload), 0)
			}
			for flowIndex := range flowCount {
				app := netip.AddrPortFrom(netip.MustParseAddr(dnsFailoverClientIp), uint16(40000+flowIndex))
				sent := 0
				send(app, uint32(sent), first)
				sent += len(first)
				for sent < sniMaxClientHelloBytes-1 {
					payload := continuation[:min(segmentByteCount, sniMaxClientHelloBytes-1-sent)]
					send(app, uint32(sent), payload)
					sent += len(payload)
				}
			}
			synctest.Wait()
			round := memoryBoundIosSecurityDnsRound{
				inputCount: flowCount,
			}
			func() {
				mux.sni.lock.Lock()
				defer mux.sni.lock.Unlock()
				muxSettings := mux.sni.currentSettings()
				partialCapacity := 0
				round.ownerCount = len(mux.sni.partials)
				for _, partial := range mux.sni.partials {
					partialCapacity = max(partialCapacity, cap(partial.buf))
					round.retainedByteCount += int64(cap(partial.buf)) +
						int64(unsafe.Sizeof(sniPartial{})+unsafe.Sizeof(sniFlowKey{})+unsafe.Sizeof(uintptr(0)))
				}
				// the partials MaxFlows and the byte budget admit, each holding
				// what one of these holds
				round.limit = muxSettings.MaxFlows
				if 0 < muxSettings.MaxBufferedByteCount && 0 < partialCapacity {
					round.limit = min(round.limit, int(muxSettings.MaxBufferedByteCount)/partialCapacity)
				}
			}()
			// past the flow timeout, one new flow's first segment
			time.Sleep(settings.FlowTimeout + time.Second)
			newApp := netip.AddrPortFrom(netip.MustParseAddr(dnsFailoverClientIp), uint16(40000+flowCount))
			send(newApp, 0, first)
			synctest.Wait()
			expiredHeldCount := func() int {
				mux.sni.lock.Lock()
				defer mux.sni.lock.Unlock()
				count := 0
				for key := range mux.sni.partials {
					if key.srcPort != newApp.Port() {
						count += 1
					}
				}
				return count
			}()
			rounds = append(rounds, round)
			expiredHeldCounts = append(expiredHeldCounts, expiredHeldCount)
		})
	}
	judgeMemoryBoundIosSecurityDnsRounds(t, "sni partials", "SniSettings.MaxFlows and MaxBufferedByteCount", rounds)
	for roundIndex, expiredHeldCount := range expiredHeldCounts {
		t.Logf("[memory-bound-ios] sni partials input=%d past_timeout_held=%d", rounds[roundIndex].inputCount, expiredHeldCount)
		if expiredHeldCount != 0 {
			t.Errorf("%d abandoned sni partials of %d flows are still held past SniSettings.FlowTimeout",
				expiredHeldCount, rounds[roundIndex].inputCount)
		}
	}
}
