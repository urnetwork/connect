package main

import (
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/extender"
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
