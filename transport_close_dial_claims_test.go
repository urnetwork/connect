package connect

import (
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A carrier that closes while its dial waits on a platform that went silent
// gives its dial's memory back to the owner's connect ledger, and its claim on
// the owner's carrier budget, as it ends: the h1 dial in its tls handshake, in
// its upgrade and in the first-frame auth's echo, and the h3 dial in its quic
// handshake.
func TestClosedTransportGivesItsSilentDialsClaimsBack(t *testing.T) {
	for _, c := range []struct {
		name       string
		scheme     string
		targetMode TransportMode
		// the platform answers the upgrade, and the auth is the first frame
		frameAuth bool
	}{
		{name: "h1 tls handshake", scheme: "wss", targetMode: TransportModeH1},
		{name: "h1 upgrade", scheme: "ws", targetMode: TransportModeH1},
		{name: "h1 auth echo", scheme: "ws", targetMode: TransportModeH1, frameAuth: true},
		{name: "h3 handshake", scheme: "wss", targetMode: TransportModeH3},
	} {
		t.Run(c.name, func(t *testing.T) {
			// takes what is sent and answers nothing
			reached := make(chan struct{}, 1)
			note := func() {
				select {
				case reached <- struct{}{}:
				default:
				}
			}
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			accept := func() {
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					defer conn.Close()
					if _, err := conn.Read(make([]byte, 1)); err == nil {
						note()
					}
				}
			}
			if c.frameAuth {
				server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer ws.Close()
					if _, _, err := ws.ReadMessage(); err != nil {
						return
					}
					note()
					// until the carrier leaves
					ws.ReadMessage()
				})}
				defer server.Close()
				go server.Serve(listener)
			} else {
				go accept()
			}
			packetConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer packetConn.Close()
			go func() {
				buffer := make([]byte, 2048)
				for {
					if _, _, err := packetConn.ReadFrom(buffer); err != nil {
						return
					}
					note()
				}
			}()

			settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(mib(20))
			settings.EnableH1Plus = false
			settings.V2H1Auth = !c.frameAuth
			settings.H3Port = packetConn.LocalAddr().(*net.UDPAddr).Port
			ledger := NewTransferMemoryBudget(mib(1))
			settings.DialMemoryBudget = ledger
			transport := NewPlatformTransportWithTargetMode(
				t.Context(),
				NewClientStrategyWithDefaults(t.Context()),
				NewRouteManager(t.Context(), "test"),
				c.scheme+"://"+listener.Addr().String(),
				&ClientAuth{ByJwt: "testing", InstanceId: NewId(), AppVersion: "testing"},
				c.targetMode,
				settings,
			)
			t.Cleanup(transport.Close)
			select {
			case <-reached:
			case <-time.After(30 * time.Second):
				t.Fatal("the carrier did not dial the platform")
			}
			held := func() ByteCount {
				return ledger.HeldByteCount() + settings.PlatformTransportBudget.Stats().UsedByteCount
			}
			if held() <= 0 {
				t.Fatalf("the dial holds %d in the connect ledger and %d in the carrier budget",
					ledger.HeldByteCount(), settings.PlatformTransportBudget.Stats().UsedByteCount)
			}

			closeTime := time.Now()
			transport.Close()
			if !waitForCondition(2*time.Second, func() bool { return held() == 0 }) {
				t.Errorf("CLOSED_CARRIER_HELD: 2 s after the close the connect ledger holds %d and the carrier budget %d",
					ledger.HeldByteCount(), settings.PlatformTransportBudget.Stats().UsedByteCount)
				if waitForCondition(60*time.Second, func() bool { return held() == 0 }) {
					t.Logf("the claims went back %s after the close", time.Since(closeTime).Round(time.Millisecond))
				}
			}
		})
	}
}
