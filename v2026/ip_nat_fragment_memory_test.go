package connect

import (
	"context"
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// What a bounded nat counts for the fragments it is given, beside two caches
// with the same bounds and no other limit that are given the same.
type natFragmentMeter struct {
	budget        *TransferMemoryBudget
	source        TransferPath
	ipv4Fragments *ipv4FragmentReassembler
	ipv6Fragments *ipv6FragmentReassembler
	// copies of the packets the nat is about to take
	packets               [][]byte
	countedTotalByteCount ByteCount
	peakByteCount         ByteCount
	failures              []string
}

// Meters the nat from here on, before its first packet.
func meterNatFragments(nat *LocalUserNat, budget *TransferMemoryBudget) *natFragmentMeter {
	meter := &natFragmentMeter{
		budget: budget, source: SourceId(NewId()),
		ipv4Fragments: newIpv4FragmentReassembler(), ipv6Fragments: newIpv6FragmentReassembler(),
	}
	meter.ipv4Fragments.maxRetainedBytes = natMemoryFragmentBytes
	meter.ipv6Fragments.maxRetainedBytes = natMemoryFragmentBytes
	nat.beforeSendPacketForTest = func(sendPacket *SendPacket) {
		for _, packet := range sendPacket.packets {
			if pooled, _ := MessagePoolCheck(packet); !pooled {
				meter.fail("a packet of %d bytes came in %d bytes that are not the pool's", len(packet), cap(packet))
			}
			meter.packets = append(meter.packets, MessagePoolCopy(packet))
		}
	}
	nat.afterSendPacketForTest = meter.measure
	return meter
}

func (self *natFragmentMeter) fail(format string, args ...any) {
	self.failures = append(self.failures, fmt.Sprintf(format, args...))
}

// One packet later: the nat counts what the two caches hold.
func (self *natFragmentMeter) measure() {
	packet := self.packets[0]
	self.packets = self.packets[1:]
	heldByteCount := self.heldByteCount()
	process := self.ipv4Fragments.process
	if packet[0]>>4 == 6 {
		process = self.ipv6Fragments.process
	}
	MessagePoolReturn(process(self.source, TransferKey{}, protocol.ProvideMode_Network, packet))

	// at most: a datagram that gave way did so before this packet was counted
	countedTotalByteCount, _ := self.budget.CountedCounts()
	self.peakByteCount = max(self.peakByteCount, heldByteCount+countedTotalByteCount-self.countedTotalByteCount)
	self.countedTotalByteCount = countedTotalByteCount
	if counted, want := self.budget.CountedByteCount(), self.heldByteCount(); counted != want {
		self.fail("the nat counts %d bytes, its caches hold %d", counted, want)
	}
}

func (self *natFragmentMeter) heldByteCount() ByteCount {
	byteCount := ByteCount(0)
	for _, datagram := range self.ipv4Fragments.datagrams {
		byteCount += natFragmentDatagramBytes
		for _, fragment := range datagram.fragments {
			byteCount += ByteCount(cap(fragment.packet)) + natFragmentRowBytes
		}
	}
	for _, datagram := range self.ipv6Fragments.datagrams {
		byteCount += natFragmentDatagramBytes
		for _, fragment := range datagram.fragments {
			byteCount += ByteCount(cap(fragment.packet)) + natFragmentRowBytes
		}
	}
	return byteCount
}

func (self *natFragmentMeter) close() {
	self.ipv4Fragments.close()
	self.ipv6Fragments.close()
}

// Dials an in-memory server that reports the size of every datagram it reads.
func natFragmentTestServer(received chan<- int) *DialContextSettings {
	return &DialContextSettings{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			local, server := net.Pipe()
			go func() {
				defer server.Close()
				buffer := make([]byte, 64*1024)
				for {
					n, err := server.Read(buffer)
					if err != nil {
						return
					}
					received <- n
				}
			}()
			return local, nil
		},
	}
}

// The pool's smallest packets that a cache of cacheByteCount holds at once.
func natSmallestFragmentCount(cacheByteCount int) int {
	return cacheByteCount / (smallPacketPoolSize + MessagePoolMetaByteCount)
}

// One datagram as fragmentCount of the largest fragments that fit the pool's
// smallest packets.
func natSmallestFragments(t *testing.T, ipVersion int, fragmentCount int) (fragments [][]byte, payloadByteCount int) {
	t.Helper()
	fragment, headerByteCount := fragmentIpv4Packet, Ipv4HeaderSizeWithoutExtensions
	if ipVersion == 6 {
		fragment, headerByteCount = fragmentIpv6Packet, Ipv6HeaderSize+ipv6FragmentHeaderSize
	}
	payloadByteCount = fragmentCount*((smallPacketPoolSize-headerByteCount)&^7) - UdpHeaderSize
	packet := MessagePoolCopy(ipOosUdpPacket(udpTestPath(ipVersion), make([]byte, payloadByteCount)))
	fragments, err := fragment(packet, smallPacketPoolSize)
	if err != nil || len(fragments) != fragmentCount {
		t.Fatalf("IPv%d: %d fragments (%v), want %d", ipVersion, len(fragments), err, fragmentCount)
	}
	return fragments, payloadByteCount
}

// Small fragments that fill two caches of cacheByteCount, one of each ip
// version, in as many datagrams as a cache takes. All stay incomplete until the
// last fragment, which completes the largest of completesVersion.
func natFragmentCacheFill(t *testing.T, cacheByteCount int, completesVersion int) (fragments [][]byte, payloadByteCount int) {
	t.Helper()
	var last []byte
	for _, ipVersion := range []int{10 - completesVersion, completesVersion} {
		roomCount := natSmallestFragmentCount(cacheByteCount)
		for datagramCount := ipv4FragmentReassemblyMaxDatagrams; 0 < datagramCount; datagramCount-- {
			heldCount := min(roomCount-(datagramCount-1), ipv4FragmentReassemblyMaxFragments)
			roomCount -= heldCount
			if ipVersion == completesVersion && last == nil {
				var datagram [][]byte
				datagram, payloadByteCount = natSmallestFragments(t, ipVersion, heldCount)
				fragments = append(fragments, datagram[:heldCount-1]...)
				last = datagram[heldCount-1]
			} else {
				datagram, _ := natSmallestFragments(t, ipVersion, heldCount+1)
				fragments = append(fragments, datagram[:heldCount]...)
				MessagePoolReturn(datagram[heldCount])
			}
		}
	}
	return append(fragments, last), payloadByteCount
}

// Many small fragments of both ip versions come into a nat by each way there
// is, an app's packets on the device's own route and on the connection's, and a
// peer's at the exit: the nat counts what its caches hold, and each completed
// datagram reaches its server.
func TestNatKeepsAndCountsTheFragmentsOfEachWayIn(t *testing.T) {
	assertMessagePoolOwnership(t)
	newNat := func(t *testing.T, settings *LocalUserNatSettings) *LocalUserNat {
		nat, err := TryNewLocalUserNat(t.Context(), "fragment caches", settings)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { nat.CloseAndWait(context.Background()) })
		return nat
	}
	for _, way := range []struct {
		name string
		// of the smaller cache on the way, the nat's or one before it
		cacheByteCount int
		// the way hands the nat fragments of incomplete datagrams
		incomplete bool
		open       func(t *testing.T, settings *LocalUserNatSettings) (nat *LocalUserNat, send func(packet []byte))
	}{
		{
			name: "the device's own", cacheByteCount: natMemoryFragmentBytes, incomplete: true,
			open: func(t *testing.T, settings *LocalUserNatSettings) (*LocalUserNat, func(packet []byte)) {
				nat, source := newNat(t, settings), SourceId(NewId())
				return nat, func(packet []byte) {
					if !nat.SendPacket(source, protocol.ProvideMode_Network, packet, 0) {
						t.Fatal("the nat refused a fragment")
					}
				}
			},
		},
		{
			name: "the connection's", cacheByteCount: natMemoryFragmentBytes,
			open: func(t *testing.T, settings *LocalUserNatSettings) (*LocalUserNat, func(packet []byte)) {
				client := newMultiClientLocalNatClient(t, func(multiSettings *MultiClientSettings) {
					multiSettings.LocalUserNatSettings = settings
					multiSettings.LocalDialContextSettings = settings.UdpBufferSettings.DialContextSettings
				})
				client.multi.SetBlockActionOverrides([]*BlockActionOverride{{
					OverrideId:    NewId(),
					Hosts:         []string{"0.0.0.0/0", "::/0"},
					BlockOverride: &BlockOverride{Block: false},
					RouteOverride: &RouteOverride{Local: true},
				}})
				return client.multi.localUserNat, func(packet []byte) {
					if !client.multi.SendPacket(client.source, protocol.ProvideMode_Network, packet, 0) {
						t.Fatal("the connection refused a fragment")
					}
				}
			},
		},
		{
			name: "the exit's", cacheByteCount: natProviderFragmentBytes,
			open: func(t *testing.T, settings *LocalUserNatSettings) (*LocalUserNat, func(packet []byte)) {
				nat, source := newNat(t, settings), SourceId(NewId())
				provider := newNatProviderMemory(t, newNatProviderMemoryClient(t), nat, func(providerSettings *RemoteUserNatProviderSettings) {
					providerSettings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
				})
				return nat, func(packet []byte) {
					provider.ClientReceive(source, []*protocol.Frame{{
						MessageType: protocol.MessageType_IpIpPacketToProvider, Raw: true, MessageBytes: packet,
					}}, Peer{ProvideMode: protocol.ProvideMode_Network})
					MessagePoolReturn(packet)
				}
			},
		},
	} {
		for _, completesVersion := range []int{4, 6} {
			synctest.Test(t, func(t *testing.T) {
				budget := NewTransferMemoryBudget(mib(4))
				settings := DefaultLocalUserNatSettings()
				settings.Log = NewNoopLogger()
				settings.MemoryBudget = budget
				// an in-memory server has no descriptor for the shared readers
				settings.UdpBufferSettings.SocketReadShardCount = 0
				received := make(chan int, 16)
				settings.UdpBufferSettings.DialContextSettings = natFragmentTestServer(received)
				nat, sendOne := way.open(t, settings)
				meter := meterNatFragments(nat, budget)
				defer meter.close()
				send := func(packets [][]byte) {
					for _, packet := range packets {
						sendOne(packet)
						synctest.Wait()
					}
				}
				requireReceived := func(payloadByteCount int) {
					select {
					case n := <-received:
						if n != payloadByteCount {
							t.Errorf("%s way, IPv%d: the server read %d bytes, want %d", way.name, completesVersion, n, payloadByteCount)
						}
					default:
						t.Errorf("%s way, IPv%d: the completed datagram of %d bytes did not arrive", way.name, completesVersion, payloadByteCount)
					}
				}

				fragments, payloadByteCount := natFragmentCacheFill(t, way.cacheByteCount, completesVersion)
				send(fragments[:len(fragments)-1])
				if way.incomplete {
					// one more of the smallest packets, and beside it the one to
					// come, has no room in either cache
					ipv4Bytes, ipv6Bytes := meter.ipv4Fragments.retainedByteCount, meter.ipv6Fragments.retainedByteCount
					heldCount := (ipv4Bytes + ipv6Bytes) / (smallPacketPoolSize + MessagePoolMetaByteCount)
					if heldCount != 2*natSmallestFragmentCount(natMemoryFragmentBytes)-1 ||
						len(meter.ipv4Fragments.datagrams) != ipv4FragmentReassemblyMaxDatagrams ||
						len(meter.ipv6Fragments.datagrams) != ipv6FragmentReassemblyMaxDatagrams {
						t.Errorf("%s way, IPv%d: the caches hold %d and %d bytes in %d and %d datagrams: they are not full", way.name, completesVersion,
							ipv4Bytes, ipv6Bytes, len(meter.ipv4Fragments.datagrams), len(meter.ipv6Fragments.datagrams))
					}
				}
				send(fragments[len(fragments)-1:])
				requireReceived(payloadByteCount)

				// and then the largest datagram the way takes in such fragments
				time.Sleep(ipv4FragmentReassemblyTimeout)
				fragments, payloadByteCount = natSmallestFragments(t, completesVersion,
					min(natSmallestFragmentCount(way.cacheByteCount), ipv4FragmentReassemblyMaxFragments))
				send(fragments)
				requireReceived(payloadByteCount)

				if 0 < len(meter.failures) {
					t.Errorf("%s way, IPv%d: %d times: %s", way.name, completesVersion, len(meter.failures), meter.failures[0])
				}
				if meter.peakByteCount == 0 || natFragmentMemoryBytes < meter.peakByteCount {
					t.Errorf("%s way, IPv%d: the nat's fragments hold up to %d bytes, want at most %d", way.name, completesVersion, meter.peakByteCount, natFragmentMemoryBytes)
				}
				t.Logf("%s way, IPv%d: at most %d bytes", way.name, completesVersion, meter.peakByteCount)
			})
		}
	}
}

// Incomplete datagrams, of the smallest and the largest fragments and of both
// ip versions, are counted while the nat holds them and never take it past the
// 240 KiB it once reserved for its life. What they held goes back, and all of
// it when the nat closes.
func TestNatIncompleteDatagramsStayInTheFragmentsRoom(t *testing.T) {
	assertMessagePoolOwnership(t)
	if most := natMemoryFixedBytes + natFragmentMemoryBytes; kib(240) < most {
		t.Fatalf("a nat takes up to %d bytes for itself and its fragments, want at most %d", most, kib(240))
	}
	for _, mtu := range []int{68, DefaultTunnelMtu} {
		synctest.Test(t, func(t *testing.T) {
			budget := NewTransferMemoryBudget(mib(4))
			settings := DefaultLocalUserNatSettings()
			settings.Log = NewNoopLogger()
			settings.MemoryBudget = budget
			nat, err := TryNewLocalUserNat(t.Context(), "incomplete", settings)
			if err != nil {
				t.Fatal(err)
			}
			processed := make(chan struct{})
			nat.afterSendPacketForTest = func() { processed <- struct{}{} }
			peakByteCount := ByteCount(0)
			send := func(ipVersion int) {
				fixture := &natFragmentTestNat{nat: nat, source: SourceId(NewId()), path: udpTestPath(ipVersion), processed: processed}
				fragments := fixture.packets(t, make([]byte, 1400), mtu)
				// all but the last, so the datagram stays incomplete
				MessagePoolReturn(fragments[len(fragments)-1])
				for _, fragment := range fragments[:len(fragments)-1] {
					fixture.send(t, fragment)
					counted := budget.CountedByteCount()
					peakByteCount = max(peakByteCount, counted)
					if natFragmentMemoryBytes < counted || counted < ByteCount(cap(fragment)) {
						t.Fatalf("mtu %d: the nat counts %d bytes for its fragments, with one of %d held", mtu, counted, cap(fragment))
					}
				}
			}
			for range 2 * ipv4FragmentReassemblyMaxDatagrams {
				send(4)
				send(6)
			}
			if peakByteCount <= natMemoryFragmentBytes {
				t.Fatalf("mtu %d: the incomplete datagrams took %d bytes at most", mtu, peakByteCount)
			}
			t.Logf("mtu %d: at most %d bytes", mtu, peakByteCount)

			time.Sleep(ipv4FragmentReassemblyTimeout)
			heldByteCount := budget.CountedByteCount()
			send(4)
			send(6)
			if counted := budget.CountedByteCount(); heldByteCount <= counted {
				t.Fatalf("mtu %d: expired datagrams are still counted: %d bytes, %d before", mtu, counted, heldByteCount)
			}
			if err := nat.CloseAndWait(context.Background()); err != nil {
				t.Fatal(err)
			}
			if counted, uncounted := budget.CountedCounts(); counted == 0 || counted != uncounted || budget.UsedByteCount() != 0 {
				t.Fatalf("mtu %d: a closed nat counted %d bytes, gave back %d and reserves %d", mtu, counted, uncounted, budget.UsedByteCount())
			}
		})
	}
}

// An embedder sends many small fragments in buffers of its own, smaller than
// the pool's: the nat keeps what it has room for, a datagram it has no room for
// leaves nothing behind, and the next one arrives.
func TestNatGoesOnAfterMoreSmallFragmentsThanItKeeps(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(4))
		settings := DefaultLocalUserNatSettings()
		settings.Log = NewNoopLogger()
		settings.MemoryBudget = budget
		// an in-memory server has no descriptor for the shared readers
		settings.UdpBufferSettings.SocketReadShardCount = 0
		received := make(chan int, 16)
		settings.UdpBufferSettings.DialContextSettings = natFragmentTestServer(received)
		nat, err := TryNewLocalUserNat(t.Context(), "small buffers", settings)
		if err != nil {
			t.Fatal(err)
		}
		source := SourceId(NewId())
		send := func(packet []byte) {
			if !nat.SendPacket(source, protocol.ProvideMode_Network, packet, 0) {
				t.Fatal("the nat refused a packet")
			}
			synctest.Wait()
		}

		const heldCount = ipv4FragmentReassemblyMaxFragments
		type datagram struct {
			fragments [][]byte
			// what the nat holds of it
			byteCount ByteCount
		}
		datagrams := []*datagram{}
		for range ipv4FragmentReassemblyMaxDatagrams {
			for _, ipVersion := range []int{4, 6} {
				fragment, headerByteCount := fragmentIpv4Packet, Ipv4HeaderSizeWithoutExtensions
				if ipVersion == 6 {
					fragment, headerByteCount = fragmentIpv6Packet, Ipv6HeaderSize+ipv6FragmentHeaderSize
				}
				pooled, err := fragment(MessagePoolCopy(ipOosUdpPacket(udpTestPath(ipVersion), make([]byte, (heldCount+1)*8-UdpHeaderSize))), headerByteCount+8)
				if err != nil || len(pooled) != heldCount+1 {
					t.Fatalf("IPv%d: %d fragments (%v), want %d", ipVersion, len(pooled), err, heldCount+1)
				}
				next := &datagram{}
				for _, packet := range pooled {
					next.fragments = append(next.fragments, append(make([]byte, 0, len(packet)), packet...))
					MessagePoolReturn(packet)
				}
				datagrams = append(datagrams, next)
			}
		}
		heldByteCount, peakByteCount, droppedCount := ByteCount(0), ByteCount(0), 0
		// all but the last of each, so every datagram stays incomplete
		for i := range heldCount {
			for _, next := range datagrams {
				byteCount := ByteCount(cap(next.fragments[i])) + natFragmentRowBytes
				if next.byteCount == 0 {
					byteCount += natFragmentDatagramBytes
				}
				if heldByteCount+byteCount <= natFragmentMemoryBytes {
					heldByteCount += byteCount
					next.byteCount += byteCount
				} else {
					heldByteCount -= next.byteCount
					next.byteCount = 0
					droppedCount += 1
				}
				send(next.fragments[i])
				if counted := budget.CountedByteCount(); counted != heldByteCount {
					t.Fatalf("after %d dropped datagrams the nat counts %d bytes, want %d", droppedCount, counted, heldByteCount)
				}
				peakByteCount = max(peakByteCount, heldByteCount)
			}
		}
		if droppedCount == 0 || natFragmentMemoryBytes < peakByteCount {
			t.Fatalf("the nat dropped %d datagrams and held up to %d bytes, want some and at most %d", droppedCount, peakByteCount, natFragmentMemoryBytes)
		}

		time.Sleep(ipv4FragmentReassemblyTimeout)
		payload := make([]byte, 1400)
		for _, ipVersion := range []int{4, 6} {
			fixture := &natFragmentTestNat{path: udpTestPath(ipVersion)}
			for _, fragment := range fixture.packets(t, payload, DefaultTunnelMtu) {
				send(fragment)
			}
			select {
			case n := <-received:
				if n != len(payload) {
					t.Fatalf("IPv%d: the server read %d bytes, want %d", ipVersion, n, len(payload))
				}
			default:
				t.Fatalf("IPv%d: the next datagram did not arrive", ipVersion)
			}
		}
		if counted := budget.CountedByteCount(); counted != 0 {
			t.Fatalf("%d bytes are counted with every datagram expired or complete", counted)
		}
		if err := nat.CloseAndWait(context.Background()); err != nil {
			t.Fatal(err)
		}
		if counted, uncounted := budget.CountedCounts(); counted != uncounted || budget.UsedByteCount() != 0 {
			t.Fatalf("a closed nat counted %d bytes, gave back %d and reserves %d", counted, uncounted, budget.UsedByteCount())
		}
	})
}

// A datagram whose last fragment arrives while there is no room for the packet
// rebuilt from it is dropped whole. Sent again with room, it is rebuilt.
func TestNatDatagramWithoutRoomToRebuildLeavesNothing(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, ipVersion := range []int{4, 6} {
		budget := NewTransferMemoryBudget(mib(1))
		memory := &natFragmentMemory{budget: budget}
		ipv4Fragments, ipv6Fragments := newIpv4FragmentReassembler(), newIpv6FragmentReassembler()
		ipv4Fragments.memory, ipv6Fragments.memory = memory, memory
		process, datagramCount := ipv4Fragments.process, func() int { return len(ipv4Fragments.datagrams) + ipv4Fragments.retainedByteCount }
		if ipVersion == 6 {
			process, datagramCount = ipv6Fragments.process, func() int { return len(ipv6Fragments.datagrams) + ipv6Fragments.retainedByteCount }
		}
		source := SourceId(NewId())
		send := func() (packet []byte) {
			fragments, _ := natSmallestFragments(t, ipVersion, 2)
			for _, fragment := range fragments {
				packet = process(source, TransferKey{}, protocol.ProvideMode_Network, fragment)
			}
			return packet
		}

		fragmentsByteCount := natFragmentDatagramBytes + 2*(smallPacketPoolSize+MessagePoolMetaByteCount+natFragmentRowBytes)
		othersByteCount := natFragmentMemoryBytes - fragmentsByteCount
		if !memory.hold(othersByteCount) {
			t.Fatal("the others' fragments have no room")
		}
		if packet := send(); packet != nil || datagramCount() != 0 || budget.CountedByteCount() != othersByteCount {
			t.Fatalf("IPv%d: without room to rebuild it: a packet of %d bytes, %d left in the cache and %d counted, want none, 0 and %d",
				ipVersion, len(packet), datagramCount(), budget.CountedByteCount(), othersByteCount)
		}
		memory.release(othersByteCount)
		packet := send()
		if packet == nil || datagramCount() != 0 || budget.CountedByteCount() != retainedMessageCapacity(ByteCount(len(packet))) {
			t.Fatalf("IPv%d: with room: a packet of %d bytes, %d left in the cache and %d counted", ipVersion, len(packet), datagramCount(), budget.CountedByteCount())
		}
		MessagePoolReturn(packet)
		memory.releaseRebuilt()
		if budget.CountedByteCount() != 0 || memory.byteCount != 0 {
			t.Fatalf("IPv%d: %d bytes stay counted", ipVersion, budget.CountedByteCount())
		}
	}
}
