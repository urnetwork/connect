// A session to a peer that came online a moment ago, on in-memory routes and
// virtual time: the platform grants the contract before it holds the peer's key.
package connect

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// The platform's answers for the peer's keys: none until the peer published
// them, publishedAfter the start, and an error for each of the first reads that
// fail. Safe for concurrent use.
type latePeerKeyPlatform struct {
	publicKey      ed25519.PublicKey
	start          time.Time
	publishedAfter time.Duration
	failingReads   int64

	keyReads     atomic.Int64
	listingReads atomic.Int64
}

func (self *latePeerKeyPlatform) key() ed25519.PublicKey {
	if time.Since(self.start) < self.publishedAfter {
		return nil
	}
	return self.publicKey
}

func wireTestClientKey(side int) ed25519.PublicKey {
	return ed25519.NewKeyFromSeed(bytes.Repeat([]byte{byte(31 + side)}, ed25519.SeedSize)).Public().(ed25519.PublicKey)
}

// A client's first send to the peer establishes the session within the time the
// caller gave it, also when the peer proves its identity before the platform
// answers for its key: the contract the send rides carries no key, and the first
// read of the key finds none or fails. The peer's next proof has the key read
// again, where the session used to wait out its establishment timeout.
func TestSessionEstablishesOnceThePeerKeyIsPublished(t *testing.T) {
	for _, c := range []struct {
		name           string
		publishedAfter time.Duration
		failingReads   int64
		listing        bool
		maxKeyReads    int64
	}{
		{name: "published at once", maxKeyReads: 1},
		{name: "published 1 s later", publishedAfter: time.Second, maxKeyReads: 2},
		{name: "published 10 s later", publishedAfter: 10 * time.Second, maxKeyReads: 4},
		{name: "published at once, the first read fails", failingReads: 1, maxKeyReads: 2},
		{name: "published 1 s later, with the listing", publishedAfter: time.Second, listing: true, maxKeyReads: 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ids := [2]Id{NewId(), NewId()}
				platform := &latePeerKeyPlatform{publicKey: wireTestClientKey(1), start: time.Now(), publishedAfter: c.publishedAfter, failingReads: c.failingReads}
				secretKey := func(side int) []byte {
					return bytes.Repeat([]byte{byte(81 + side)}, 32)
				}
				contractSettings := func(settings *ContractManagerSettings) {
					settings.NetworkEventTimeEnableContracts = time.Unix(1, 0)
					settings.NetworkEventTimeChangeHmac = time.Unix(1, 0)
				}
				signSettings := DefaultContractManagerSettings()
				contractSettings(signSettings)
				// what the platform seals into a contract to ids[1-side]
				contractKey := [2]func(Id) []byte{
					// minted before the peer's key was stored
					func(Id) []byte { return nil },
					func(Id) []byte { return wireTestClientKey(0) },
				}
				var oob [2]OutOfBandControl
				for side := range 2 {
					oob[side] = &grantingClientOob{
						sourceId:            ids[side],
						settings:            signSettings,
						destSecretKey:       func(Id) ([]byte, bool) { return secretKey(1 - side), true },
						destClientPublicKey: contractKey[side],
					}
				}
				p := newKeptBacklogWirePair(t, ids, oob, func(side int, settings *ClientSettings) {
					contractSettings(settings.ContractManagerSettings)
					settings.EncryptionSettings.IdentityProofResendInterval = DefaultEncryptionSettings().IdentityProofResendInterval
					if side != 0 {
						return
					}
					settings.EncryptionSettings.NewPeerClientPublicKeyFetcher = func(Id) func(context.Context) ([]byte, error) {
						return func(context.Context) ([]byte, error) {
							if platform.keyReads.Add(1) <= platform.failingReads {
								return nil, errors.New("key read failed")
							}
							return platform.key(), nil
						}
					}
					if c.listing {
						settings.EncryptionSettings.NewPeerClientKeyListingFetcher = func(Id) func(context.Context) (*PeerClientKeyListing, error) {
							return func(context.Context) (*PeerClientKeyListing, error) {
								platform.listingReads.Add(1)
								return &PeerClientKeyListing{PublicKey: platform.key()}, nil
							}
						}
					}
				})
				defer p.close()
				for side, client := range p.clients {
					client.ContractManager().LoadProvideSecretKeys(map[protocol.ProvideMode][]byte{protocol.ProvideMode_Network: secretKey(side)})
					client.ContractManager().SetProvideModes(map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true})
				}

				frame := requiredGateFrame(t, "first")
				ok, err := p.clients[0].SendWithTimeoutDetailed(frame, ids[1], func(error) {}, 15*time.Second)
				if !ok || err != nil {
					MessagePoolReturn(frame.MessageBytes)
					t.Fatalf("the first send was refused after %s and %d key reads: %v", time.Since(platform.start), platform.keyReads.Load(), err)
				}
				p.await("the first message", func() bool { return len(p.deliveries(1)) == 1 })
				// the one read more is the check of the key against itself, once it is set
				if reads := platform.keyReads.Load(); c.maxKeyReads+1 < reads {
					t.Errorf("%d reads of the key, want at most %d", reads, c.maxKeyReads+1)
				}
				if c.listing && platform.listingReads.Load() == 0 {
					t.Error("the listing was never read")
				}
				t.Logf("established after %s, with %d reads of the key and %d of the listing", time.Since(platform.start), platform.keyReads.Load(), platform.listingReads.Load())
			})
		})
	}
}
