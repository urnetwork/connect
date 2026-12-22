package main

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/extender"
)

// Hands an extender server the connections a test makes, each from the address
// the test gives it.
type testEventLogListener struct {
	conns     chan net.Conn
	closeOnce sync.Once
	closed    chan struct{}
}

func (self *testEventLogListener) Accept() (net.Conn, error) {
	select {
	case conn := <-self.conns:
		return conn, nil
	case <-self.closed:
		return nil, net.ErrClosed
	}
}

func (self *testEventLogListener) Close() error {
	self.closeOnce.Do(func() { close(self.closed) })
	return nil
}

func (self *testEventLogListener) Addr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.MustParseAddrPort("203.0.113.1:443"))
}

type testEventLogConn struct {
	net.Conn
	remoteAddr net.Addr
}

func (self *testEventLogConn) RemoteAddr() net.Addr {
	return self.remoteAddr
}

// An extender server's refused connections and failures are logged the first at
// once and then once a minute with their number, no line names a client, and
// the open counts are zero again once the connections end. All on the synctest
// clock, so each line's instant is exact.
func TestExtenderEventLogBoundsWhatTheServerRefusesAndFails(t *testing.T) {
	// the process-wide message pool worker must not start inside the bubble
	connect.GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		type loggedLine struct {
			after time.Duration
			line  string
		}
		start := time.Now()
		var linesLock sync.Mutex
		lines := []loggedLine{}
		eventLog := newExtenderEventLog(time.Minute, func(line string) {
			linesLock.Lock()
			defer linesLock.Unlock()
			lines = append(lines, loggedLine{after: time.Since(start), line: line})
		})
		defer eventLog.close()

		listener := &testEventLogListener{conns: make(chan net.Conn), closed: make(chan struct{})}
		settings := extender.DefaultExtenderSettings()
		settings.MaxConnectionCountPerSource = 2
		settings.MaxConnectionCount = 3
		// a connection that says nothing stays open for the test
		settings.HeaderTimeout = time.Hour
		settings.Listen = func(network string, address string) (net.Listener, error) {
			return listener, nil
		}
		settings.ListenPacket = func(network string, address string) (net.PacketConn, error) {
			return nil, errors.New("this test serves tcp only")
		}
		var server *extender.ExtenderServer
		eventLog.configureServer(settings, func() extender.ExtenderConnectionStats {
			return server.ConnectionStats()
		})
		server = extender.NewExtenderServer(
			t.Context(),
			nil,
			nil,
			map[int][]connect.ExtenderConnectMode{443: {connect.ExtenderConnectModeTcpTls}},
			&net.Dialer{},
			settings,
		)
		serveDone := make(chan error, 1)
		go func() { serveDone <- server.ListenAndServe() }()

		// the client's end of a connection from an address, once the server has
		// taken or refused it
		dial := func(address string) net.Conn {
			clientConn, serverConn := net.Pipe()
			listener.conns <- &testEventLogConn{
				Conn:       serverConn,
				remoteAddr: net.TCPAddrFromAddrPort(netip.MustParseAddrPort(address)),
			}
			synctest.Wait()
			return clientConn
		}
		expectRefused := func(clientConn net.Conn) {
			t.Helper()
			clientConn.SetReadDeadline(time.Now().Add(time.Second))
			if _, err := clientConn.Read(make([]byte, 1)); err == nil || isTestTimeout(err) {
				t.Fatalf("the connection was not refused: %v", err)
			}
		}
		refusedLine := func(bySource string, byTotal string, open string) string {
			return "extender connections: refused " + bySource + " by source, " + byTotal +
				" by total, 0 at accept, 0 by proxy source, 0 by proxy total, " +
				"0 by measurement subnet since the last line; " + open + " open, 0 proxied"
		}
		expected := []loggedLine{}
		expectLines := func(what string, more ...loggedLine) {
			t.Helper()
			synctest.Wait()
			expected = append(expected, more...)
			linesLock.Lock()
			defer linesLock.Unlock()
			if !slices.Equal(lines, expected) {
				t.Fatalf("%s: logged\n%v\nexpected\n%v", what, lines, expected)
			}
		}

		// two connections of one source are its limit, and the third is
		// refused and logged at once
		const source = "192.0.2.7"
		const otherSource = "[2001:db8:77::9]"
		openConns := []net.Conn{dial(source + ":4001"), dial(source + ":4002")}
		expectLines("within the limits")
		expectRefused(dial(source + ":4003"))
		expectLines("the first refusal", loggedLine{0, refusedLine("1", "0", "2")})

		// what follows within the minute waits for its end
		time.Sleep(20 * time.Second)
		for range 40 {
			expectRefused(dial(source + ":4004"))
		}
		openConns = append(openConns, dial(otherSource+":4005"))
		for range 5 {
			expectRefused(dial(otherSource + ":4006"))
		}
		time.Sleep(40*time.Second - time.Nanosecond)
		expectLines("a minute with refusals, before its end")
		time.Sleep(time.Nanosecond)
		expectLines("a minute with refusals", loggedLine{time.Minute, refusedLine("40", "5", "3")})

		// a minute with none logs none, and the next refusal is a first again
		time.Sleep(90 * time.Second)
		expectLines("minutes with none")
		expectRefused(dial(source + ":4007"))
		expectLines("a refusal after a quiet minute", loggedLine{150 * time.Second, refusedLine("0", "1", "3")})
		time.Sleep(time.Minute)

		// three connections end before they say anything, which is a failure of
		// the outer handshake each
		for _, conn := range openConns {
			conn.Close()
		}
		expectLines("the first failure", loggedLine{
			210 * time.Second, "extender outer TLS handshake: EOF, 1 since the last line",
		})
		time.Sleep(time.Minute)
		expectLines("the other failures", loggedLine{
			270 * time.Second, "extender outer TLS handshake: EOF, 2 since the last line",
		})
		if stats, expectedStats := server.ConnectionStats(), (extender.ExtenderConnectionStats{
			RefusedBySourceCount: 41,
			RefusedByTotalCount:  6,
		}); stats != expectedStats {
			t.Fatalf("the counts are %+v, expected %+v", stats, expectedStats)
		}

		for _, logged := range lines {
			for _, address := range []string{"192.0.2", "2001:db8", "203.0.113"} {
				if strings.Contains(logged.line, address) {
					t.Errorf("the line %q has an address", logged.line)
				}
			}
		}
		server.CloseAndWait()
		<-serveDone
	})
}

func isTestTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
