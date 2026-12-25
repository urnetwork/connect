package connect

// A cached HTTP client owns its live native streams until every admitted
// evaluation has consumed or canceled its response. Retirement drains that
// owner, not a snapshot of whichever connections happen to be idle. A client
// built for one request is the same owner, retired when its call returns.
//
// Each registered socket stamps when it last received data, which is how a
// request tells that its route went silent (net_http_silent_route.go).

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// The zero of the monotonic readings pooled sockets stamp. Fixed at start.
var httpPoolClockBase = time.Now()

// The monotonic time since httpPoolClockBase and the wall clock in unix
// nanoseconds, read together. The monotonic clock stops while a device sleeps
// on some platforms and the wall clock can be set back, so silence is judged
// on both. Inside a test bubble (testing/synctest) time.Now carries no
// monotonic reading, and the first falls back to the bubble's wall clock,
// which can put it below zero: still a consistent reading within the bubble.
func httpPoolClock() (time.Duration, int64) {
	now := time.Now()
	return now.Sub(httpPoolClockBase), now.UnixNano()
}

// Pool state is separate from the dialer so a reusable reset can publish a
// new pool while responses and detached dials still belong to the old one.
type clientHttpPool struct {
	httpClient *http.Client
	// the copy of httpClient's transport that carries its plain http
	// requests without the connection cap (newHttpClientWithLock); its idle
	// connections close with the client's. Nil when there is none.
	plainTransport *http.Transport
	ctx            context.Context
	cancel         context.CancelFunc

	stateLock   sync.Mutex
	activeCount int
	retired     bool
	drained     bool
	conns       map[*clientHttpPoolConn]bool

	findProvidersEvidence                   verifiedHttpEvidence
	verifiedHttpAuthorityEvidenceByEndpoint [verifiedHttpEndpointCount]map[verifiedHttpAuthority]*verifiedHttpEvidence
}

// Allocates once per cached client; request leases require no new allocation.
func newClientHttpPool() *clientHttpPool {
	ctx, cancel := context.WithCancel(context.Background())
	return &clientHttpPool{ctx: ctx, cancel: cancel}
}

// Admission and retirement share the same lock. Existing leases may still
// establish a connection or follow redirects after retirement begins.
func (self *clientHttpPool) acquire() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.retired {
		return false
	}
	self.activeCount++
	return true
}

// A discarded owner's final idle sweep cannot observe asynchronous HTTP/2
// cleanup. Once all response owners finish, its native streams can close.
func (self *clientHttpPool) release() {
	var conns map[*clientHttpPoolConn]bool
	var retired, drained bool
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.activeCount--
		retired = self.retired
		if retired && self.activeCount == 0 {
			self.drained = true
			drained = true
			conns, self.conns = self.conns, nil
		}
	}()
	if retired {
		self.closeRetired(conns, drained)
	}
}

// Marks only this cached client terminal; the containing dialer may reset.
func (self *clientHttpPool) retire() {
	var conns map[*clientHttpPoolConn]bool
	var drained bool
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.retired = true
		if self.activeCount == 0 && !self.drained {
			self.drained = true
			drained = true
			conns, self.conns = self.conns, nil
		}
	}()
	self.closeRetired(conns, drained)
}

// All external cleanup is outside state locks. Closing a stream unregisters
// it, and an alt pool is terminal only after its last response owner finishes.
func (self *clientHttpPool) closeRetired(conns map[*clientHttpPoolConn]bool, drained bool) {
	if drained {
		self.cancel()
	}
	self.httpClient.CloseIdleConnections()
	if self.plainTransport != nil {
		self.plainTransport.CloseIdleConnections()
	}
	for conn := range conns {
		conn.Close()
	}
	if drained {
		if transport, ok := self.httpClient.Transport.(*altQuicBoundedTransport); ok {
			transport.Close()
		}
	}
}

// Installs a one-request owner on a client whose native transport has not
// dialed yet, and returns the end of that request. HTTP/2 forgets a canceled
// or finished stream on its own goroutine, possibly after the call returned,
// and an idle sweep skips a connection that still lists a stream, so the end
// closes every socket the transport dialed, cancels a dial still in flight
// and refuses a later one. A TLS dialer's socket is owned when it registers
// below its TLS layer, as the native and extender dialers do.
func ownOneRequestHttpClient(client *http.Client) func() {
	pool := newClientHttpPool()
	pool.httpClient = client
	if transport, ok := client.Transport.(*http.Transport); ok {
		transport.DialContext = pool.dialContext(transport.DialContext, false)
		transport.DialTLSContext = pool.dialContext(transport.DialTLSContext, true)
	}
	return pool.retire
}

// A value is installed only while dialing, never on the hot request path.
type clientHttpPoolContextKey struct{}

// Keeps the ordinary native transport and top-level *tls.Conn unchanged.
// Detached net/http dials are canceled when the old owner actually drains.
func (self *clientHttpPool) dialContext(dialContext DialContextFunction, secure bool) DialContextFunction {
	if dialContext == nil {
		return nil
	}
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		self.stateLock.Lock()
		drained := self.drained
		self.stateLock.Unlock()
		if drained {
			return nil, errClientDialerRetired
		}
		linkedCtx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(self.ctx, cancel)
		defer stop()
		defer cancel()
		if secure {
			linkedCtx = context.WithValue(linkedCtx, clientHttpPoolContextKey{}, self)
		}
		conn, err := dialContext(linkedCtx, network, address)
		if err != nil {
			return nil, err
		}
		if !secure {
			return self.register(conn)
		}
		self.stateLock.Lock()
		drained = self.drained
		self.stateLock.Unlock()
		if drained {
			conn.Close()
			return nil, errClientDialerRetired
		}
		return conn, nil
	}
}

// Registration precedes handing a raw stream to TLS. A concurrent drain
// either owns it in the set or refuses and closes it before publication.
// The socket is stamped as received now: its connect completed on the route's
// answer, and its handshake's answers stamp it again.
func (self *clientHttpPool) register(conn net.Conn) (net.Conn, error) {
	owned := &clientHttpPoolConn{Conn: conn, pool: self}
	owned.stampReceive()
	admitted := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.drained {
			return false
		}
		if self.conns == nil {
			self.conns = map[*clientHttpPoolConn]bool{}
		}
		self.conns[owned] = true
		return true
	}()
	if !admitted {
		conn.Close()
		return nil, errClientDialerRetired
	}
	return owned, nil
}

// Native TLS constructors call this immediately below the final TLS layer,
// outside any resilient wrapper that needs the concrete underlying TCP socket.
func ownClientHttpPoolConn(ctx context.Context, conn net.Conn) (net.Conn, error) {
	if pool, ok := ctx.Value(clientHttpPoolContextKey{}).(*clientHttpPool); ok {
		return pool.register(conn)
	}
	return conn, nil
}

// The pool's sockets that had received nothing within timeout before the
// reading (monotonic, wall) of httpPoolClock, on either clock, each with the
// stamps it was judged by, so a later look can tell whether it received
// since (clientHttpPoolConnStamp.receivedSince). None for a pool without a
// socket: a request on it dials, and the dial shows the route.
func (self *clientHttpPool) silentConnStamps(monotonic time.Duration, wall int64, timeout time.Duration) []clientHttpPoolConnStamp {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var silentConnStamps []clientHttpPoolConnStamp
	for conn := range self.conns {
		if stamp := conn.stamp(); stamp.silentAt(monotonic, wall, timeout) {
			silentConnStamps = append(silentConnStamps, stamp)
		}
	}
	return silentConnStamps
}

// Closed streams unregister, so a long-lived live pool retains only live
// connections rather than every connection it has ever established.
type clientHttpPoolConn struct {
	net.Conn
	pool *clientHttpPool
	once sync.Once
	err  error
	// When the socket last received data, on httpPoolClock, from its connect
	// on (register). Every transport above reads through Read; data a
	// WriteTo copies out is not stamped, which only ever makes the socket
	// look silent.
	receiveMonotonic atomic.Int64
	receiveWall      atomic.Int64
	// the socket is closed, or a read met its end or an error that is not a
	// deadline's: it carries no answer any more
	ended atomic.Bool
	// the first dial that failed for the GETs that this connection failed as
	// it died (redialDeadConn)
	redialErr atomic.Pointer[error]
}

// Stamps the time data arrived, and notes the socket's end before the
// transport above learns of it.
func (self *clientHttpPoolConn) Read(b []byte) (int, error) {
	n, err := self.Conn.Read(b)
	if 0 < n {
		self.stampReceive()
	}
	if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
		self.ended.Store(true)
	}
	return n, err
}

// Records that the socket received data now.
func (self *clientHttpPoolConn) stampReceive() {
	monotonic, wall := httpPoolClock()
	self.receiveMonotonic.Store(int64(monotonic))
	self.receiveWall.Store(wall)
}

// One reading of the socket's receive stamps.
func (self *clientHttpPoolConn) stamp() clientHttpPoolConnStamp {
	return clientHttpPoolConnStamp{
		conn:             self,
		receiveMonotonic: self.receiveMonotonic.Load(),
		receiveWall:      self.receiveWall.Load(),
	}
}

// One reading of a pooled socket's receive stamps (receiveMonotonic,
// receiveWall).
type clientHttpPoolConnStamp struct {
	conn             *clientHttpPoolConn
	receiveMonotonic int64
	receiveWall      int64
}

// Whether the stamps show nothing received within timeout before the reading
// (monotonic, wall) of httpPoolClock, on either clock: the monotonic clock
// misses a device's sleep, and the wall clock can be set back. Data received
// after the reading counts as received within it. A socket never stamped is
// silent.
func (self clientHttpPoolConnStamp) silentAt(monotonic time.Duration, wall int64, timeout time.Duration) bool {
	if self.receiveWall == 0 {
		return true
	}
	monotonicAge := monotonic - time.Duration(self.receiveMonotonic)
	wallAge := time.Duration(wall - self.receiveWall)
	return timeout <= monotonicAge || timeout <= wallAge
}

// Whether the socket has received data since the stamps were read. Every
// receive rewrites the stamps, so they are compared rather than aged: a
// receive after the wall clock was set back stamps a wall time before the
// reading, and by its age would look as old as the silence it ends.
func (self clientHttpPoolConnStamp) receivedSince() bool {
	return self.conn.receiveMonotonic.Load() != self.receiveMonotonic ||
		self.conn.receiveWall.Load() != self.receiveWall
}

// Deregistration and the underlying close never hold the same lock scope.
func (self *clientHttpPoolConn) Close() error {
	self.once.Do(func() {
		self.ended.Store(true)
		func() {
			self.pool.stateLock.Lock()
			defer self.pool.stateLock.Unlock()
			delete(self.pool.conns, self)
			self.pool.findProvidersEvidence.clearConnection(self)
			for _, endpointEvidence := range self.pool.verifiedHttpAuthorityEvidenceByEndpoint {
				for _, evidence := range endpointEvidence {
					evidence.clearConnection(self)
				}
			}
		}()
		self.err = self.Conn.Close()
	})
	return self.err
}

// Preserve optimized plain TCP uploads without recursing through this wrapper.
func (self *clientHttpPoolConn) ReadFrom(reader io.Reader) (int64, error) {
	return io.Copy(self.Conn, reader)
}

// Preserve the underlying connection's optimized copy-to path when available.
func (self *clientHttpPoolConn) WriteTo(writer io.Writer) (int64, error) {
	return io.Copy(writer, self.Conn)
}
