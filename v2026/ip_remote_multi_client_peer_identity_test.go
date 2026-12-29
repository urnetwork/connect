package connect

import (
	"bytes"
	"crypto/ed25519"
	"slices"
	"testing"
)

// A window client with a verified session with peerId for each of publicKeys
// (at most two), all of one mode.
func peerIdentityTestClient(peerId Id, mode PeerIdentityMode, publicKeys ...ed25519.PublicKey) *multiClientChannel {
	sessions := map[sessionKey]*peerEncryptionSession{}
	for i, publicKey := range publicKeys {
		key := sessionKey{peerId: peerId, companion: i%2 == 1}
		sessions[key] = &peerEncryptionSession{
			peerId:              peerId,
			peerClientPublicKey: publicKey,
			establishedEpoch: &tlsHandshakeEpoch{
				peerIdentityVerified: true,
				identityMode:         mode,
			},
		}
	}
	settings := DefaultEncryptionSettings()
	settings.Mode = EncryptionModeRequired
	return &multiClientChannel{client: &Client{
		encryptionSessionManager: &EncryptionSessionManager{
			settings: settings,
			sessions: sessions,
		},
	}}
}

func peerIdentityTestMultiClient(windowTypeClients map[WindowType][]*multiClientChannel) *RemoteUserNatMultiClient {
	multiClient := &RemoteUserNatMultiClient{windows: map[WindowType]*multiClientWindow{}}
	for windowType, clients := range windowTypeClients {
		window := &multiClientWindow{clients: map[Id]*multiClientChannel{}}
		for _, client := range clients {
			window.clients[NewId()] = client
		}
		multiClient.windows[windowType] = window
	}
	return multiClient
}

// Enough reads that a choice left to a map's order shows both answers.
const peerIdentityTestReadCount = 256

// A provider can be in both windows, and more than once in one: a window
// leaves out only its own destinations, and a fixed destination fills both.
// Each window client reads the provider's key listing on its own, so a client
// that sealed before the provider listed its post-quantum key is classical
// beside one that is hybrid. The peer reads classical, at every read: before,
// it read whichever the map of windows or clients yielded first, and the app's
// identity row gained and lost its post-quantum mark at every read.
func TestMultiClientPeerIdentityInTwoWindowsIsTheWeakestAtEveryRead(t *testing.T) {
	peerId := NewId()
	publicKey := bytes.Repeat([]byte{1}, ed25519.PublicKeySize)
	classical := func() *multiClientChannel {
		return peerIdentityTestClient(peerId, PeerIdentityModeClassical, publicKey)
	}
	hybrid := func() *multiClientChannel {
		return peerIdentityTestClient(peerId, PeerIdentityModeHybrid, publicKey)
	}
	cases := []struct {
		name        string
		multiClient *RemoteUserNatMultiClient
	}{
		{name: "hybrid in quality, classical in speed", multiClient: peerIdentityTestMultiClient(map[WindowType][]*multiClientChannel{
			WindowTypeQuality: {hybrid()},
			WindowTypeSpeed:   {classical()},
		})},
		{name: "both in one window", multiClient: peerIdentityTestMultiClient(map[WindowType][]*multiClientChannel{
			WindowTypeQuality: {hybrid(), classical(), hybrid()},
		})},
	}
	for _, c := range cases {
		for i := 0; i < peerIdentityTestReadCount; i += 1 {
			peerIdentities := c.multiClient.PeerIdentities()
			if len(peerIdentities) != 1 || peerIdentities[0].PeerId != peerId {
				t.Fatalf("%s: read %d lists %d peers, want the one peer", c.name, i, len(peerIdentities))
			}
			if mode := peerIdentities[0].IdentityMode; mode != PeerIdentityModeClassical {
				t.Fatalf("%s: read %d answered a %s identity, want classical, the weakest session", c.name, i, mode)
			}
		}
	}
}

// Sessions of equal modes that saw different keys of a peer, as two windows do
// around a peer's new key, give the same one at every read, whether one client
// holds both or two windows do.
func TestMultiClientPeerIdentityOfEqualModesIsTheSameAtEveryRead(t *testing.T) {
	peerId := NewId()
	publicKeyA := ed25519.PublicKey(bytes.Repeat([]byte{1}, ed25519.PublicKeySize))
	publicKeyB := ed25519.PublicKey(bytes.Repeat([]byte{2}, ed25519.PublicKeySize))
	cases := []struct {
		name        string
		multiClient *RemoteUserNatMultiClient
	}{
		{name: "one client", multiClient: peerIdentityTestMultiClient(map[WindowType][]*multiClientChannel{
			WindowTypeQuality: {peerIdentityTestClient(peerId, PeerIdentityModeClassical, publicKeyB, publicKeyA)},
		})},
		{name: "two windows", multiClient: peerIdentityTestMultiClient(map[WindowType][]*multiClientChannel{
			WindowTypeQuality: {peerIdentityTestClient(peerId, PeerIdentityModeClassical, publicKeyB)},
			WindowTypeSpeed:   {peerIdentityTestClient(peerId, PeerIdentityModeClassical, publicKeyA)},
		})},
	}
	for _, c := range cases {
		for i := 0; i < peerIdentityTestReadCount; i += 1 {
			peerIdentities := c.multiClient.PeerIdentities()
			if len(peerIdentities) != 1 {
				t.Fatalf("%s: read %d lists %d peers, want one", c.name, i, len(peerIdentities))
			}
			if !bytes.Equal(peerIdentities[0].PublicKey, publicKeyA) {
				t.Fatalf("%s: read %d answered another key than the reads before", c.name, i)
			}
		}
	}
}

// The peers are listed by peer id at every read, from one client's sessions
// and from all the window clients: both are kept in maps, and an app that draws
// the list as it is read moved its rows at every read.
func TestMultiClientPeerIdentitiesKeepTheirOrderAtEveryRead(t *testing.T) {
	const peerCount = 6
	manager := &EncryptionSessionManager{
		settings: DefaultEncryptionSettings(),
		sessions: map[sessionKey]*peerEncryptionSession{},
	}
	manager.settings.Mode = EncryptionModeRequired
	clients := []*multiClientChannel{{client: &Client{encryptionSessionManager: manager}}}
	peerIds := []Id{}
	for i := 0; i < peerCount; i += 1 {
		peerId := NewId()
		peerIds = append(peerIds, peerId)
		publicKey := bytes.Repeat([]byte{byte(i + 1)}, ed25519.PublicKeySize)
		client := peerIdentityTestClient(peerId, PeerIdentityModeClassical, publicKey)
		clients = append(clients, client)
		for key, session := range client.client.encryptionSessionManager.sessions {
			manager.sessions[key] = session
		}
	}
	slices.SortFunc(peerIds, Id.Cmp)
	multiClient := peerIdentityTestMultiClient(map[WindowType][]*multiClientChannel{
		WindowTypeQuality: clients[:peerCount/2],
		WindowTypeSpeed:   clients[peerCount/2:],
	})
	reads := []struct {
		name           string
		peerIdentities func() []*PeerIdentity
	}{
		{name: "one client's sessions", peerIdentities: manager.PeerIdentities},
		{name: "every window client", peerIdentities: multiClient.PeerIdentities},
	}
	for _, read := range reads {
		for i := 0; i < peerIdentityTestReadCount; i += 1 {
			readPeerIds := []Id{}
			for _, peerIdentity := range read.peerIdentities() {
				readPeerIds = append(readPeerIds, peerIdentity.PeerId)
			}
			if !slices.Equal(readPeerIds, peerIds) {
				t.Fatalf("%s: read %d lists the peers as %v, want %v", read.name, i, readPeerIds, peerIds)
			}
		}
	}
}
