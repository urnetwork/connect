//go:build js

package connect

// C4's browser WebSocket carrier on js (transport_carrier_ws_auth.go; sidecar DESIGN §18.8's carrier row; owner
// decision 794; HARN-M13-02), templated on sdk's device_rpc_platform_js.go: each connection is the browser's own
// WebSocket, which owns its TLS, its name lookup and its upgrade, so a page Worker reaches the platform with no socket of
// its own. A connection is an H1MessageConn as gorilla's is:
//
//	messages   each binary message arrives whole, in order, and waits in a queue its reader takes from; a message past
//	           the read limit, or one that would take the queue past ReceiveQueueByteCount, ends the connection, since a
//	           browser holds back nothing it receives; a text message ends it too, since the platform sends none
//	deadlines  a read waits for the next message, the connection's end or its deadline, and a read past its deadline
//	           ends the connection, as a socket's timeout leaves gorilla's; a write waits while the browser holds more
//	           than SendBufferByteCount unsent, looking again each SendBufferPollInterval, until its deadline, which
//	           ends the connection the same way
//	close      the platform's close reaches the reader as gorilla's *websocket.CloseError, with its code and reason,
//	           after every message that came before it, so an authorization or client limit close reads as on a socket;
//	           a local Close ends the socket, drops what waits, and releases the browser's callbacks
//	pings      a browser sends no protocol ping, and the transport's pings are empty binary messages, sent as any other
//
// Every callback the browser runs only queues and signals, so none blocks the event loop the connection's own reads and
// writes wait on. A connection is safe for concurrent use by its one reader, its one writer and any closer.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"syscall/js"
	"time"

	"github.com/gorilla/websocket"
)

var (
	// The global scope has no WebSocket.
	errBrowserWebSocketUnavailable = errors.New("the browser has no websocket")
	// The browser refused the socket, or reported an error on it.
	errBrowserWebSocketFailed = errors.New("the browser's websocket failed")
	// The platform sent a text message.
	errBrowserWebSocketText = errors.New("the browser's websocket received a text message")
	// More received bytes would wait than ReceiveQueueByteCount allows.
	errBrowserWebSocketQueueFull = errors.New("the browser's websocket received more than its queue holds")
	// The carrier writes binary messages alone.
	errBrowserWebSocketWriteType = errors.New("the browser's websocket writes binary messages alone")
)

// The close code of a local Close: RFC 6455's normal closure.
const browserWebSocketNormalClosure = 1000

// C4's carrier over the browser's WebSocket, with settings' limits, which nil takes as
// DefaultWebSocketCarrierSettings'. The settings are copied.
func NewBrowserWebSocketCarrier(settings *WebSocketCarrierSettings) WebSocketCarrier {
	if settings == nil {
		settings = DefaultWebSocketCarrierSettings()
	}
	copied := *settings
	return &browserWebSocketCarrier{settings: &copied}
}

// See NewBrowserWebSocketCarrier. Safe for concurrent use.
type browserWebSocketCarrier struct {
	settings *WebSocketCarrierSettings
}

// See WebSocketCarrier: the browser opens url, within OpenTimeout and ctx; a socket that does not open is closed.
func (self *browserWebSocketCarrier) DialWebSocket(ctx context.Context, url string) (H1MessageConn, error) {
	if err := checkWebSocketCarrierUrl(url); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := newBrowserWebSocketConn(url, self.settings)
	if err != nil {
		return nil, err
	}
	var timeout <-chan time.Time
	if 0 < self.settings.OpenTimeout {
		timer := time.NewTimer(self.settings.OpenTimeout)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case err := <-conn.opened:
		if err != nil {
			conn.Close()
			return nil, err
		}
		return conn, nil
	case <-ctx.Done():
		conn.Close()
		return nil, ctx.Err()
	case <-timeout:
		conn.Close()
		return nil, fmt.Errorf("the browser's websocket did not open in time: %w", os.ErrDeadlineExceeded)
	}
}

// One browser WebSocket as an H1MessageConn (see the file header).
type browserWebSocketConn struct {
	settings *WebSocketCarrierSettings
	socket   js.Value

	// the open's outcome, once: nil when the socket opened, else why it did not
	opened   chan error
	openOnce sync.Once
	// signaled, never closed, when a message is queued, the connection ends or the read deadline moves
	readSignal chan struct{}
	// closed once the connection ends
	done chan struct{}

	openFunc    js.Func
	messageFunc js.Func
	errorFunc   js.Func
	closeFunc   js.Func

	stateLock sync.Mutex
	// received messages not yet read, in order, and their bytes
	messages        [][]byte
	queuedByteCount int64
	// non-positive reads any size
	readLimit     int64
	readDeadline  time.Time
	writeDeadline time.Time
	// why the connection ended, nil while it runs; a platform's close keeps the messages before it readable
	err error
}

// Asks the browser to open url and listens for the socket's events.
func newBrowserWebSocketConn(url string, settings *WebSocketCarrierSettings) (conn *browserWebSocketConn, err error) {
	webSocketClass := js.Global().Get("WebSocket")
	if webSocketClass.Type() != js.TypeFunction {
		return nil, errBrowserWebSocketUnavailable
	}
	socket, err := func() (socket js.Value, err error) {
		defer func() {
			// the constructor throws on a url or a port the browser refuses
			if r := recover(); r != nil {
				err = fmt.Errorf("%w: %v", errBrowserWebSocketFailed, r)
			}
		}()
		return webSocketClass.New(url), nil
	}()
	if err != nil {
		return nil, err
	}
	socket.Set("binaryType", "arraybuffer")
	self := &browserWebSocketConn{
		settings:   settings,
		socket:     socket,
		opened:     make(chan error, 1),
		readSignal: make(chan struct{}, 1),
		done:       make(chan struct{}),
	}
	self.openFunc = js.FuncOf(func(this js.Value, args []js.Value) any {
		self.openOnce.Do(func() {
			self.opened <- nil
		})
		return nil
	})
	self.messageFunc = js.FuncOf(func(this js.Value, args []js.Value) any {
		if 0 < len(args) {
			self.receive(args[0].Get("data"))
		}
		return nil
	})
	self.errorFunc = js.FuncOf(func(this js.Value, args []js.Value) any {
		// a browser says nothing of an error's cause; the close that follows carries its code, 1006
		self.end(errBrowserWebSocketFailed)
		return nil
	})
	self.closeFunc = js.FuncOf(func(this js.Value, args []js.Value) any {
		closeErr := &websocket.CloseError{Code: websocket.CloseAbnormalClosure}
		if 0 < len(args) {
			if code := args[0].Get("code"); code.Type() == js.TypeNumber {
				closeErr.Code = code.Int()
			}
			if reason := args[0].Get("reason"); reason.Type() == js.TypeString {
				closeErr.Text = reason.String()
			}
		}
		self.end(closeErr)
		return nil
	})
	socket.Call("addEventListener", "open", self.openFunc)
	socket.Call("addEventListener", "message", self.messageFunc)
	socket.Call("addEventListener", "error", self.errorFunc)
	socket.Call("addEventListener", "close", self.closeFunc)
	return self, nil
}

// Queues one received message, or ends the connection where the message breaks a limit. Runs in the browser's
// callback, so it never blocks.
func (self *browserWebSocketConn) receive(data js.Value) {
	if data.Type() == js.TypeString {
		self.end(errBrowserWebSocketText)
		return
	}
	array := js.Global().Get("Uint8Array").New(data)
	byteCount := int64(array.Get("length").Int())
	err := func() error {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.err != nil {
			// ended: nothing more is read
			return nil
		}
		if 0 < self.readLimit && self.readLimit < byteCount {
			return websocket.ErrReadLimit
		}
		if queueByteCount := int64(self.settings.ReceiveQueueByteCount); 0 < queueByteCount && queueByteCount < self.queuedByteCount+byteCount {
			return errBrowserWebSocketQueueFull
		}
		message := make([]byte, byteCount)
		js.CopyBytesToGo(message, array)
		self.messages = append(self.messages, message)
		self.queuedByteCount += byteCount
		return nil
	}()
	if err != nil {
		self.end(err)
		return
	}
	self.signalRead()
}

// Wakes the reader, if it waits, without blocking.
func (self *browserWebSocketConn) signalRead() {
	select {
	case self.readSignal <- struct{}{}:
	default:
	}
}

// Ends the connection with err, once: a platform's close or a browser's error keeps the messages that came before it
// readable, and every other end drops them. Closes the socket and releases the callbacks, which no event reaches after,
// and only then fails an open still waiting and wakes the reader and writer, so whoever sees the end finds the socket
// already closed.
func (self *browserWebSocketConn) end(err error) {
	first := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.err != nil {
			return false
		}
		self.err = err
		var closeErr *websocket.CloseError
		if !errors.As(err, &closeErr) && !errors.Is(err, errBrowserWebSocketFailed) {
			self.messages = nil
			self.queuedByteCount = 0
		}
		return true
	}()
	if !first {
		return
	}
	defer func() {
		self.openOnce.Do(func() {
			self.opened <- err
		})
		close(self.done)
		self.signalRead()
	}()
	func() {
		defer func() {
			// a socket the browser already closed throws nothing, but nothing here may panic
			recover()
		}()
		self.socket.Call("close", browserWebSocketNormalClosure)
	}()
	for _, listener := range []struct {
		event    string
		callback js.Func
	}{
		{event: "open", callback: self.openFunc},
		{event: "message", callback: self.messageFunc},
		{event: "error", callback: self.errorFunc},
		{event: "close", callback: self.closeFunc},
	} {
		self.socket.Call("removeEventListener", listener.event, listener.callback)
		// a callback may release itself while it runs (syscall/js), as end does from the browser's events
		listener.callback.Release()
	}
}

// The next message, waiting for it, the end or the read deadline.
func (self *browserWebSocketConn) next() ([]byte, error) {
	for {
		message, ok, deadline, err := func() ([]byte, bool, time.Time, error) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if 0 < len(self.messages) {
				message := self.messages[0]
				self.messages[0] = nil
				self.messages = self.messages[1:]
				self.queuedByteCount -= int64(len(message))
				return message, true, time.Time{}, nil
			}
			return nil, false, self.readDeadline, self.err
		}()
		if ok {
			return message, nil
		}
		if err != nil {
			return nil, err
		}
		var timeout <-chan time.Time
		var timer *time.Timer
		if !deadline.IsZero() {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				err := fmt.Errorf("the browser's websocket read past its deadline: %w", os.ErrDeadlineExceeded)
				self.end(err)
				return nil, err
			}
			timer = time.NewTimer(remaining)
			timeout = timer.C
		}
		select {
		case <-self.readSignal:
		case <-timeout:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// See H1MessageConn: the next message whole, as gorilla's NextReader reads it.
func (self *browserWebSocketConn) NextReader() (int, io.Reader, error) {
	message, err := self.next()
	if err != nil {
		return 0, nil, err
	}
	return websocket.BinaryMessage, bytes.NewReader(message), nil
}

// See H1MessageConn.
func (self *browserWebSocketConn) ReadMessage() (int, []byte, error) {
	message, err := self.next()
	if err != nil {
		return 0, nil, err
	}
	return websocket.BinaryMessage, message, nil
}

// See H1MessageConn: sends one binary message, first waiting while the browser holds more than SendBufferByteCount
// unsent, until the write deadline.
func (self *browserWebSocketConn) WriteMessage(messageType int, data []byte) error {
	if messageType != websocket.BinaryMessage {
		return errBrowserWebSocketWriteType
	}
	for {
		deadline, err := func() (time.Time, error) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.writeDeadline, self.err
		}()
		if err != nil {
			return err
		}
		bound := int64(self.settings.SendBufferByteCount)
		interval := self.settings.SendBufferPollInterval
		if bound <= 0 || interval <= 0 || int64(self.socket.Get("bufferedAmount").Int()) <= bound {
			break
		}
		wait := interval
		if !deadline.IsZero() {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				err := fmt.Errorf("the browser's websocket held its writes past their deadline: %w", os.ErrDeadlineExceeded)
				self.end(err)
				return err
			}
			wait = min(wait, remaining)
		}
		select {
		case <-self.done:
		case <-time.After(wait):
		}
	}
	array := js.Global().Get("Uint8Array").New(len(data))
	js.CopyBytesToJS(array, data)
	sendErr := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("%w: %v", errBrowserWebSocketFailed, r)
			}
		}()
		self.socket.Call("send", array)
		return nil
	}()
	if sendErr != nil {
		self.end(sendErr)
		return sendErr
	}
	return nil
}

// See H1MessageConn: a received message larger than limit ends the connection; non-positive reads any size.
func (self *browserWebSocketConn) SetReadLimit(limit int64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.readLimit = limit
}

// See H1MessageConn; the zero time waits with no bound.
func (self *browserWebSocketConn) SetReadDeadline(deadline time.Time) error {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.readDeadline = deadline
	}()
	self.signalRead()
	return nil
}

// See H1MessageConn; the zero time waits with no bound.
func (self *browserWebSocketConn) SetWriteDeadline(deadline time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.writeDeadline = deadline
	return nil
}

// Nil: the browser's socket is no net.Conn of this process, so nothing reads its TLS state or batches its writes.
func (self *browserWebSocketConn) UnderlyingConn() net.Conn {
	return nil
}

// See H1MessageConn: ends the socket with a normal closure; reads and writes after answer net.ErrClosed.
func (self *browserWebSocketConn) Close() error {
	self.end(fmt.Errorf("the browser's websocket was closed: %w", net.ErrClosed))
	return nil
}
