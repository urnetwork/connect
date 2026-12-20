package connect

// The sni capture's charges to the owner's dns memory target
// (sniSniffer.chargeLocked): they follow the partials and the QUIC flows
// through every way in and out, the ones that have waited longest go when the
// target lacks the room, and a ClientHello whose last segment arrives is named
// however full the target is. TestMemoryBoundIosSniPartialsFitTheDnsLedger
// measures the estimates against the heap, through the mux.

import (
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

// A sniffer charged to a target, and the names it recorded.
type sniTargetTest struct {
	t        *testing.T
	settings *SniSettings
	target   *MemoryTarget
	sniffer  *sniSniffer
	names    []string
}

func newSniTargetTest(t *testing.T, settings *SniSettings, target *MemoryTarget) *sniTargetTest {
	self := &sniTargetTest{
		t:        t,
		settings: settings,
		target:   target,
	}
	self.sniffer = newSniSniffer(func() *SniSettings {
		return settings
	}, target, func(dstAddr netip.Addr, serverName string) {
		self.names = append(self.names, serverName)
	})
	return self
}

func (self *sniTargetTest) tcp(srcPort int, payload []byte) {
	self.t.Helper()
	self.sniffer.observe(tls443Packet(self.t, "192.0.2.10", "198.51.100.20", srcPort, payload))
}

func (self *sniTargetTest) quic(srcPort int, packetNumber uint32, offset int, data []byte) {
	self.t.Helper()
	self.sniffer.observeQuic(quicTestSegment(srcPort, quicTestInitial(self.t, quicVersion1, quicTestDcid, packetNumber, quicTestCryptoFrame(offset, data))))
}

// Fails unless the target charges otherByteCount and exactly the estimates of
// what the sniffer holds, which must be partialCount partials and flowCount
// QUIC flows.
func (self *sniTargetTest) assertCharge(step string, partialCount int, flowCount int, otherByteCount ByteCount) {
	self.t.Helper()
	byteCount := ByteCount(0)
	for _, partial := range self.sniffer.partials {
		byteCount += sniPartialByteCount(partial)
	}
	for _, flow := range self.sniffer.quicFlows {
		byteCount += quicSniFlowByteCount(flow)
	}
	if len(self.sniffer.partials) != partialCount || len(self.sniffer.quicFlows) != flowCount {
		self.t.Fatalf("%s: %d partials and %d quic flows held, want %d and %d",
			step, len(self.sniffer.partials), len(self.sniffer.quicFlows), partialCount, flowCount)
	}
	if self.sniffer.chargeByteCount != byteCount || self.target.Used() != byteCount+otherByteCount {
		self.t.Fatalf("%s: %d estimated bytes held, the sniffer counts %d, the target charges %d beside %d of others",
			step, byteCount, self.sniffer.chargeByteCount, self.target.Used()-otherByteCount, otherByteCount)
	}
}

// A TLS record whose ClientHello spans two segments.
func sniTargetTestHello(sni string) []byte {
	record := append([]byte{tlsRecordTypeHandshake, tlsVersionMajor, 0x01, 0x00, 0x00}, quicTestLargeClientHello(sni)...)
	recordBodyByteCount := len(record) - 5
	record[3] = byte(recordBodyByteCount >> 8)
	record[4] = byte(recordBodyByteCount)
	return record
}

func TestSniSnifferChargeFollowsWhatItHolds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultSniSettings()
		settings.MaxFlows = 4
		test := newSniTargetTest(t, settings, NewMemoryTarget(mib(1)))
		test.assertCharge("empty", 0, 0, 0)

		hello := sniTargetTestHello("tcp.example")
		quicHello := quicTestLargeClientHello("quic.example")
		test.tcp(40000, hello[:500])
		test.assertCharge("partial", 1, 0, 0)
		test.tcp(40000, hello[500:1500])
		test.assertCharge("partial grown", 1, 0, 0)
		test.quic(40000, 0, 0, quicHello[:1000])
		test.assertCharge("quic flow", 1, 1, 0)
		test.tcp(40000, hello[1500:])
		test.assertCharge("partial complete", 0, 1, 0)
		// named, a QUIC flow keeps its place alone
		test.quic(40000, 1, 1000, quicHello[1000:])
		test.assertCharge("quic flow complete", 0, 1, 0)
		AssertEqual(t, quicSniFlowBaseByteCount, test.target.Used())
		AssertEqual(t, []string{"tcp.example", "quic.example"}, test.names)

		// past MaxFlows
		for i := range 2 * settings.MaxFlows {
			test.tcp(41000+i, hello[:1000])
			test.quic(41000+i, 0, 0, quicHello[:1000])
		}
		test.assertCharge("max flows", settings.MaxFlows, settings.MaxFlows, 0)
		// past MaxBufferedByteCount a partial goes and a QUIC flow is given up
		settings.MaxBufferedByteCount = kib(2)
		test.tcp(42000, hello[:1000])
		test.quic(42000, 0, 0, quicHello[:1000])
		test.assertCharge("max buffered bytes", 2, settings.MaxFlows, 0)
		// past FlowTimeout
		time.Sleep(settings.FlowTimeout + time.Second)
		test.tcp(43000, hello[:1000])
		test.quic(43000, 0, 0, quicHello[:1000])
		test.assertCharge("flow timeout", 1, 1, 0)

		test.sniffer.shed()
		test.assertCharge("shed", 0, 0, 0)
		test.tcp(44000, hello[:1000])
		test.quic(44000, 0, 0, quicHello[:1000])
		test.assertCharge("after shed", 1, 1, 0)

		// closed, nothing is held, and what arrives whole is still read
		test.sniffer.close()
		test.tcp(45000, hello[:1000])
		test.quic(45000, 0, 0, quicHello[:1000])
		test.assertCharge("closed", 0, 0, 0)
		test.names = nil
		test.tcp(45001, buildClientHello("whole.example"))
		test.quic(45001, 0, 0, quicTestClientHello("whole-quic.example"))
		test.assertCharge("closed, whole hellos", 0, 0, 0)
		AssertEqual(t, []string{"whole.example", "whole-quic.example"}, test.names)
	})
}

// With room for three partials left, a QUIC flow takes the place of the two
// that have waited longest, and a partial in turn that of the third.
func TestSniSnifferLongestWaitingGoWhenTheTargetLacksTheRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const capacity = ByteCount(256 * 1024)
		test := newSniTargetTest(t, DefaultSniSettings(), NewMemoryTarget(capacity))
		hello := sniTargetTestHello("kept.example")
		quicHello := quicTestLargeClientHello("quic.example")
		// a 1000-byte segment is a 1024-byte allocation
		partialByteCount := sniPartialBaseByteCount + 1024
		// the owner's other retained state
		otherByteCount := capacity - dohCacheTargetRequestByteCount(capacity) - 3*partialByteCount
		if !test.target.TryReserve(otherByteCount) {
			t.Fatal("the other retained state fits")
		}
		for i := range 3 {
			test.tcp(40000+i, hello[:1000])
			time.Sleep(time.Millisecond)
		}
		test.assertCharge("three partials", 3, 0, otherByteCount)

		test.quic(50000, 0, 0, quicHello[:1000])
		test.assertCharge("a quic flow", 1, 1, otherByteCount)
		time.Sleep(time.Millisecond)
		// the two that went are not reassembled, the third is
		for i := range 3 {
			test.tcp(40000+i, hello[1000:])
		}
		AssertEqual(t, []string{"kept.example"}, test.names)
		test.assertCharge("the third is complete", 0, 1, otherByteCount)

		// the QUIC flow waited longer than the partials that fill the room now
		for i := range 3 {
			test.tcp(41000+i, hello[:1000])
			time.Sleep(time.Millisecond)
		}
		test.assertCharge("three partials again", 3, 0, otherByteCount)
	})
}

// In-flight work that lacks the room takes it from the partials and QUIC flows
// that have waited longest, as many as it lacks and no more.
func TestSniSnifferReclaimLetsTheLongestWaitingGo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		test := newSniTargetTest(t, DefaultSniSettings(), NewMemoryTarget(mib(1)))
		hello := sniTargetTestHello("kept.example")
		test.tcp(40000, hello[:1000])
		time.Sleep(time.Millisecond)
		test.quic(50000, 0, 0, quicTestLargeClientHello("quic.example")[:1000])
		time.Sleep(time.Millisecond)
		test.tcp(40001, hello[:1000])
		test.assertCharge("held", 2, 1, 0)

		test.sniffer.reclaim(1)
		test.assertCharge("a byte", 1, 1, 0)
		test.sniffer.reclaim(1)
		test.assertCharge("another byte", 1, 0, 0)
		test.tcp(40001, hello[1000:])
		AssertEqual(t, []string{"kept.example"}, test.names)
		test.tcp(40002, hello[:1000])
		test.sniffer.reclaim(mib(1))
		test.assertCharge("all", 0, 0, 0)
	})
}

// Requests in flight may take the headroom the capture leaves and more. No
// partial finds room then, even with every other gone, so the ones held stay;
// a ClientHello that its last segment completes needs none.
func TestSniSnifferKeepsItsPartialsWhileRequestsFillTheTarget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		test := newSniTargetTest(t, DefaultSniSettings(), NewMemoryTarget(kib(256)))
		hello := sniTargetTestHello("held.example")
		quicHello := quicTestLargeClientHello("held-quic.example")
		test.tcp(40000, hello[:1000])
		test.quic(40000, 0, 0, quicHello[:1000])
		test.assertCharge("held", 1, 1, 0)

		requestByteCount := test.target.Available()
		if !test.target.TryReserve(requestByteCount) {
			t.Fatal("the requests take the rest of the target")
		}
		test.tcp(40001, hello[:1000])
		test.quic(40001, 0, 0, quicHello[:1000])
		test.assertCharge("no room for more", 1, 1, requestByteCount)

		test.tcp(40000, hello[1000:])
		test.quic(40000, 1, 1000, quicHello[1000:])
		test.tcp(40002, buildClientHello("whole.example"))
		AssertEqual(t, []string{"held.example", "held-quic.example", "whole.example"}, test.names)
		test.assertCharge("complete", 0, 1, requestByteCount)
	})
}
