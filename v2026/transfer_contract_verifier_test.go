package connect

// The provider's check of each contract it receives (ContractManager.Verify)
// with the provide mode's keyed MAC, reused by every check.

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A client whose contract manager provides on the network mode under
// provideSecretKey.
func newTestContractVerifierClient(t *testing.T, provideSecretKey []byte) *Client {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultClientSettings()
	settings.SkipClientKeyPublication = true
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	t.Cleanup(func() {
		cancel()
		join, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := client.CloseAndWait(join); err != nil {
			t.Error(err)
		}
	})
	manager := client.ContractManager()
	func() {
		manager.mutex.Lock()
		defer manager.mutex.Unlock()
		manager.provideModes[protocol.ProvideMode_Network] = true
		manager.provideSecretKeys[protocol.ProvideMode_Network] = provideSecretKey
	}()
	return client
}

// A provider checks every contract it receives on the receive sequence's
// goroutine. Each check keyed an HMAC of its own (hmac.New: 224 B, and two
// SHA-256 states of 256 B) and built its tag (32 B): 512 B in 6 allocations a
// contract. With the provide mode's keyed MAC reused, a check, of a genuine
// tag and of a refused one, allocates nothing. Counted in a process of its own
// (allocationsInFreshProcess).
func TestContractManagerVerifyAllocatesNothing(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	provideSecretKey := bytes.Repeat([]byte{0x5e}, 32)
	client := newTestContractVerifierClient(t, provideSecretKey)
	manager := client.ContractManager()
	storedContractBytes := newTestStoredContractBytes(t, client.ClientId(), 1024)
	storedContractHmac := SignStoredContract(manager.settings, provideSecretKey, storedContractBytes)
	refusedHmac := bytes.Clone(storedContractHmac)
	refusedHmac[0] ^= 0xff
	verify := func() {
		if !manager.Verify(storedContractHmac, storedContractBytes, protocol.ProvideMode_Network) {
			t.Fatal("the contract did not verify")
		}
		if manager.Verify(refusedHmac, storedContractBytes, protocol.ProvideMode_Network) {
			t.Fatal("a wrong tag verified")
		}
	}
	// the provide mode's first contract keys its MAC
	verify()
	if allocations := testing.AllocsPerRun(1000, verify); allocations != 0 {
		t.Fatalf("a contract check allocates %g times, want none", allocations)
	}
}

// A provide mode whose secret changes checks the next contract under the new
// secret: the old secret's tags are refused and the new one's verify, also
// when the key's bytes change in place.
func TestContractManagerVerifyFollowsAChangedKey(t *testing.T) {
	firstSecretKey := bytes.Repeat([]byte{0x61}, 32)
	client := newTestContractVerifierClient(t, bytes.Clone(firstSecretKey))
	manager := client.ContractManager()
	storedContractBytes := newTestStoredContractBytes(t, client.ClientId(), 1024)
	tag := func(provideSecretKey []byte) []byte {
		return SignStoredContract(manager.settings, provideSecretKey, storedContractBytes)
	}
	verify := func(storedContractHmac []byte) bool {
		return manager.Verify(storedContractHmac, storedContractBytes, protocol.ProvideMode_Network)
	}
	AssertEqual(t, true, verify(tag(firstSecretKey)))

	secondSecretKey := bytes.Repeat([]byte{0x62}, 32)
	manager.LoadProvideSecretKeys(map[protocol.ProvideMode][]byte{
		protocol.ProvideMode_Network: bytes.Clone(secondSecretKey),
	})
	AssertEqual(t, false, verify(tag(firstSecretKey)))
	AssertEqual(t, true, verify(tag(secondSecretKey)))

	thirdSecretKey := bytes.Repeat([]byte{0x63}, 32)
	func() {
		manager.mutex.Lock()
		defer manager.mutex.Unlock()
		copy(manager.provideSecretKeys[protocol.ProvideMode_Network], thirdSecretKey)
	}()
	AssertEqual(t, false, verify(tag(secondSecretKey)))
	AssertEqual(t, true, verify(tag(thirdSecretKey)))
}

// Receive sequences check their contracts at once: the provide mode's one
// verifier answers every check, genuine and refused, under the manager's lock
// (the race detector watches it under -race).
func TestContractManagerVerifyConcurrently(t *testing.T) {
	provideSecretKey := bytes.Repeat([]byte{0x64}, 32)
	client := newTestContractVerifierClient(t, provideSecretKey)
	manager := client.ContractManager()
	var waitGroup sync.WaitGroup
	for range 8 {
		storedContractBytes := newTestStoredContractBytes(t, client.ClientId(), 1024)
		storedContractHmac := SignStoredContract(manager.settings, provideSecretKey, storedContractBytes)
		refusedHmac := bytes.Clone(storedContractHmac)
		refusedHmac[0] ^= 0xff
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			for range 256 {
				if !manager.Verify(storedContractHmac, storedContractBytes, protocol.ProvideMode_Network) {
					t.Error("a contract did not verify")
					return
				}
				if manager.Verify(refusedHmac, storedContractBytes, protocol.ProvideMode_Network) {
					t.Error("a wrong tag verified")
					return
				}
			}
		}()
	}
	waitGroup.Wait()
}
