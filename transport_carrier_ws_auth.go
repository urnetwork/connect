package connect

// C4, the browser WebSocket carrier (sidecar DESIGN §4.6's C4 row and §18.8's carrier row; owner decision 794, which
// brought it forward to M13a for ur.io's page Worker; HARN-M13-02): a carrier that opens the platform's H1 WebSocket
// itself, in place of the client strategy's dialers. On js it is the browser's WebSocket (transport_carrier_ws_js.go),
// which ur.io's page Worker installs in its client strategy (ClientStrategySettings.WebSocketCarrier), so every
// platform transport built on that strategy rides it: the page Worker's own client's and each egress window's. Nothing
// else installs one, so every other client dials as it always has: C4 is off by default and changes no native
// transport (X9).
//
//	auth      a browser sets no request header on a WebSocket, so a transport on a carrier authenticates in band: its
//	          first message is the Auth frame with its own client's token, never a cookie, which the platform answers by
//	          echoing it, or by its close control where it refuses the credential, the in-band path connect's transport
//	          has always carried; PlatformTransportSettings.AuthTimeout bounds the exchange, as on that path
//	origin    the browser sends the page's Origin with the upgrade, and the platform admits only the origins its allowlist
//	          names, the key origin among them, before any frame (server's session_admission_origin.go)
//	modes     only H1 rides a carrier: a transport on one offers no H3 mode, which the browser cannot dial, no H1+
//	          upgrade, no transport delay header, which rides header auth alone, and no resident move target, which names
//	          an address a browser cannot dial by; its Auth declares no move version, so the platform never asks one
//	limits    the frame size is the transport's read limit and the idle and auth deadlines its read and auth timeouts,
//	          which a carrier's connection honors as a socket's does; the carrier's own are WebSocketCarrierSettings'

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"
)

// Opens the platform's H1 WebSocket in place of the client strategy's dialers. Implementations are safe for concurrent
// use; each connection they answer has one reader and one writer, which may run concurrently, as H1MessageConn's do.
type WebSocketCarrier interface {
	// Opens one WebSocket to url, the platform's ws or wss url, answering once it is open or failed; ctx bounds the open.
	// The connection sets no request header, and carries binary messages, one Transfer message each; its deadlines
	// bound its reads and writes as a socket's do, and a read past its read limit ends it.
	DialWebSocket(ctx context.Context, url string) (H1MessageConn, error)
}

// A carrier's own limits. The frame size and the idle and auth deadlines are the transport's (see the file header).
type WebSocketCarrierSettings struct {
	// Bounds an open: the browser's HTTP upgrade and its TLS. Non-positive leaves ctx alone to bound it.
	OpenTimeout time.Duration
	// The received bytes that may wait for the transport's reader. A browser delivers every message as it arrives,
	// with no backpressure on its reader, so past this the carrier ends the connection rather than hold more; a
	// reader that keeps up holds a few messages at most. Non-positive takes the read limit alone.
	ReceiveQueueByteCount ByteCount
	// The sent bytes the browser may hold unsent before a write waits for them to drain, as a socket's send buffer
	// holds a writer back. Non-positive never waits.
	SendBufferByteCount ByteCount
	// How often a waiting write looks at the browser's unsent bytes again, since a browser announces no drain.
	SendBufferPollInterval time.Duration
}

// The carrier's defaults: an open within 30 s, the platform transport's 15 s connect and 15 s WebSocket handshake
// bounds together, since the browser runs both; 4 MiB of received messages waiting,
// 256 of the transport's 16 KiB largest, which only a reader that stopped meets; 1 MiB unsent in the browser before a
// write waits, rechecked every 10 ms.
func DefaultWebSocketCarrierSettings() *WebSocketCarrierSettings {
	return &WebSocketCarrierSettings{
		OpenTimeout:            30 * time.Second,
		ReceiveQueueByteCount:  4 * 1024 * 1024,
		SendBufferByteCount:    1024 * 1024,
		SendBufferPollInterval: 10 * time.Millisecond,
	}
}

// A url a carrier opens: a ws or wss url with a host, which a browser opens as given.
var errWebSocketCarrierUrl = errors.New("a websocket carrier opens only a ws or wss url with a host")

// Checks that rawUrl is one a carrier opens.
func checkWebSocketCarrierUrl(rawUrl string) error {
	parsed, err := url.Parse(rawUrl)
	if err != nil {
		return fmt.Errorf("%w: %w", errWebSocketCarrierUrl, err)
	}
	if (parsed.Scheme != "ws" && parsed.Scheme != "wss") || parsed.Host == "" || parsed.User != nil {
		return errWebSocketCarrierUrl
	}
	return nil
}

// The carrier the strategy's platform transports ride, nil for none: ClientStrategySettings.WebSocketCarrier.
func (self *ClientStrategy) WebSocketCarrier() WebSocketCarrier {
	if self == nil {
		return nil
	}
	return self.settings.WebSocketCarrier
}

// Opens the transport's H1 connection over carrier to platformUrl, ctx bounding the open: the carrier sets no header,
// so the caller authenticates in band.
func dialWebSocketCarrier(ctx context.Context, carrier WebSocketCarrier, platformUrl string) (H1MessageConn, error) {
	if err := checkWebSocketCarrierUrl(platformUrl); err != nil {
		return nil, err
	}
	conn, err := carrier.DialWebSocket(ctx, platformUrl)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, errors.New("the websocket carrier opened no connection")
	}
	return conn, nil
}

// Whether the transport authenticates in band: on a carrier always, since a browser sets no header, and otherwise only
// without V2H1Auth, as before.
func (self *PlatformTransport) authInBand(carrier WebSocketCarrier) bool {
	return carrier != nil || !self.settings.V2H1Auth
}

// The move version the transport's Auth declares: none on a carrier, which cannot dial a move's target by address.
func (self *PlatformTransport) authResidentMoveVersion(carrier WebSocketCarrier) uint32 {
	if carrier != nil {
		return 0
	}
	return self.residentMoveVersion()
}
