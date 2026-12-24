package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/extender"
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

// An extender server's refused connections, failed dials and refused dns queries
// are logged the first at once and then once a minute with their number, no line
// names a client, the clients' own failures are not logged, and the open counts
// are zero again once the connections end. All on the synctest clock, so each
// line's instant is exact.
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
		eventLog.configureServer(settings, []string{"*.space.example"}, func() extender.ExtenderConnectionStats {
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
		// the outer handshake each, and the client's own like these
		for _, conn := range openConns {
			conn.Close()
		}
		for _, stage := range []string{
			"header length", "destination authorization", "relay", "dns query", "admission source", "proxy limit",
		} {
			settings.ErrorHandler(stage, io.EOF)
		}
		time.Sleep(time.Minute)
		expectLines("the clients' own failures")

		// failed dials: one line for each stage, with the last error of the
		// minute and the number of all
		dialErr := func(host string) error {
			return &net.OpError{Op: "dial", Net: "tcp4", Err: &net.DNSError{Err: "no such host", Name: host}}
		}
		hopErr := errors.New("dial tcp4 198.51.100.9:443: connect: connection refused")
		settings.ErrorHandler(extender.ExtenderErrorStageForwardDial, dialErr("first.space.example"))
		settings.ErrorHandler(extender.ExtenderErrorStageNLayerHopDial, hopErr)
		expectLines("the first failed dials", loggedLine{
			270 * time.Second, "extender forward dial: dial tcp4: lookup *.space.example: no such host, 1 since the last line",
		}, loggedLine{
			270 * time.Second, "extender nlayer hop dial: dial tcp4 198.51.100.9:443: connect: connection refused, 1 since the last line",
		})
		time.Sleep(30 * time.Second)
		for range 7 {
			settings.ErrorHandler(extender.ExtenderErrorStageForwardDial, dialErr("next.space.example"))
		}
		time.Sleep(30 * time.Second)
		expectLines("the failed dials of a minute", loggedLine{
			330 * time.Second, "extender forward dial: dial tcp4: lookup *.space.example: no such host, 7 since the last line",
		})
		time.Sleep(time.Minute)

		// refused dns queries: one line for each limit, with its own number
		sourceErr := errors.New("the source is over its query rate")
		totalErr := errors.New("the extender is over its query rate")
		settings.ErrorHandler(extender.ExtenderErrorStageDnsLimit, sourceErr)
		time.Sleep(time.Second)
		settings.ErrorHandler(extender.ExtenderErrorStageDnsLimit, totalErr)
		for range 9 {
			settings.ErrorHandler(extender.ExtenderErrorStageDnsLimit, sourceErr)
		}
		time.Sleep(2 * time.Minute)
		expectLines("the refused dns queries", loggedLine{
			390 * time.Second, "extender dns limit: the source is over its query rate, 1 since the last line",
		}, loggedLine{
			391 * time.Second, "extender dns limit: the extender is over its query rate, 1 since the last line",
		}, loggedLine{
			450 * time.Second, "extender dns limit: the source is over its query rate, 9 since the last line",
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

// A failed forward dial names the whitelist entry in place of a host the client
// chose under it, and keeps every other name and address.
func TestExtenderAllowedHostTextNamesTheWhitelistEntry(t *testing.T) {
	allowedHosts := []string{"api.space.example", "*.api.space.example", "listed.other.example", "*.other.example"}
	lookupErr := func(host string) error {
		return &net.OpError{Op: "dial", Net: "tcp6", Err: &net.DNSError{
			Err: "i/o timeout", Name: host, Server: "198.51.100.53:53", IsTimeout: true,
		}}
	}
	lookupText := func(host string) string {
		return "dial tcp6: lookup " + host + " on 198.51.100.53:53: i/o timeout"
	}
	for _, c := range []struct {
		name   string
		err    error
		expect string
	}{
		{"under an entry", lookupErr("chosen.api.space.example"), lookupText("*.api.space.example")},
		{"labels, digits and hyphens", lookupErr("CHOSEN.1-2.api.space.example"), lookupText("*.api.space.example")},
		{"under another entry", lookupErr("chosen.other.example"), lookupText("*.other.example")},
		{"written out", lookupErr("api.space.example"), lookupText("api.space.example")},
		{"written out under an entry", lookupErr("listed.other.example"), lookupText("listed.other.example")},
		{"with its port", errors.New("dial chosen.other.example:443 failed"), "dial *.other.example:443 failed"},
		{"an address", errors.New("dial tcp6 [2001:db8::9]:443: connect: connection refused"),
			"dial tcp6 [2001:db8::9]:443: connect: connection refused"},
		{"no name", errors.New("forward dial returned nil connection"), "forward dial returned nil connection"},
	} {
		if text := extenderAllowedHostText(c.err.Error(), allowedHosts); text != c.expect {
			t.Errorf("%s: %q, expected %q", c.name, text, c.expect)
		}
	}
}

// A dial that ran out of time is logged, and one that ended because its client
// left is not, by any stage. Root cause of the second: it is a failed dial like
// any other to the server, and a line shows one error of its minute, so a client
// that left could hide why the dials of the others failed.
func TestExtenderEventLogLeavesOutADialItsClientLeft(t *testing.T) {
	timedOutCtx, timedOutCancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer timedOutCancel()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	// the errors net gives, for an address and for a name, from a dial that
	// reaches nothing
	dialer := &net.Dialer{Resolver: &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _ string, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}}
	for _, c := range []struct {
		name string
		ctx  context.Context
		// how the line of each stage ends, empty for no line
		expectSuffix string
	}{
		{"timed out", timedOutCtx, ": i/o timeout, 1 since the last line"},
		{"client left", canceledCtx, ""},
	} {
		for _, address := range []string{"127.0.0.1:9", "api.space.example:443"} {
			for _, stage := range []string{
				extender.ExtenderErrorStageForwardDial, extender.ExtenderErrorStageDatagramForwardDial,
				extender.ExtenderErrorStageNLayerHopDial, extender.ExtenderErrorStageNLayerProbeDial,
			} {
				t.Run(c.name+"/"+address+"/"+stage, func(t *testing.T) {
					lines := []string{}
					eventLog := newExtenderEventLog(time.Minute, func(line string) { lines = append(lines, line) })
					defer eventLog.close()
					settings := extender.DefaultExtenderSettings()
					eventLog.configureServer(settings, nil, nil)
					_, err := dialer.DialContext(c.ctx, "tcp4", address)
					settings.ErrorHandler(stage, fmt.Errorf("the dial: %w", err))
					if c.expectSuffix == "" {
						if len(lines) != 0 {
							t.Fatalf("logged %q, expected nothing", lines)
						}
					} else if len(lines) != 1 || !strings.HasPrefix(lines[0], "extender "+stage+": the dial: dial tcp4") ||
						!strings.HasSuffix(lines[0], c.expectSuffix) {
						t.Fatalf("logged %q, expected one line that ends %q", lines, c.expectSuffix)
					}
				})
			}
		}
	}
}

func isTestTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
