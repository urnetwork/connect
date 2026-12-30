package connect

// The processed registration's publisher ends once its key is registered and
// a rotation starts the next one (the 2026-12-16 idle goroutine inventory: one
// parked per client for the client's life, 5 on the phone at idle).

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/v2026/protocol"
)

const clientKeyPublisherFrame = "github.com/urnetwork/connect/v2026.(*ClientKeyManager).publishRegisteredClientKey"

// A client that requires processed key registration over an in-process api
// control, in the caller's bubble, and the keys the control registered, in
// order. The control answers nothing while answer is held. The cleanup joins
// the client and the control.
func newClientKeyRegistrationLocalFixture(t *testing.T) (client *Client, registeredKeys func() [][]byte, answer *sync.Mutex) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var stateLock sync.Mutex
	registered := [][]byte{}
	answer = &sync.Mutex{}
	strategy := newMemoryBoundPlatformStrategy(ctx, &memoryBoundPlatformPeers{})
	control := NewApiOutOfBandControlWithLocalControl(ctx, strategy, "synthetic-registration-token", "https://local.invalid", privateLocalControl(func(_ context.Context, _ string, args *ConnectControlArgs) (*ConnectControlResult, error) {
		answer.Lock()
		defer answer.Unlock()
		raw, err := base64.StdEncoding.DecodeString(args.Pack)
		if err != nil {
			t.Error(err)
			return nil, err
		}
		var pack protocol.Pack
		if err := ProtoUnmarshal(raw, &pack); err != nil || len(pack.Frames) != 1 {
			t.Error("invalid registration pack", err)
			return nil, err
		}
		message, err := FromFrame(pack.Frames[0])
		if err != nil {
			t.Error(err)
			return nil, err
		}
		if key, ok := message.(*protocol.ClientKey); ok {
			stateLock.Lock()
			registered = append(registered, bytes.Clone(key.PublicKey))
			stateLock.Unlock()
		}
		return &ConnectControlResult{Pack: ""}, nil
	}))
	settings := closeWaitClientSettings()
	settings.ClientKeyRegistrationRequired = true
	settings.ClientKeySeed = bytes.Repeat([]byte{41}, ed25519.SeedSize)
	client = NewClient(ctx, NewId(), control, settings)
	t.Cleanup(func() {
		cancel()
		if err := client.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
		if err := control.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
		strategy.Close()
	})
	return client, func() [][]byte {
		stateLock.Lock()
		defer stateLock.Unlock()
		return append([][]byte{}, registered...)
	}, answer
}

// Once registered, no publisher waits for a rotation; a rotation registers the
// new key, and its publisher ends too.
func TestClientKeyRegistrationPublisherEndsOnceRegistered(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		client, registered, answer := newClientKeyRegistrationLocalFixture(t)
		manager := client.ClientKeyManager()
		if err := manager.WaitForRegistration(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if count := idleBubbleGoroutinesWaitingIn(clientKeyPublisherFrame); count != 0 {
			t.Errorf("%d key publishers after the registration, want none: %v", count, idleBubbleGoroutineWaitFrames())
		}
		first := manager.PublicKey()

		for _, seed := range []byte{42, 43} {
			func() {
				// the new key cannot be registered yet
				answer.Lock()
				defer answer.Unlock()
				if err := manager.SetSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize)); err != nil {
					t.Fatal(err)
				}
				if manager.Registered() {
					t.Fatal("a rotation kept the old key's readiness")
				}
			}()
			if err := manager.WaitForRegistration(t.Context()); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if count := idleBubbleGoroutinesWaitingIn(clientKeyPublisherFrame); count != 0 {
				t.Errorf("%d key publishers after the rotation's registration, want none: %v", count, idleBubbleGoroutineWaitFrames())
			}
		}
		keys := registered()
		if len(keys) != 3 || !bytes.Equal(keys[0], first) || !bytes.Equal(keys[2], manager.PublicKey()) {
			t.Fatalf("registered %d keys, want the first and each rotation's, in order", len(keys))
		}
	})
}

// A rotation to the key already registered is a new generation: it registers
// again, and a rotation after Close is refused with no publisher started.
func TestClientKeyRegistrationPublisherRestartsForEachGeneration(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		client, registered, _ := newClientKeyRegistrationLocalFixture(t)
		manager := client.ClientKeyManager()
		if err := manager.WaitForRegistration(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		for _, seed := range []byte{44, 41} {
			if err := manager.SetSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize)); err != nil {
				t.Fatal(err)
			}
			if err := manager.WaitForRegistration(t.Context()); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		if keys := registered(); len(keys) != 3 || !bytes.Equal(keys[0], keys[2]) {
			t.Fatalf("registered %d keys, want the first key again after a-b-a", len(keys))
		}

		manager.Close()
		if err := manager.SetSeed(bytes.Repeat([]byte{45}, ed25519.SeedSize)); err == nil {
			t.Fatal("a closed manager accepted a rotation")
		}
		synctest.Wait()
		if count := idleBubbleGoroutinesWaitingIn(clientKeyPublisherFrame); count != 0 {
			t.Errorf("%d key publishers after Close, want none", count)
		}
		if keys := registered(); len(keys) != 3 {
			t.Fatalf("registered %d keys, want no registration after Close", len(keys))
		}
	})
}
