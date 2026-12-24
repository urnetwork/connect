package connect

// What the upgrade mux holds for the names it learns, measured against the
// device's dns ledger at the iOS packet tunnel's 32/32 settings (owner: "the
// budget can't work if it doesn't count the real memory usage"): its reverse
// index (UpgradeMux.reverse), and the partial ClientHellos and QUIC flows its
// sni capture reassembles (UpgradeMux.sni). The device stamps its dns share on
// the mux (sdk DeviceLocal, DnsUpgradeSettings.MemoryTarget); what the mux
// holds must be charged to it while it is held, never into the quarter the
// target keeps for the requests in flight (dohCacheTargetRequestByteCount), and
// the charge must come back when it is let go and when the mux closes.
//
// The rounds build the mux as NewUpgradeMux builds its state (dnsFailoverMux,
// without the network stack) in a synctest bubble, with connect's defaults
// under the packet tunnel's process memory budget and the device's dns share
// as its MemoryTarget, and read the live heap the round retains
// (readMemoryBoundIosDnsPathSample) beside the structure of what is kept.
// Close and the adopt across a rebuild go through NewUpgradeMux itself, with
// no upstream, so nothing leaves the process.

import (
	"context"
	"fmt"
	"net/netip"
	"testing"
	"time"
	"unsafe"

	"github.com/urnetwork/connect/v2026/protocol"
)

// One round's measures, taken in its bubble and judged outside it, so a
// round past the bound does not hide the rounds after it.
type memoryBoundIosDnsMuxLedgerRound struct {
	name       string
	inputCount int
	keptCount  int
	// what the kept entries hold by their structure
	structureByteCount int64
	// the live heap the round retained
	heapByteCount int64
	// what the ledger charges for them (MemoryTarget.Used)
	chargeByteCount int64
	// after the entries were let go: what the ledger still charges, and the
	// live heap still retained since before the round
	releasedChargeByteCount int64
	releasedHeapByteCount   int64
}

// Judges the rounds: the ledger charges at least what the kept entries hold
// by their structure and at least the live heap they retain (less the
// reading's noise, memoryBoundIosDnsPathAllowanceByteCount), never past what
// it leaves to retained state, and once they are let go it charges nothing
// and they retain no more than the noise.
func judgeMemoryBoundIosDnsMuxLedgerRounds(t *testing.T, owner string, rounds []memoryBoundIosDnsMuxLedgerRound) {
	t.Helper()
	ledgerByteCount := memoryBoundIosDnsPathShareByteCount
	retainedLimitByteCount := int64(ledgerByteCount - dohCacheTargetRequestByteCount(ledgerByteCount))
	for _, round := range rounds {
		t.Logf("[memory-bound-ios] %s %s input=%d kept=%d structure=%d heap=%d charged=%d released_charge=%d released_heap=%d ledger=%d retained_limit=%d",
			owner, round.name, round.inputCount, round.keptCount, round.structureByteCount, round.heapByteCount,
			round.chargeByteCount, round.releasedChargeByteCount, round.releasedHeapByteCount, ledgerByteCount, retainedLimitByteCount)
	}
	for _, round := range rounds {
		if round.keptCount == 0 {
			t.Errorf("%s %s: nothing kept of %d", owner, round.name, round.inputCount)
		}
		if round.chargeByteCount < round.structureByteCount {
			t.Errorf("%s %s: %d kept hold %d bytes by their structure, the dns ledger charges %d",
				owner, round.name, round.keptCount, round.structureByteCount, round.chargeByteCount)
		}
		if round.chargeByteCount+memoryBoundIosDnsPathAllowanceByteCount < round.heapByteCount {
			t.Errorf("%s %s: %d kept retain %d bytes of live heap, the dns ledger charges %d (noise allowance %d)",
				owner, round.name, round.keptCount, round.heapByteCount, round.chargeByteCount, memoryBoundIosDnsPathAllowanceByteCount)
		}
		if retainedLimitByteCount < round.chargeByteCount || retainedLimitByteCount+memoryBoundIosDnsPathAllowanceByteCount < round.heapByteCount {
			t.Errorf("%s %s: charged %d and retained %d, past the %d the dns ledger leaves beside its requests",
				owner, round.name, round.chargeByteCount, round.heapByteCount, retainedLimitByteCount)
		}
		if round.releasedChargeByteCount != 0 {
			t.Errorf("%s %s: the dns ledger still charges %d once they are let go", owner, round.name, round.releasedChargeByteCount)
		}
		if memoryBoundIosDnsPathAllowanceByteCount < round.releasedHeapByteCount {
			t.Errorf("%s %s: %d bytes of live heap still retained once they are let go (noise allowance %d)",
				owner, round.name, round.releasedHeapByteCount, memoryBoundIosDnsPathAllowanceByteCount)
		}
	}
}

// A mux with the device's dns share as its target, built by NewUpgradeMux
// with its network stack, no upstream and a documentation DoH server: nothing
// it does leaves the process.
func newMemoryBoundIosDnsMuxLedgerMux(t *testing.T, ctx context.Context, target *MemoryTarget) *UpgradeMux {
	t.Helper()
	settings := DefaultUpgradeMuxSettings()
	settings.Dns.Resolver = &DnsResolverSettings{
		EnableRemoteDoh:       true,
		DnsUpgradeMaskAddress: DefaultDnsUpgradeMaskAddress,
		RemoteDohUrlsIpv4:     []string{dnsFailoverServerA},
	}
	settings.Dns.Fallback = nil
	settings.Dns.MemoryTarget = target
	mux, err := NewUpgradeMux(ctx, TransferPath{}, protocol.ProvideMode_Network, 0, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {}, settings, NewNoopLogger())
	if err != nil {
		t.Fatal(err)
	}
	return mux
}

// A documentation address, unique to index.
func memoryBoundIosDnsMuxLedgerAddr(index int) netip.Addr {
	return netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 12: byte(index >> 24), 13: byte(index >> 16), 14: byte(index >> 8), 15: byte(index)})
}

// The reverse index keeps up to ReverseMaxEntries addresses (the low-memory
// tier's 1024 on iOS) of up to maxServerNamesPerIp names of up to 253 bytes,
// and local apps choose the names. Rounds, each recording names as the dns
// and sni paths do (reverseIndex.record):
//   - common: 1024 addresses with one 29-byte name each.
//   - long: 4608 addresses with four distinct 253-byte names each, more
//     than the ledger leaves to retained state: what the index keeps stays
//     inside it, the least recently active giving way, and the address
//     recorded last is kept with its four names.
//
// After each, an idle sweep past ReverseTtl (reverseIndex.evictIdle, as the
// mux's maintenance loop runs it) lets every record go. Then through
// NewUpgradeMux: the records of a mux are charged while it runs, Close gives
// the charge back and a closed mux charges nothing more, and the mux built
// after it adopts its names (AdoptServerNames, as the sdk rebuilds a mux after
// closing the prior one) and charges them, until it closes too. Runs in a
// process of its own (allocationsInFreshProcess), so the live heap a round
// reads is its own.
func TestMemoryBoundIosDnsReverseIndexFitsTheDnsLedger(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	type roundInput struct {
		name         string
		addressCount int
		nameCount    int
		longNames    bool
	}
	rounds := []memoryBoundIosDnsMuxLedgerRound{}
	lastKept := map[string]bool{}
	// the readings' own lazy state, and the threads the rounds wake
	readMemoryBoundIosDnsPathSample()
	startMemoryBoundIosDnsPathThreads()
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		for _, input := range []roundInput{
			{name: "common", addressCount: 1024, nameCount: 1},
			{name: "long", addressCount: defaultReverseMaxEntries + 512, nameCount: maxServerNamesPerIp, longNames: true},
		} {
			dnsFailoverSynctest(t, func(t *testing.T) {
				target := NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
				servers := newDnsFailoverServers(t)
				harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA}, nil, func(settings *UpgradeMuxSettings) {
					settings.Dns.MemoryTarget = target
				})
				defer harness.close()
				mux := harness.mux
				AssertEqual(t, ByteCount(0), target.Used())

				round := memoryBoundIosDnsMuxLedgerRound{
					name:       input.name,
					inputCount: input.addressCount,
				}
				before := readMemoryBoundIosDnsPathSample()
				for addressIndex := range input.addressCount {
					address := memoryBoundIosDnsMuxLedgerAddr(addressIndex)
					for nameIndex := range input.nameCount {
						var name string
						if input.longNames {
							name = memoryBoundIosSecurityDnsLongName(addressIndex, nameIndex)
						} else {
							name = fmt.Sprintf("a%05d.reverse-ledger.example", addressIndex)
						}
						mux.reverse.record([]netip.Addr{address}, name)
					}
				}
				round.heapByteCount = readMemoryBoundIosDnsPathSample().since(before).heapLiveByteCount
				round.chargeByteCount = int64(target.Used())
				func() {
					mux.reverse.lock.Lock()
					defer mux.reverse.lock.Unlock()
					round.keptCount = len(mux.reverse.entries)
					names := map[*byte]bool{}
					for _, entry := range mux.reverse.entries {
						round.structureByteCount += int64(unsafe.Sizeof(netip.Addr{})+unsafe.Sizeof(reverseEntry{})) +
							int64(cap(entry.serverNames))*int64(unsafe.Sizeof(""))
						for _, name := range entry.serverNames {
							if data := unsafe.StringData(name); !names[data] {
								names[data] = true
								round.structureByteCount += int64(len(name))
							}
						}
					}
					entry := mux.reverse.entries[memoryBoundIosDnsMuxLedgerAddr(input.addressCount-1)]
					lastKept[input.name] = len(entry.serverNames) == input.nameCount
				}()

				// past the idle ttl, as the maintenance loop sweeps
				time.Sleep(mux.reverseTtl() + time.Second)
				mux.reverse.evictIdle(mux.reverseTtl())
				AssertEqual(t, 0, mux.reverse.count())
				round.releasedChargeByteCount = int64(target.Used())
				round.releasedHeapByteCount = readMemoryBoundIosDnsPathSample().since(before).heapLiveByteCount
				rounds = append(rounds, round)
			})
		}
	})
	judgeMemoryBoundIosDnsMuxLedgerRounds(t, "reverse index addresses", rounds)
	for _, round := range rounds {
		if !lastKept[round.name] {
			t.Errorf("reverse index addresses %s: the address recorded last is not kept with its names", round.name)
		}
	}

	// through NewUpgradeMux: close and the adopt across a rebuild
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target := NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
	prior := newMemoryBoundIosDnsMuxLedgerMux(t, ctx, target)
	AssertEqual(t, ByteCount(0), target.Used())
	const addressCount = 64
	for addressIndex := range addressCount {
		prior.reverse.record([]netip.Addr{memoryBoundIosDnsMuxLedgerAddr(addressIndex)}, fmt.Sprintf("a%05d.reverse-ledger.example", addressIndex))
	}
	priorChargeByteCount := target.Used()
	prior.Close()
	closedChargeByteCount := target.Used()
	// a flight that answers after Close: the closed mux records nothing
	prior.reverse.record([]netip.Addr{memoryBoundIosDnsMuxLedgerAddr(addressCount)}, "late.reverse-ledger.example")
	lateChargeByteCount := target.Used()
	lateNames := prior.ServerNames(memoryBoundIosDnsMuxLedgerAddr(addressCount).String())

	next := newMemoryBoundIosDnsMuxLedgerMux(t, ctx, target)
	next.AdoptServerNames(prior)
	adoptedChargeByteCount := target.Used()
	adoptedNames := next.ServerNames(memoryBoundIosDnsMuxLedgerAddr(0).String())
	adoptedCount := next.reverse.count()
	next.Close()
	nextClosedChargeByteCount := target.Used()

	t.Logf("[memory-bound-ios] reverse index addresses through the mux: records=%d charged=%d after_close=%d after_late_record=%d adopted=%d adopted_charge=%d after_next_close=%d",
		addressCount, priorChargeByteCount, closedChargeByteCount, lateChargeByteCount, adoptedCount, adoptedChargeByteCount, nextClosedChargeByteCount)
	// each record holds at least its address, entry, name slot and name
	minRecordByteCount := ByteCount(unsafe.Sizeof(netip.Addr{}) + unsafe.Sizeof(reverseEntry{}) + unsafe.Sizeof("") + uintptr(len("a00000.reverse-ledger.example")))
	if priorChargeByteCount < addressCount*minRecordByteCount {
		t.Errorf("%d records through the mux charge %d to the dns ledger, they hold at least %d", addressCount, priorChargeByteCount, addressCount*minRecordByteCount)
	}
	if closedChargeByteCount != 0 {
		t.Errorf("the dns ledger still charges %d after the mux closed", closedChargeByteCount)
	}
	if lateChargeByteCount != 0 || 0 < len(lateNames) {
		t.Errorf("a closed mux recorded %v, the dns ledger charges %d", lateNames, lateChargeByteCount)
	}
	if adoptedCount != addressCount || len(adoptedNames) != 1 || adoptedNames[0] != "a00000.reverse-ledger.example" {
		t.Errorf("the rebuilt mux adopted %d records, %v for the first, of %d", adoptedCount, adoptedNames, addressCount)
	}
	if adoptedChargeByteCount < addressCount*minRecordByteCount {
		t.Errorf("%d adopted records charge %d to the dns ledger, they hold at least %d", adoptedCount, adoptedChargeByteCount, addressCount*minRecordByteCount)
	}
	if nextClosedChargeByteCount != 0 {
		t.Errorf("the dns ledger still charges %d after the rebuilt mux closed", nextClosedChargeByteCount)
	}
}

// The sni capture reassembles each TCP/443 ClientHello split across segments,
// up to sniMaxClientHelloBytes a flow, and each QUIC flow's ClientHello from
// its first Initials, at most SniSettings.MaxFlows of each, what they hold
// bounded by MaxBufferedByteCount, a fixed default. Local apps choose how much
// of a hello they send and whether they finish it. Rounds through the mux's
// send path (UpgradeMux.SendPacket, the packets observed and passed through):
//   - tcp: MaxFlows+32 flows, each a ClientHello record that declares 65535
//     bytes, sent in 1448-byte segments to one byte short of the cap.
//   - quic: MaxFlows+32 flows, each QuicMaxPackets-1 Initials of a hello that
//     declares the most a flow reads and never completes.
//
// After each, one new flow past FlowTimeout sweeps the abandoned ones, and a
// memory shed (UpgradeMux.ShedMemory) lets the rest go. Then through
// NewUpgradeMux: a split hello is charged while the mux runs, Close gives the
// charge back, and a closed mux holds no partial. Runs in a process of its own
// (allocationsInFreshProcess), so the live heap a round reads is its own.
func TestMemoryBoundIosSniPartialsFitTheDnsLedger(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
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
	sniSettings := DefaultUpgradeMuxSettings().Sni
	quicHello := make([]byte, sniSettings.QuicMaxClientHelloByteCount)
	quicHelloBodyLength := len(quicHello) - 4
	quicHello[0] = tlsHandshakeClientHello
	quicHello[1] = byte(quicHelloBodyLength >> 16)
	quicHello[2] = byte(quicHelloBodyLength >> 8)
	quicHello[3] = byte(quicHelloBodyLength)
	const quicChunkByteCount = 1100

	sendTcp := func(mux *UpgradeMux, port uint16, sequenceNumber uint32, payload []byte) {
		app := netip.AddrPortFrom(netip.MustParseAddr(dnsFailoverClientIp), port)
		// tls is observed and passed through, never claimed: the caller keeps
		// the packet
		mux.SendPacket(TransferPath{}, protocol.ProvideMode_Public, memoryBoundIosSecurityDnsTcpPacket(app, destination, tcpFlagAck|tcpFlagPsh, sequenceNumber, payload), 0)
	}
	sendTcpHello := func(mux *UpgradeMux, port uint16) {
		sent := 0
		sendTcp(mux, port, uint32(sent), first)
		sent += len(first)
		for sent < sniMaxClientHelloBytes-1 {
			payload := continuation[:min(segmentByteCount, sniMaxClientHelloBytes-1-sent)]
			sendTcp(mux, port, uint32(sent), payload)
			sent += len(payload)
		}
	}
	sendQuic := func(t *testing.T, mux *UpgradeMux, port int, packetNumber int) {
		offset := packetNumber * quicChunkByteCount
		frames := quicTestCryptoFrame(offset, quicHello[offset:offset+quicChunkByteCount])
		datagram := quicTestInitial(t, quicVersion1, quicTestDcid, uint32(packetNumber), frames)
		mux.SendPacket(TransferPath{}, protocol.ProvideMode_Public, quicTestUdpPacket(t, dnsFailoverClientIp, destination.Addr().String(), port, datagram), 0)
	}

	rounds := []memoryBoundIosDnsMuxLedgerRound{}
	sweptHeldCounts := []int{}
	// the readings' own lazy state, and the threads the rounds wake
	readMemoryBoundIosDnsPathSample()
	startMemoryBoundIosDnsPathThreads()
	for _, protocolName := range []string{"tcp", "quic"} {
		dnsFailoverSynctest(t, func(t *testing.T) {
			target := NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
			servers := newDnsFailoverServers(t)
			harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA}, nil, func(settings *UpgradeMuxSettings) {
				settings.Dns.MemoryTarget = target
			})
			defer harness.close()
			mux := harness.mux
			AssertEqual(t, ByteCount(0), target.Used())

			flowCount := sniSettings.MaxFlows + 32
			round := memoryBoundIosDnsMuxLedgerRound{
				name:       protocolName,
				inputCount: flowCount,
			}
			before := readMemoryBoundIosDnsPathSample()
			for flowIndex := range flowCount {
				switch protocolName {
				case "tcp":
					sendTcpHello(mux, uint16(40000+flowIndex))
				case "quic":
					for packetNumber := range sniSettings.QuicMaxPackets - 1 {
						sendQuic(t, mux, 40000+flowIndex, packetNumber)
					}
				}
			}
			round.heapByteCount = readMemoryBoundIosDnsPathSample().since(before).heapLiveByteCount
			round.chargeByteCount = int64(target.Used())
			func() {
				mux.sni.lock.Lock()
				defer mux.sni.lock.Unlock()
				switch protocolName {
				case "tcp":
					round.keptCount = len(mux.sni.partials)
					for _, partial := range mux.sni.partials {
						round.structureByteCount += int64(cap(partial.buf)) +
							int64(unsafe.Sizeof(sniPartial{})+unsafe.Sizeof(sniFlowKey{})+unsafe.Sizeof(uintptr(0)))
					}
				case "quic":
					round.keptCount = len(mux.sni.quicFlows)
					for _, flow := range mux.sni.quicFlows {
						round.structureByteCount += int64(cap(flow.buf)) +
							int64(unsafe.Sizeof(quicSniFlow{})+unsafe.Sizeof(sniFlowKey{})+unsafe.Sizeof(uintptr(0)))
					}
				}
			}()

			// past the flow timeout, one new flow's first segment
			time.Sleep(sniSettings.FlowTimeout + time.Second)
			newPort := 40000 + flowCount
			switch protocolName {
			case "tcp":
				sendTcp(mux, uint16(newPort), 0, first)
			case "quic":
				sendQuic(t, mux, newPort, 0)
			}
			sweptHeldCount := func() int {
				mux.sni.lock.Lock()
				defer mux.sni.lock.Unlock()
				count := 0
				for key := range mux.sni.partials {
					if int(key.srcPort) != newPort {
						count += 1
					}
				}
				for key := range mux.sni.quicFlows {
					if int(key.srcPort) != newPort {
						count += 1
					}
				}
				return count
			}()
			sweptHeldCounts = append(sweptHeldCounts, sweptHeldCount)
			mux.ShedMemory()
			round.releasedChargeByteCount = int64(target.Used())
			round.releasedHeapByteCount = readMemoryBoundIosDnsPathSample().since(before).heapLiveByteCount
			rounds = append(rounds, round)
		})
	}
	judgeMemoryBoundIosDnsMuxLedgerRounds(t, "sni partials", rounds)
	for roundIndex, sweptHeldCount := range sweptHeldCounts {
		if sweptHeldCount != 0 {
			t.Errorf("sni partials %s: %d of %d flows are still held past SniSettings.FlowTimeout",
				rounds[roundIndex].name, sweptHeldCount, rounds[roundIndex].inputCount)
		}
	}

	// through NewUpgradeMux: close
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target := NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
	mux := newMemoryBoundIosDnsMuxLedgerMux(t, ctx, target)
	AssertEqual(t, ByteCount(0), target.Used())
	sendTcp(mux, 41000, 0, first)
	chargeByteCount := target.Used()
	mux.Close()
	closedChargeByteCount := target.Used()
	// a segment that reaches the mux after Close: the closed mux holds nothing
	sendTcp(mux, 41001, 0, first)
	lateChargeByteCount := target.Used()
	latePartialCount := func() int {
		mux.sni.lock.Lock()
		defer mux.sni.lock.Unlock()
		return len(mux.sni.partials)
	}()
	t.Logf("[memory-bound-ios] sni partials through the mux: charged=%d after_close=%d after_late_segment=%d late_partials=%d",
		chargeByteCount, closedChargeByteCount, lateChargeByteCount, latePartialCount)
	if chargeByteCount < ByteCount(segmentByteCount) {
		t.Errorf("a partial of %d bytes through the mux charges %d to the dns ledger", segmentByteCount, chargeByteCount)
	}
	if closedChargeByteCount != 0 {
		t.Errorf("the dns ledger still charges %d after the mux closed", closedChargeByteCount)
	}
	if lateChargeByteCount != 0 || latePartialCount != 0 {
		t.Errorf("a closed mux holds %d partials, the dns ledger charges %d", latePartialCount, lateChargeByteCount)
	}
}
