//go:build js

// C4's browser carrier (transport_carrier_ws_js.go) in Node, against a test platform that stands in for the browser's
// WebSocket class: globalThis.WebSocket is replaced by a constructor whose sockets open, take sends and deliver
// messages and closes as a browser's do, each event dispatched from a timer as the event loop dispatches it, and whose
// platform side answers the in-band auth as server's connect handler does. No socket is opened. Run with
// GOOS=js GOARCH=wasm go test -exec tools/go_js_wasm_exec_fetch.sh (or the stock go_js_wasm_exec).
package connect

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall/js"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/urnetwork/connect/protocol"
)

// One socket the test platform's constructor made.
type testBrowserSocket struct {
	platform *testBrowserPlatform
	object   js.Value
	url      string
	// every message the client sent, copied
	sent chan []byte
	// the code of the client's close, once
	closed    chan int
	closeOnce sync.Once

	stateLock sync.Mutex
	listeners map[string][]js.Value
}

// Dispatches an event of eventType to the socket's listeners from a timer, as the event loop does.
func (self *testBrowserSocket) dispatchLater(eventType string, event map[string]any) {
	var callback js.Func
	callback = js.FuncOf(func(this js.Value, args []js.Value) any {
		callback.Release()
		listeners := func() []js.Value {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return slices.Clone(self.listeners[eventType])
		}()
		value := js.ValueOf(event)
		for _, listener := range listeners {
			listener.Invoke(value)
		}
		return nil
	})
	js.Global().Call("setTimeout", callback, 0)
}

// Delivers a binary message to the client, as the platform's send.
func (self *testBrowserSocket) deliver(message []byte) {
	array := js.Global().Get("Uint8Array").New(len(message))
	js.CopyBytesToJS(array, message)
	self.dispatchLater("message", map[string]any{"data": array.Get("buffer")})
}

// Delivers binary messages to the client in one turn of the event loop, closing the answer once all are delivered. Go
// runs its other goroutines while a callback is in the browser, so a reader waiting meanwhile may take one between two:
// a test that wants all of them queued first reads only after the answer closes.
func (self *testBrowserSocket) deliverAtOnce(messages ...[]byte) <-chan struct{} {
	done := make(chan struct{})
	events := []any{}
	for _, message := range messages {
		array := js.Global().Get("Uint8Array").New(len(message))
		js.CopyBytesToJS(array, message)
		events = append(events, map[string]any{"data": array.Get("buffer")})
	}
	var callback js.Func
	callback = js.FuncOf(func(this js.Value, args []js.Value) any {
		callback.Release()
		listeners := func() []js.Value {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return slices.Clone(self.listeners["message"])
		}()
		for _, event := range events {
			value := js.ValueOf(event)
			for _, listener := range listeners {
				listener.Invoke(value)
			}
		}
		close(done)
		return nil
	})
	js.Global().Call("setTimeout", callback, 0)
	return done
}

// Delivers a text message to the client.
func (self *testBrowserSocket) deliverText(message string) {
	self.dispatchLater("message", map[string]any{"data": message})
}

// Makes the socket's bufferedAmount a getter answering unsent, which signals reads at each read, without blocking.
func (self *testBrowserSocket) watchBufferedAmount(t *testing.T, unsent *atomic.Int64, reads chan struct{}) {
	t.Helper()
	getter := js.FuncOf(func(this js.Value, args []js.Value) any {
		select {
		case reads <- struct{}{}:
		default:
		}
		return unsent.Load()
	})
	t.Cleanup(getter.Release)
	descriptor := js.Global().Get("Object").New()
	descriptor.Set("get", getter)
	descriptor.Set("configurable", true)
	js.Global().Get("Object").Call("defineProperty", self.object, "bufferedAmount", descriptor)
}

// Closes from the platform's side with code and reason.
func (self *testBrowserSocket) closeFromPlatform(code int, reason string) {
	self.object.Set("readyState", 3)
	self.dispatchLater("close", map[string]any{"code": code, "reason": reason, "wasClean": true})
}

// What the test platform does with a new socket and with each send.
type testBrowserPlatformBehavior struct {
	// fires error and an abnormal close in place of open
	failOpen bool
	// fires nothing at all
	neverOpen bool
	// echoes the first send, the Auth frame
	echoAuth bool
}

// The constructor installed as globalThis.WebSocket, and every socket it made.
type testBrowserPlatform struct {
	behavior testBrowserPlatformBehavior
	sockets  chan *testBrowserSocket
	// each Auth frame the platform took first on a socket
	auths chan *protocol.Auth
}

// Replaces globalThis.WebSocket with the test platform's constructor until the test ends.
func installTestBrowserPlatform(t *testing.T, behavior testBrowserPlatformBehavior) *testBrowserPlatform {
	t.Helper()
	platform := &testBrowserPlatform{
		behavior: behavior,
		sockets:  make(chan *testBrowserSocket, 16),
		auths:    make(chan *protocol.Auth, 16),
	}
	funcs := []js.Func{}
	constructor := js.FuncOf(func(this js.Value, args []js.Value) any {
		socket := &testBrowserSocket{
			platform:  platform,
			object:    this,
			url:       args[0].String(),
			sent:      make(chan []byte, 64),
			closed:    make(chan int, 1),
			listeners: map[string][]js.Value{},
		}
		addEventListener := js.FuncOf(func(this js.Value, args []js.Value) any {
			socket.stateLock.Lock()
			defer socket.stateLock.Unlock()
			socket.listeners[args[0].String()] = append(socket.listeners[args[0].String()], args[1])
			return nil
		})
		removeEventListener := js.FuncOf(func(this js.Value, args []js.Value) any {
			socket.stateLock.Lock()
			defer socket.stateLock.Unlock()
			eventType := args[0].String()
			socket.listeners[eventType] = slices.DeleteFunc(socket.listeners[eventType], func(listener js.Value) bool {
				return listener.Equal(args[1])
			})
			return nil
		})
		authTaken := false
		send := js.FuncOf(func(this js.Value, args []js.Value) any {
			view := js.Global().Get("Uint8Array").New(args[0].Get("buffer"), args[0].Get("byteOffset"), args[0].Get("byteLength"))
			message := make([]byte, view.Get("length").Int())
			js.CopyBytesToGo(message, view)
			if !authTaken {
				authTaken = true
				if decoded, err := DecodeFrame(message); err == nil {
					if auth, ok := decoded.(*protocol.Auth); ok {
						platform.auths <- auth
					}
				}
				if platform.behavior.echoAuth {
					socket.deliver(message)
				}
				return nil
			}
			select {
			case socket.sent <- message:
			default:
			}
			return nil
		})
		closeSocket := js.FuncOf(func(this js.Value, args []js.Value) any {
			code := 1005
			if 0 < len(args) && args[0].Type() == js.TypeNumber {
				code = args[0].Int()
			}
			socket.closeOnce.Do(func() {
				socket.closed <- code
			})
			this.Set("readyState", 3)
			return nil
		})
		funcs = append(funcs, addEventListener, removeEventListener, send, closeSocket)
		this.Set("addEventListener", addEventListener)
		this.Set("removeEventListener", removeEventListener)
		this.Set("send", send)
		this.Set("close", closeSocket)
		this.Set("readyState", 0)
		this.Set("bufferedAmount", 0)
		this.Set("binaryType", "blob")
		switch {
		case platform.behavior.neverOpen:
		case platform.behavior.failOpen:
			socket.dispatchLater("error", map[string]any{})
			socket.dispatchLater("close", map[string]any{"code": 1006, "reason": "", "wasClean": false})
		default:
			this.Set("readyState", 1)
			socket.dispatchLater("open", map[string]any{})
		}
		platform.sockets <- socket
		return nil
	})
	funcs = append(funcs, constructor)
	global := js.Global()
	original := global.Get("WebSocket")
	global.Set("WebSocket", constructor)
	t.Cleanup(func() {
		global.Set("WebSocket", original)
		for _, f := range funcs {
			f.Release()
		}
	})
	return platform
}

// The next socket the constructor made.
func (self *testBrowserPlatform) nextSocket(t *testing.T) *testBrowserSocket {
	t.Helper()
	select {
	case socket := <-self.sockets:
		return socket
	case <-time.After(10 * time.Second):
		t.Fatal("no socket was made")
		return nil
	}
}

// A connection over the test platform, opened by the carrier with settings.
func openTestBrowserConn(t *testing.T, platform *testBrowserPlatform, settings *WebSocketCarrierSettings) (H1MessageConn, *testBrowserSocket) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := NewBrowserWebSocketCarrier(settings).DialWebSocket(ctx, testCarrierPlatformUrl)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Close()
	})
	return conn, platform.nextSocket(t)
}

// A transport on a strategy with the browser's carrier reaches the test platform at the platform's url, authenticates in
// band with its own token, connects on H1 alone, and carries messages both ways; its close closes the socket normally.
func TestWebSocketCarrierRoundTrip(t *testing.T) {
	platform := installTestBrowserPlatform(t, testBrowserPlatformBehavior{echoAuth: true})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategy := newTestCarrierStrategy(t, ctx, NewBrowserWebSocketCarrier(nil))
	settings := testingPlatformTransportSettings()
	auth := &ClientAuth{ByJwt: "jwt-browser", InstanceId: NewId(), AppVersion: "app-browser", ClientInfo: UnknownClientInfo()}
	routeManager := NewRouteManager(ctx, "carrier-browser")
	transport := NewPlatformTransport(ctx, strategy, routeManager, testCarrierPlatformUrl, auth, settings)
	defer transport.Close()

	socket := platform.nextSocket(t)
	if socket.url != testCarrierPlatformUrl {
		t.Errorf("the browser opened %q", socket.url)
	}
	select {
	case authFrame := <-platform.auths:
		if authFrame.ByJwt != auth.ByJwt || authFrame.AppVersion != auth.AppVersion || authFrame.ResidentMoveVersion != 0 ||
			!slices.Equal(authFrame.InstanceId, auth.InstanceId.Bytes()) {
			t.Errorf("the Auth frame is %+v", authFrame)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the first send was no Auth frame")
	}
	waitTestCarrierConnected(t, transport)
	if modes := transport.orderedModes(); !slices.Equal(modes, []TransportMode{TransportModeH1}) {
		t.Errorf("a carrier's transport offers %v", modes)
	}
	if binaryType := socket.object.Get("binaryType").String(); binaryType != "arraybuffer" {
		t.Errorf("the socket's binaryType is %q", binaryType)
	}

	outbound := h1PlusOwnedTestMessage(0x4f, 64)
	wantOutbound := append([]byte(nil), outbound...)
	writer := routeManager.OpenMultiRouteWriter(DestinationId(NewId()))
	defer routeManager.CloseMultiRouteWriter(writer)
	if accepted, err := writer.WriteDetailed(ctx, outbound, time.Second); !accepted || err != nil {
		MessagePoolReturn(outbound)
		t.Fatalf("the transport took no message: %t %v", accepted, err)
	}
	for {
		select {
		case sent := <-socket.sent:
			if len(sent) == 0 {
				// a ping
				continue
			}
			if !slices.Equal(sent, wantOutbound) {
				t.Errorf("the platform read %x", sent)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the message did not reach the platform")
		}
		break
	}

	inbound := make([]byte, 48)
	for index := range inbound {
		inbound[index] = byte(index)
	}
	reader := routeManager.OpenMultiRouteReader(DestinationId(NewId()))
	defer routeManager.CloseMultiRouteReader(reader)
	socket.deliver(inbound)
	received, err := reader.Read(ctx, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(received, inbound) {
		t.Errorf("the client read %x", received)
	}
	MessagePoolReturn(received)

	closeCtx, closeCancel := context.WithTimeout(ctx, 10*time.Second)
	defer closeCancel()
	if err := transport.CloseAndWait(closeCtx); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-socket.closed:
		if code != browserWebSocketNormalClosure {
			t.Errorf("the socket closed with %d", code)
		}
	default:
		t.Error("the transport's close left the socket open")
	}
}

// A read past its deadline ends the connection with a timeout, and every read after answers the same; the socket is
// closed.
func TestWebSocketCarrierReadDeadlineEndsTheConnection(t *testing.T) {
	platform := installTestBrowserPlatform(t, testBrowserPlatformBehavior{})
	conn, socket := openTestBrowserConn(t, platform, nil)
	if err := conn.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	_, _, err := conn.ReadMessage()
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a read past its deadline answers %v", err)
	}
	if _, _, again := conn.ReadMessage(); !errors.Is(again, os.ErrDeadlineExceeded) {
		t.Errorf("the next read answers %v", again)
	}
	select {
	case <-socket.closed:
	default:
		t.Error("the timed-out connection's socket is open")
	}
}

// A message past the read limit, a queue past ReceiveQueueByteCount and a text message each end the connection.
func TestWebSocketCarrierLimitsEndTheConnection(t *testing.T) {
	platform := installTestBrowserPlatform(t, testBrowserPlatformBehavior{})

	conn, socket := openTestBrowserConn(t, platform, nil)
	conn.SetReadLimit(8)
	socket.deliver(make([]byte, 9))
	if _, _, err := conn.ReadMessage(); !errors.Is(err, websocket.ErrReadLimit) {
		t.Errorf("a message past the read limit answers %v", err)
	}

	settings := DefaultWebSocketCarrierSettings()
	settings.ReceiveQueueByteCount = 16
	conn, socket = openTestBrowserConn(t, platform, settings)
	// both queued before any read: the first fills the queue and the second breaks it
	<-socket.deliverAtOnce(make([]byte, 10), make([]byte, 10))
	if _, _, err := conn.ReadMessage(); !errors.Is(err, errBrowserWebSocketQueueFull) {
		t.Errorf("a full queue answers %v", err)
	}

	conn, socket = openTestBrowserConn(t, platform, nil)
	socket.deliverText("text")
	if _, _, err := conn.ReadMessage(); !errors.Is(err, errBrowserWebSocketText) {
		t.Errorf("a text message answers %v", err)
	}
}

// The platform's close reads as gorilla's close error, after the messages before it, so an authorization close
// reads as one.
func TestWebSocketCarrierCloseReadsAsGorillas(t *testing.T) {
	platform := installTestBrowserPlatform(t, testBrowserPlatformBehavior{})
	conn, socket := openTestBrowserConn(t, platform, nil)
	socket.deliver([]byte("before the close"))
	socket.closeFromPlatform(int(AuthorizationCloseRevoked), "revoked")
	_, message, err := conn.ReadMessage()
	if err != nil || string(message) != "before the close" {
		t.Fatalf("the message before the close: %q %v", message, err)
	}
	_, _, err = conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != int(AuthorizationCloseRevoked) || closeErr.Text != "revoked" {
		t.Fatalf("the close reads as %v", err)
	}
	if cause := authorizationCloseCause(err); cause != AuthorizationCloseRevoked {
		t.Errorf("the close's cause reads as %d", cause)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("after")); !errors.As(err, &closeErr) {
		t.Errorf("a write after the close answers %v", err)
	}
}

// An open fails without a WebSocket, when the constructor throws, when the socket errors before it opens, past
// OpenTimeout and when its ctx ends.
func TestWebSocketCarrierOpenFailures(t *testing.T) {
	global := js.Global()
	original := global.Get("WebSocket")
	defer global.Set("WebSocket", original)

	carrier := NewBrowserWebSocketCarrier(nil)
	global.Set("WebSocket", js.Undefined())
	if _, err := carrier.DialWebSocket(context.Background(), testCarrierPlatformUrl); !errors.Is(err, errBrowserWebSocketUnavailable) {
		t.Errorf("no WebSocket answers %v", err)
	}

	global.Set("WebSocket", global.Get("Function").New("throw new SyntaxError('planted: the url is refused')"))
	if _, err := carrier.DialWebSocket(context.Background(), testCarrierPlatformUrl); !errors.Is(err, errBrowserWebSocketFailed) {
		t.Errorf("a throwing constructor answers %v", err)
	}

	installTestBrowserPlatform(t, testBrowserPlatformBehavior{failOpen: true})
	if _, err := carrier.DialWebSocket(context.Background(), testCarrierPlatformUrl); !errors.Is(err, errBrowserWebSocketFailed) {
		t.Errorf("an error before open answers %v", err)
	}

	platform := installTestBrowserPlatform(t, testBrowserPlatformBehavior{neverOpen: true})
	settings := DefaultWebSocketCarrierSettings()
	settings.OpenTimeout = 20 * time.Millisecond
	if _, err := NewBrowserWebSocketCarrier(settings).DialWebSocket(context.Background(), testCarrierPlatformUrl); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("an open past its timeout answers %v", err)
	}
	if code := <-platform.nextSocket(t).closed; code != browserWebSocketNormalClosure {
		t.Errorf("the socket that never opened closed with %d", code)
	}
	ctx, cancel := context.WithCancel(context.Background())
	opened := make(chan error, 1)
	go func() {
		_, err := carrier.DialWebSocket(ctx, testCarrierPlatformUrl)
		opened <- err
	}()
	platform.nextSocket(t)
	cancel()
	if err := <-opened; !errors.Is(err, context.Canceled) {
		t.Errorf("an open whose ctx ended answers %v", err)
	}

	if _, err := carrier.DialWebSocket(context.Background(), "https://platform.carrier.example"); !errors.Is(err, errWebSocketCarrierUrl) {
		t.Errorf("an https url answers %v", err)
	}
}

// A write waits while the browser holds more than SendBufferByteCount unsent and goes once it drains; one whose
// deadline passes first ends the connection with a timeout.
func TestWebSocketCarrierWriteWaitsForTheBrowserBuffer(t *testing.T) {
	platform := installTestBrowserPlatform(t, testBrowserPlatformBehavior{})
	settings := DefaultWebSocketCarrierSettings()
	settings.SendBufferByteCount = 1024
	settings.SendBufferPollInterval = time.Millisecond
	conn, socket := openTestBrowserConn(t, platform, settings)
	// the first send is the auth's on a transport; here it is the test's own
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("first")); err != nil {
		t.Fatal(err)
	}
	var unsent atomic.Int64
	reads := make(chan struct{}, 1)
	socket.watchBufferedAmount(t, &unsent, reads)
	unsent.Store(4096)
	written := make(chan error, 1)
	go func() {
		written <- conn.WriteMessage(websocket.BinaryMessage, []byte("after the drain"))
	}()
	// the write looked at the browser's buffer, found it full, and looked again after its interval: it waits
	<-reads
	<-reads
	select {
	case err := <-written:
		t.Fatalf("a write went with the browser's buffer full: %v", err)
	case sent := <-socket.sent:
		t.Fatalf("the platform read %q with the browser's buffer full", sent)
	default:
	}
	unsent.Store(0)
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	select {
	case sent := <-socket.sent:
		if string(sent) != "after the drain" {
			t.Errorf("the platform read %q", sent)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the drained write did not reach the platform")
	}

	unsent.Store(4096)
	conn.SetWriteDeadline(time.Now().Add(20 * time.Millisecond))
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("never")); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("a write past its deadline answers %v", err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte("text")); !errors.Is(err, errBrowserWebSocketWriteType) {
		t.Errorf("a text write answers %v", err)
	}
}
