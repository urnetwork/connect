// A failure of this program while it serves one connection, one direction of a
// relay or one query stays that connection's own (containConnection): it is counted
// and reported without an address, what the connection held is released, and the
// next connection is served.
//
// Each test plants the failure in the ErrorHandler, which runs on the goroutine of
// whatever it reports, so the goroutine under test is the one that fails.

package extender

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Makes the handler's first report of the stage fail.
func testFailFirstReport(settings *ExtenderSettings, stage string) {
	errorHandler := settings.ErrorHandler
	failed := atomic.Bool{}
	settings.ErrorHandler = func(reportedStage string, err error) {
		if reportedStage == stage && failed.CompareAndSwap(false, true) {
			panic(errors.New(testPanicValue))
		}
		errorHandler(reportedStage, err)
	}
}

func TestExtenderTcpConnectionFailureStaysItsOwn(t *testing.T) {
	processLog := captureTestProcessLog(t)
	fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
		testFailFirstReport(settings, "header length")
	})
	failing := dialHandshakedExtenderConn(t, fixture)
	if err := failing.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// the stream ends before its first bytes, which the extender reports
	if err := failing.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, failing); isTestTimeout(err) {
		t.Fatalf("the failed connection was not closed: %v", err)
	}
	reported := waitForFixtureError(t, fixture, "connection failure")
	testExpectErrorHoldsNone(t, errors.Unwrap(reported), testErrorNotHeard...)
	testExpectLogHoldsNone(t, processLog, append(testClientAddressTexts(failing), testPanicValue)...)
	if text := processLog.text(); !strings.Contains(text, "a connection ended on a failure at extender_") {
		t.Fatalf("the log does not say where the connection failed:\n%s", text)
	}
	testEventually(t, "the release of the failed connection", func() bool {
		stats := fixture.server.ConnectionStats()
		return stats.FailedCount == 1 && stats.OpenCount == 0
	})

	next := dialHandshakedExtenderConn(t, fixture)
	if err := next.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	writeTestExtenderRequest(t, next)
	responseBytes := make([]byte, 12)
	if _, err := io.ReadFull(next, responseBytes); err != nil || !strings.Contains(string(responseBytes), "200") {
		t.Fatalf("the next connection got %q, %v", responseBytes, err)
	}
	if stats := fixture.server.ConnectionStats(); stats.FailedCount != 1 {
		t.Fatalf("stats = %+v, want one failed connection", stats)
	}
}

func isTestTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func TestExtenderWebRtcStreamFailureStaysItsOwn(t *testing.T) {
	server, recorder := newTestErrorServer(t, nil, func(settings *ExtenderSettings) {
		testFailFirstReport(settings, "header length")
	})
	for i, stage := range []string{"connection failure", "header length"} {
		clientConn, serverConn := net.Pipe()
		clientConn.Close()
		server.HandleWebRtcExtenderStream(context.Background(), serverConn)
		if _, err := serverConn.Write([]byte{0}); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("stream %d was left open: %v", i, err)
		}
		if reports := recorder.stageReports(stage); len(reports) != 1 {
			t.Fatalf("stream %d: %d reports of %q, want one", i, len(reports), stage)
		}
		if stats := server.ConnectionStats(); stats.FailedCount != 1 || stats.OpenCount != 0 {
			t.Fatalf("stream %d: stats = %+v, want one failed stream and none open", i, stats)
		}
	}
}

// crypto/tls asks for a quic handshake's certificate on a goroutine of its own, so
// its failure is the handshake's error.
func TestExtenderQuicCertificateFailureIsTheHandshakes(t *testing.T) {
	server, recorder := newTestErrorServer(t, nil, nil)
	// a handshake with no hello at all
	certificate, err := server.quicCarrierCertificate(nil)
	if certificate != nil || err == nil {
		t.Fatalf("certificate = %v, err = %v, want an error alone", certificate, err)
	}
	if stats := server.ConnectionStats(); stats.FailedCount != 1 {
		t.Fatalf("stats = %+v, want one failure", stats)
	}
	if reports := recorder.stageReports("connection failure"); len(reports) != 1 {
		t.Fatalf("%d reports, want one", len(reports))
	}
}

// One direction's failure ends its relay: the other direction is released and the
// relay returns.
func TestExtenderDatagramRelayFailureEndsItsRelay(t *testing.T) {
	server, _ := newTestErrorServer(t, nil, func(settings *ExtenderSettings) {
		settings.DialPacketContext = (&net.Dialer{}).DialContext
		testFailFirstReport(settings, "datagram relay read client")
	})
	destination, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer destination.Close()
	clientConn, serverConn := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	relayed := make(chan struct{})
	go func() {
		defer close(relayed)
		server.relayDatagram(ctx, cancel, serverConn, extenderDatagramHeader(destination.LocalAddr().(*net.UDPAddr)))
	}()
	// the client leaves, which the relay's reader reports
	clientConn.Close()
	select {
	case <-relayed:
	case <-time.After(30 * time.Second):
		t.Fatal("the relay did not end")
	}
	if stats := server.ConnectionStats(); stats.FailedCount != 1 {
		t.Fatalf("stats = %+v, want one failure", stats)
	}
}

// A query's failure costs its own answer: the one worker answers the next query, of
// the same source too.
func TestExtenderDnsQueryFailureStaysItsOwn(t *testing.T) {
	server, recorder := newTestErrorServer(t, nil, func(settings *ExtenderSettings) {
		settings.DnsForwardWorkerCount = 1
		testFailFirstReport(settings, "dns query")
	})
	packetConn := newRecordingPacketConn()
	forwarder := newExtenderDnsForwarder(server, packetConn)
	defer forwarder.close()
	client := net.UDPAddrFromAddrPort(netip.MustParseAddrPort("192.0.2.7:1053"))

	// too short for a query, which the worker reports
	forwarder.handleQuery([]byte{0}, client)
	testEventually(t, "the failure", func() bool {
		return len(recorder.stageReports("connection failure")) == 1
	})
	// refused without asking a resolver
	forwarder.handleQuery(newTestDnsQuery(t, 0x7777, testForwardName, dnsmessage.TypeALL), client)
	select {
	case answerBytes := <-packetConn.answers:
		var parser dnsmessage.Parser
		header, err := parser.Start(answerBytes)
		if err != nil {
			t.Fatal(err)
		}
		if header.ID != 0x7777 || header.RCode != dnsmessage.RCodeRefused {
			t.Fatalf("answer = %+v, want the second query refused", header)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the next query got no answer")
	}
	if stats := server.ConnectionStats(); stats.FailedCount != 1 {
		t.Fatalf("stats = %+v, want one failure", stats)
	}
}

// A handler that fails on the report of a failure ends nothing more.
func TestExtenderConnectionFailureReportMayFail(t *testing.T) {
	server, _ := newTestErrorServer(t, nil, func(settings *ExtenderSettings) {
		settings.ErrorHandler = func(stage string, err error) {
			panic(errors.New(testPanicValue))
		}
	})
	if server.containConnection(func() { panic(errors.New(testPanicValue)) }) {
		t.Fatal("the failure was not told")
	}
	if !server.containConnection(func() {}) {
		t.Fatal("a connection without a failure was told as failed")
	}
	// a context's end, raised to unwind, is no failure
	server.containConnection(func() { panic(errors.New("Done")) })
	if stats := server.ConnectionStats(); stats.FailedCount != 1 {
		t.Fatalf("stats = %+v, want one failure", stats)
	}
}
