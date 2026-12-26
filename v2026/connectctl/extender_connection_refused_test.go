package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/extender"
)

// The command logs a connection its limits refused, with how many are open, and
// says nothing of whose it was. The open ones leave the count as they end. Root
// cause: the server closes a refused connection without a word, and the command
// asked it for none, so an extender at its limit looked like an idle one.
func TestExtenderCommandLogsARefusedConnection(t *testing.T) {
	logBuffer := captureTestExtenderLog(t)
	operator := newTestExtenderOperator(t)
	command := startTestCamouflageCommand(t, operator, func(options *extenderOptions) {
		options.configureServer = func(settings *extender.ExtenderSettings) {
			settings.MaxConnectionCountPerSource = 1
			// a connection that says nothing stays open for the test
			settings.HeaderTimeout = 5 * time.Minute
		}
	})
	dial := func() net.Conn {
		conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(command.tcpPort)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	await := func(what string, done func() bool) {
		t.Helper()
		for endTime := time.Now().Add(10 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
			if endTime.Before(time.Now()) {
				t.Fatalf("%s: no after 10 s", what)
			}
		}
	}

	held := dial()
	await("the first connection is open", func() bool { return command.run.server.ConnectionCount() == 1 })
	refused := dial()
	refused.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := refused.Read(make([]byte, 1)); err == nil {
		t.Fatal("the second connection was answered")
	} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatal("the second connection was not refused")
	}

	refusedLine := func() string {
		for _, line := range strings.Split(logBuffer.String(), "\n") {
			if strings.HasPrefix(line, "extender connections: refused") {
				return line
			}
		}
		return ""
	}
	await("the refusal is logged", func() bool { return refusedLine() != "" })
	const expectedLine = "extender connections: refused 1 by source, 0 by total, 0 at accept, 0 by proxy source, " +
		"0 by proxy total, 0 by measurement subnet since the last line; 1 open, 0 proxied"
	if line := refusedLine(); line != expectedLine {
		t.Fatalf("logged %q, expected %q", line, expectedLine)
	}

	held.Close()
	await("no connection is open", func() bool { return command.run.server.ConnectionCount() == 0 })
}

// The command logs a forward it could not dial by the whitelist entry that let
// it through, and not a connection that ended in its handshake or a refused
// destination. Root cause: every failure had a line, so the ones an operator can
// act on were among those any scanner makes, and this one had the name the client
// chose.
func TestExtenderCommandLogsAFailedDialByItsWhitelistEntry(t *testing.T) {
	logBuffer := captureTestExtenderLog(t)
	operator := newTestExtenderOperator(t)
	command := startTestCamouflageCommand(t, operator, func(options *extenderOptions) {
		options.configureServer = func(settings *extender.ExtenderSettings) {
			// the system's dialer with a resolver that reaches no server, so the
			// error is one the command would see
			settings.DialContext = (&net.Dialer{Resolver: &net.Resolver{
				PreferGo: true,
				Dial: func(context.Context, string, string) (net.Conn, error) {
					return nil, errors.New("this test has no resolver")
				},
			}}).DialContext
		}
	})
	await := func(what string, done func() bool) {
		t.Helper()
		for endTime := time.Now().Add(10 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
			if endTime.Before(time.Now()) {
				t.Fatalf("%s: no after 10 s", what)
			}
		}
	}
	// a connection the extender answered stays open for the test, since a client
	// that leaves ends the dial for it
	forward := func(host string) error {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		t.Cleanup(cancel)
		conn, _, err := connect.DialExtender(ctx, connect.DefaultConnectSettings(), &connect.ExtenderConfig{
			Profile: connect.ExtenderProfile{ConnectMode: connect.ExtenderConnectModeTcpTls, Port: command.tcpPort},
			Ip:      netip.MustParseAddr("127.0.0.1"),
		}, &connect.ExtenderDial{DestinationHost: host, DestinationPort: 443})
		if conn != nil {
			t.Cleanup(func() { conn.Close() })
		}
		return err
	}

	scanner, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(command.tcpPort)))
	if err != nil {
		t.Fatal(err)
	}
	await("the scanner's connection is open", func() bool { return command.run.server.ConnectionCount() == 1 })
	scanner.Close()
	await("the scanner's connection has ended", func() bool { return command.run.server.ConnectionCount() == 0 })
	var refusedErr *connect.ExtenderRefusedError
	if err := forward("blocked.example"); !errors.As(err, &refusedErr) {
		t.Fatalf("the destination no entry allows got %v, expected a refusal", err)
	}
	// answered before the dial (A7), so it is only the log that tells of the failure
	if err := forward("chosen-by-the-client." + testExtenderApiHost); err != nil {
		t.Fatal(err)
	}

	failureLines := func() []string {
		lines := []string{}
		for _, line := range strings.Split(logBuffer.String(), "\n") {
			if strings.HasSuffix(line, " since the last line") {
				lines = append(lines, line)
			}
		}
		return lines
	}
	const expectedPrefix = "extender forward dial: dial tcp4: lookup *." + testExtenderApiHost
	const expectedSuffix = ": this test has no resolver, 1 since the last line"
	await("the failed dial is logged", func() bool {
		for _, line := range failureLines() {
			if strings.HasPrefix(line, "extender forward dial: ") {
				return true
			}
		}
		return false
	})
	if lines := failureLines(); len(lines) != 1 || !strings.HasPrefix(lines[0], expectedPrefix) ||
		!strings.HasSuffix(lines[0], expectedSuffix) {
		t.Fatalf("logged %q, expected one line %q", lines, expectedPrefix+" ..."+expectedSuffix)
	}
	if logs := logBuffer.String(); strings.Contains(logs, "chosen-by-the-client") {
		t.Fatalf("the log has the name the client chose:\n%s", logs)
	}
}
