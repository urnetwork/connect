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
// the address was last active; only ReverseMaxEntries (4096, which the iOS
// policy leaves) evicts earlier, at maxServerNamesPerIp names an address.
// Local apps choose the names, and a name that encodes an address resolves to
// one address each. Rounds of 256, 4096 and 4608 addresses, each the AAAA
// answer of four distinct 253-byte names, asked through the mux: the addresses
// kept are exactly min(addresses, ReverseMaxEntries), and their records (the
// address, the entry, the name slots and each name's bytes once) must fit
// memoryBoundIosUnledgeredByteCount, as must the cap times one address's.
func TestMemoryBoundIosDnsReverseIndexFitsTheUnledgeredAllowance(t *testing.T) {
	t.Skip("UNBOUNDED on main: the iOS policy leaves ReverseMaxEntries at 4096, " +
		"and an address keeps up to four 253-byte names that no ledger charges")
	rounds := []memoryBoundIosSecurityDnsRound{}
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
				if addressIndex%16 == 15 {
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
	judgeMemoryBoundIosSecurityDnsRounds(t, "reverse index addresses", "ReverseMaxEntries", rounds)
}

// The multi client's security statistics (DefaultSecurityPolicyStatsCollector,
// as NewRemoteUserNatMultiClient builds it) count every egress packet by
// destination port under its result and under its reason, at most
// securityPolicyStatsMaxDestinationsPerResult ports a result or reason, and the
// iOS app never reads or resets them, so they last the multi client's life. A
// port sweep from a local app fills the inspecting and allow maps, and private
// and privileged destinations their own; payloads shaped for each detector fill
// the rest. Rounds of 64, 1024 and 1280 ports under every result and reason,
// through addDestinationReason as the policy's egress inspection records them:
// the destinations kept are exactly min(ports, the cap) a map, and what the
// maps retain must fit memoryBoundIosUnledgeredByteCount, as must the cap
// times one destination's. A map's slots have no structural measure, so the
// bytes are the heap the collector keeps, about 4 MiB at the cap and far above
// this process's noise.
func TestMemoryBoundIosSecurityStatsFitTheUnledgeredAllowance(t *testing.T) {
	t.Skip("UNBOUNDED on main: the client's security statistics keep up to 1024 destination ports " +
		"under each of 36 results and reasons, never reset on iOS")
	results := []SecurityPolicyResult{
		SecurityPolicyResultAllow,
		SecurityPolicyResultDrop,
		SecurityPolicyResultIncident,
	}
	mapCount := len(results) + int(securityPolicyReasonEnd)
	rounds := []memoryBoundIosSecurityDnsRound{}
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
	judgeMemoryBoundIosSecurityDnsRounds(t, "security statistics destinations", "securityPolicyStatsMaxDestinationsPerResult", rounds)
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
