// The udp 53 forwarder's one in-flight query per source (A6) ends when the
// answer is ready, not after it is written. A stub resolver asks again as soon
// as it reads an answer, often AAAA after A from the same address, while the
// worker that wrote that answer may not have returned from the write yet.

package extender

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// A dns socket that holds the first answer written on it, after the write,
// until the test releases it, and that tells when the carrier's read loop has
// come back for another datagram after two queries. The loop admits or refuses
// each query before it reads again, so by then the second query was decided.
type heldAnswerPacketConn struct {
	net.PacketConn
	readCount     atomic.Int64
	writeCount    atomic.Int64
	secondDecided chan struct{}
	secondOnce    sync.Once
	releaseFirst  chan struct{}
}

func (self *heldAnswerPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	if 2 <= self.readCount.Load() {
		self.secondOnce.Do(func() { close(self.secondDecided) })
	}
	n, addr, err := self.PacketConn.ReadFrom(b)
	if err == nil {
		self.readCount.Add(1)
	}
	return n, addr, err
}

func (self *heldAnswerPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	n, err := self.PacketConn.WriteTo(b, addr)
	if self.writeCount.Add(1) == 1 {
		<-self.releaseFirst
	}
	return n, err
}

// A query asked as soon as the previous answer arrived is admitted and
// answered while the worker that wrote that answer is still in the write.
func TestExtenderForwarderAdmitsAQueryAskedAsSoonAsTheAnswerArrives(t *testing.T) {
	addr := netip.MustParseAddr("192.0.2.14")
	answerBytes := newTestDnsAnswer(t, testForwardName, dnsmessage.TypeA, addr, 1)
	held := &heldAnswerPacketConn{
		secondDecided: make(chan struct{}),
		releaseFirst:  make(chan struct{}),
	}
	releaseFirst := sync.OnceFunc(func() { close(held.releaseFirst) })
	fixture := newExtenderFixtureWithSetup(t, "127.0.0.1", []string{testSecret}, nil, func(fixture *extenderFixture, settings *ExtenderSettings) {
		settings.DnsForward = func(context.Context, dnsmessage.Type, string) ([]byte, bool) {
			return answerBytes, true
		}
		listenPacket := settings.ListenPacket
		settings.ListenPacket = func(network string, address string) (net.PacketConn, error) {
			packetConn, err := listenPacket(network, address)
			if err != nil || address != fmt.Sprintf(":%d", fixture.dnsPort) {
				return packetConn, err
			}
			held.PacketConn = packetConn
			return held, nil
		}
	})
	// registered after the fixture, so it runs before the server is joined,
	// which waits for the worker held in the write
	t.Cleanup(releaseFirst)
	conn := newTestDnsClient(t, fixture)

	exchangeTestDnsQuery(t, conn, newTestDnsQuery(t, 0x0a01, testForwardName, dnsmessage.TypeA))
	// the first answer has arrived, and its worker is held in the write
	if _, err := conn.Write(newTestDnsQuery(t, 0x0a02, testForwardName, dnsmessage.TypeA)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-held.secondDecided:
	case <-time.After(10 * time.Second):
		t.Fatal("the carrier did not read the second query")
	}
	for drained := false; !drained; {
		select {
		case err := <-fixture.errors:
			if strings.Contains(err.Error(), "in flight") {
				t.Fatalf("the second query was refused while the first answer's worker was in the write: %v", err)
			}
		default:
			drained = true
		}
	}
	releaseFirst()

	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	responseBytes := make([]byte, 8192)
	n, err := conn.Read(responseBytes)
	if err != nil {
		t.Fatalf("no answer to the second query: %v", err)
	}
	var message dnsmessage.Message
	if err := message.Unpack(responseBytes[0:n]); err != nil {
		t.Fatalf("the answer does not parse: %v", err)
	}
	if message.Header.ID != 0x0a02 || !message.Header.Response || len(message.Answers) != 1 {
		t.Fatalf("answer = %+v with %d answer(s), expected the response to id 0x0a02", message.Header, len(message.Answers))
	}
}
