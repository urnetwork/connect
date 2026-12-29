package connect

// The connections to DNS servers that stay open while nobody asks
// (dohCacheLifecycle.closeIdleConns), over TLS and HTTP/2 as the servers speak
// it, in virtual time.

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// The dialer of a cache, and the HTTP/2 servers behind it.
type testDohIdleHttp2Servers struct {
	certificate tls.Certificate

	stateLock sync.Mutex
	// how many of the next requests are refused (REFUSED_STREAM), which the
	// client then sends again on the same connection
	refuseCount int
	// how many of the next requests get no answer
	dropCount int
	// runs once, before the next connection closes
	closing   func()
	openCount int
	dialCount int
}

func (self *testDohIdleHttp2Servers) dial(_ context.Context, _ string, _ string) (net.Conn, error) {
	conn, serverConn := net.Pipe()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.openCount += 1
	self.dialCount += 1
	go self.serve(serverConn)
	return &testDohIdleConn{Conn: conn, closed: func() {
		if closing := self.takeClosing(); closing != nil {
			closing()
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.openCount -= 1
	}}, nil
}

func (self *testDohIdleHttp2Servers) takeClosing() func() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	closing := self.closing
	self.closing = nil
	return closing
}

func (self *testDohIdleHttp2Servers) refuse() bool {
	return self.take(&self.refuseCount)
}

func (self *testDohIdleHttp2Servers) drop() bool {
	return self.take(&self.dropCount)
}

func (self *testDohIdleHttp2Servers) take(count *int) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if *count == 0 {
		return false
	}
	*count -= 1
	return true
}

func (self *testDohIdleHttp2Servers) serve(conn net.Conn) {
	defer conn.Close()
	tlsConn := tls.Server(conn, &tls.Config{
		Certificates: []tls.Certificate{self.certificate},
		NextProtos:   []string{"h2"},
	})
	if _, err := io.ReadFull(tlsConn, make([]byte, len(http2.ClientPreface))); err != nil {
		return
	}
	framer := http2.NewFramer(tlsConn, tlsConn)
	framer.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	// a pipe holds nothing, so the server reads on while it writes
	writes := make(chan func(), 16)
	defer close(writes)
	go func() {
		for write := range writes {
			write()
		}
	}()
	writes <- func() {
		framer.WriteSettings()
	}
	for {
		frame, err := framer.ReadFrame()
		if err != nil {
			return
		}
		switch frame := frame.(type) {
		case *http2.SettingsFrame:
			if !frame.IsAck() {
				writes <- func() {
					framer.WriteSettingsAck()
				}
			}
		case *http2.PingFrame:
			if !frame.IsAck() {
				data := frame.Data
				writes <- func() {
					framer.WritePing(true, data)
				}
			}
		case *http2.MetaHeadersFrame:
			streamId := frame.StreamID
			if self.refuse() {
				writes <- func() {
					framer.WriteRSTStream(streamId, http2.ErrCodeRefusedStream)
				}
				continue
			}
			if self.drop() {
				continue
			}
			recorder := httptest.NewRecorder()
			writeDohWire(recorder, httptest.NewRequest("GET", frame.PseudoValue("path"), nil), []netip.Addr{netip.MustParseAddr("203.0.113.70")}, 300, false)
			var headers bytes.Buffer
			encoder := hpack.NewEncoder(&headers)
			encoder.WriteField(hpack.HeaderField{Name: ":status", Value: "200"})
			encoder.WriteField(hpack.HeaderField{Name: "content-type", Value: "application/dns-message"})
			writes <- func() {
				framer.WriteHeaders(http2.HeadersFrameParam{StreamID: streamId, BlockFragment: headers.Bytes(), EndHeaders: true})
				framer.WriteData(streamId, true, recorder.Body.Bytes())
			}
		}
	}
}

// Three servers of a cache that keeps two connections, each asked once, a second
// apart.
func runDohIdleHttp2Test(t *testing.T, refuseCount int, run func(t *testing.T, servers *testDohIdleHttp2Servers, ask func(server int) error)) {
	dohUrls := []string{}
	for server := range 3 {
		dohUrls = append(dohUrls, fmt.Sprintf("https://192.0.2.%d/dns-query", 71+server))
	}
	certificate, rootCas := memoryBoundIosDnsPathCertificate(t, dohUrls)
	synctest.Test(t, func(t *testing.T) {
		servers := &testDohIdleHttp2Servers{certificate: certificate, refuseCount: refuseCount}
		settings := DefaultDohSettings()
		settings.Log = NewNoopLogger()
		settings.MaxServersPerQuery = 2
		settings.Http2ReadIdleTimeout = 10 * time.Second
		settings.DnsResolverSettings = &DnsResolverSettings{
			EnableRemoteDoh:   true,
			RemoteDohUrlsIpv4: dohUrls,
			TlsConfig:         &tls.Config{RootCAs: rootCas},
		}
		settings.DialContextSettings = &DialContextSettings{DialContext: servers.dial}
		cache := NewDohCache(settings)
		defer cache.Close()
		ask := func(server int) error {
			_, _, err := cache.remoteClient.queryWireRawDetailedWithRoute(t.Context(), dohUrls[server], dnsmessage.TypeA, "idle.example")
			return err
		}
		for server := range dohUrls {
			if err := ask(server); err != nil {
				t.Fatalf("premise: server %d gave no answer: %v", server, err)
			}
			time.Sleep(time.Second)
		}
		run(t, servers, ask)
	})
}

func (self *testDohIdleHttp2Servers) expect(t *testing.T, openCount int, dialCount int) {
	t.Helper()
	synctest.Wait()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.openCount != openCount || self.dialCount != dialCount {
		t.Errorf("%d connections are open after %d dials, expected %d after %d", self.openCount, self.dialCount, openCount, dialCount)
	}
}

// A name asked for over a connection just as it closes is asked again over a new
// one.
func TestDohAsksAgainOverAConnectionThatCloses(t *testing.T) {
	runDohIdleHttp2Test(t, 0, func(t *testing.T, servers *testDohIdleHttp2Servers, ask func(server int) error) {
		answered := make(chan error, 1)
		closes := make(chan struct{})
		func() {
			servers.stateLock.Lock()
			defer servers.stateLock.Unlock()
			servers.dropCount = 1
			servers.closing = func() {
				defer close(closes)
				go func() {
					answered <- ask(0)
				}()
				synctest.Wait()
				if servers.drop() {
					t.Error("premise: the request is not on the connection that closes")
				}
			}
		}()
		<-closes
		if err := <-answered; err != nil {
			t.Errorf("server 0 gave no answer: %v", err)
		}
		servers.expect(t, 3, 4)
	})
}

// A request that its connection sent twice is one request: the connection closes
// when its time comes.
func TestDohKeepsNoConnectionForARequestSentTwice(t *testing.T) {
	runDohIdleHttp2Test(t, 1, func(t *testing.T, servers *testDohIdleHttp2Servers, ask func(server int) error) {
		if servers.refuse() {
			t.Fatal("premise: no request was refused")
		}
		time.Sleep(time.Minute)
		servers.expect(t, 2, 3)
	})
}
