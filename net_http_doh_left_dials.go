package connect

// net_http_doh_left_dials.go — the dials of a DoH http client that no request
// waits for any more.
//
// net/http goes on with a dial when the request that started it ends, so that a
// later request finds its connection. A lookup that goes on to another server,
// or has its answer from one, leaves its dial that way, and each dial holds its
// socket, its goroutines and its charge (dohConnReserveByteCount) until it
// connects or times out. The request slots bound the dials that requests wait
// for. Nothing but the cap for each server bounded the others.
//
// HTTP/2 carries all requests to a server on one connection, so few of the left
// dials to a server are enough: the two that started first go on, and any other
// ends as it is left. The first and not the last: where a connect takes longer
// than a request waits, each new dial would end the one before it, and none
// would ever connect. Two and not one: the first may never connect, and the next
// one then serves the lookup that joined the question of the one that ended, or
// that asks again. A dial that a request waits for never ends here, and a request
// that waits for its turn to dial starts when a dial ends.

import (
	"context"
	"net"
	"slices"
	"sync"
)

// How many left dials to one server go on.
const dohLeftDialCount = 2

// The left dials of one http client. The zero value holds none. Safe for
// concurrent use.
type dohLeftDials struct {
	stateLock     sync.Mutex
	lastDialIndex uint64
	// those that go on, by the dialed address, in no order
	addressDials map[string][dohLeftDialCount]*dohLeftDial
}

// One dial, from its start to its end.
type dohLeftDial struct {
	address string
	// in the order the client's dials started
	index  uint64
	cancel context.CancelFunc
	ended  bool
}

type dohRequestContextKey struct{}

// The context of a request, for its dial: net/http takes the request's cancel
// from the dial's context, and leaves its values.
type dohRequestContext struct {
	context.Context
}

func (self *dohRequestContext) Value(key any) any {
	if key == (dohRequestContextKey{}) {
		return self.Context
	}
	return self.Context.Value(key)
}

// dialContext, for an http client whose requests carry their own context to
// their dials (dohRequestContext). The dial of any other request is dialContext's
// alone.
func (self *dohLeftDials) dialContext(dialContext DialContextFunction) DialContextFunction {
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		requestCtx, ok := ctx.Value(dohRequestContextKey{}).(context.Context)
		if !ok {
			return dialContext(ctx, network, address)
		}
		dialCtx, dialCancel := context.WithCancel(ctx)
		defer dialCancel()
		dial := self.start(address, dialCancel)
		defer self.end(dial)
		stop := context.AfterFunc(requestCtx, func() {
			self.leave(dial)
		})
		defer stop()
		return dialContext(dialCtx, network, address)
	}
}

func (self *dohLeftDials) start(address string, cancel context.CancelFunc) *dohLeftDial {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lastDialIndex += 1
	return &dohLeftDial{
		address: address,
		index:   self.lastDialIndex,
		cancel:  cancel,
	}
}

// The dial's request has ended: of the left dials to its server, those that
// started first go on.
func (self *dohLeftDials) leave(dial *dohLeftDial) {
	last := func() *dohLeftDial {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if dial.ended {
			return nil
		}
		if self.addressDials == nil {
			self.addressDials = map[string][dohLeftDialCount]*dohLeftDial{}
		}
		dials := self.addressDials[dial.address]
		last := dial
		for i, other := range dials {
			if other == nil || last.index < other.index {
				dials[i], last = last, other
			}
			if last == nil {
				break
			}
		}
		self.addressDials[dial.address] = dials
		return last
	}()
	if last != nil {
		last.cancel()
	}
}

func (self *dohLeftDials) end(dial *dohLeftDial) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	dial.ended = true
	dials := self.addressDials[dial.address]
	i := slices.Index(dials[:], dial)
	if i < 0 {
		return
	}
	dials[i] = nil
	if dials == ([dohLeftDialCount]*dohLeftDial{}) {
		delete(self.addressDials, dial.address)
	} else {
		self.addressDials[dial.address] = dials
	}
}
