package connect

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A store whose load goes on after its context is done, until it is released.
type heldLoadIdentityStore struct {
	release  chan struct{}
	returned atomic.Bool
}

func (self *heldLoadIdentityStore) StoreWindowClientIdentities(identities []*WindowClientIdentity) {
}

func (self *heldLoadIdentityStore) LoadWindowClientIdentities() []*WindowClientIdentity {
	<-self.release
	self.returned.Store(true)
	return nil
}

type heldLoadIdentityStoreContext struct {
	heldLoadIdentityStore
}

func (self *heldLoadIdentityStoreContext) LoadWindowClientIdentitiesContext(ctx context.Context) []*WindowClientIdentity {
	<-ctx.Done()
	return self.LoadWindowClientIdentities()
}

// Nothing reaches the store once the identities are closed: the close waits for
// a load that takes a context to return, as long as its own context lets it.
func TestWindowIdentityCloseJoinsTheLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		store := &heldLoadIdentityStoreContext{
			heldLoadIdentityStore: heldLoadIdentityStore{release: make(chan struct{})},
		}
		state := newWindowIdentityState(ctx, store)
		cancel()

		boundedCtx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		if err := state.CloseAndWait(boundedCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a close with a deadline returned %v while the load was held, want its deadline", err)
		}

		closed := make(chan error, 1)
		go func() {
			closed <- state.CloseAndWait(context.WithoutCancel(t.Context()))
		}()
		synctest.Wait()
		select {
		case err := <-closed:
			t.Fatalf("the close returned %v before the load did", err)
		default:
		}
		close(store.release)
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
		if !store.returned.Load() {
			t.Fatal("the close returned before the load did")
		}
	})
}

// A load that takes no context cannot be ended, so a close does not wait for
// it. Nor is there a load to wait for without a store.
func TestWindowIdentityCloseLeavesALoadItCannotEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		store := &heldLoadIdentityStore{release: make(chan struct{})}
		defer close(store.release)
		held := newWindowIdentityState(ctx, store)
		none := newWindowIdentityState(ctx, nil)
		cancel()
		for _, state := range []*windowIdentityState{held, none} {
			if err := state.CloseAndWait(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	})
}
