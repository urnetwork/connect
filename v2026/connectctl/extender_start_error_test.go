package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// Closes seen once the text was written. The command's log goes through it.
type testLogSignal struct {
	text string
	once sync.Once
	seen chan struct{}
}

// Implements io.Writer.
func (self *testLogSignal) Write(b []byte) (int, error) {
	if strings.Contains(string(b), self.text) {
		self.once.Do(func() { close(self.seen) })
	}
	return len(b), nil
}

// Root cause: the server releases Listening just before it returns, so the
// command could look for the server's error before it was there, take the start
// for a tcp port that did not bind, and end with "the extender tcp carrier did
// not bind: %!w(<nil>)". Observable: with one port for two udp carriers the
// command always names that port, also when the server's end comes only after
// the command has logged its carriers.
func TestExtenderCommandNamesWhyTheServerRefusedItsPorts(t *testing.T) {
	logSignal := &testLogSignal{text: "extender carriers:", seen: make(chan struct{})}
	outWriter := Out.Writer()
	Out.SetOutput(io.MultiWriter(logSignal, outWriter))
	t.Cleanup(func() { Out.SetOutput(outWriter) })

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	options := &extenderOptions{
		jwt:      "test-jwt",
		apiUrl:   fmt.Sprintf("http://%s:1", testExtenderApiHost),
		stateDir: t.TempDir(),
		tcpPort:  1,
		udpPort:  2,
		dnsPort:  2,
		listen: func(network string, address string) (net.Listener, error) {
			return nil, fmt.Errorf("this test binds nothing")
		},
		listenPacket: func(network string, address string) (net.PacketConn, error) {
			return nil, fmt.Errorf("this test binds nothing")
		},
		dialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			return nil, fmt.Errorf("this test dials nothing")
		},
		packetConnFactory:      testLoopbackPacketConn,
		configureNetworkClient: testHermeticNetworkClient,
	}
	options.onServeEnd = func() {
		select {
		case <-logSignal.seen:
		case <-ctx.Done():
		}
	}
	err := runExtender(ctx, options)
	if ctx.Err() != nil {
		t.Fatal("the command did not log its carriers")
	}
	if err == nil || !strings.Contains(err.Error(), "port 2 lists more than one udp carrier") {
		t.Fatalf("the command ended with %q, expected the port with two udp carriers", fmt.Sprint(err))
	}
}
