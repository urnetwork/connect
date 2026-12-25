package connect

// Memory bounds of the post-quantum identity and authentication work of 12.x
// in the iOS packet tunnel: the client's ML-DSA-87 identity key and its
// binding (PQ-IDENTITY.md §3.1), the pinned platform roots, the check of a
// peer's identity proof (§3.4), the check of the platform's servers (G2,
// PLATFORM-AUTH.md §6), the signers' certificates of the key history (G6) and
// the extender directory (G8). The directory records that carry the
// directory signer's proof (G8, §12) are memory_bound_pq_directory_test.go's.
//
// What runs whatever the app's post quantum setting: the provider client's
// binding (the sdk builds the provider client on every device and runs it
// Opportunistic), the roots (parsed when the network space is built), and the
// stored directory records, which keep any proof a PQ-on feed brought and
// are read back at every start. Everything else runs only for a PQ-on client.
// None of it is charged to a ledger, and no setting of these paths scales with
// the memory budget, so each is held to what it needs for its work, or to
// memoryBoundIosUnledgeredByteCount where a count no ledger charges grows with
// its input. The tests set the packet tunnel's 32-MiB process budget, so any
// default that reads it takes the phone's value.
//
// Allocated bytes are TotalAlloc's delta around the call, read in a process of
// the test's own (allocationsInFreshProcess). Retained bytes are the live
// heap's delta after two collections, with the owners reachable.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"net"
	"net/http"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The packet tunnel's device target, inside the same process budget
// (apple TunnelDeviceMemoryTarget.iosByteCount, 32/32 since 2026-12-17).
const memoryBoundPqIosTargetByteCount = 32 * 1024 * 1024

// What a call allocates in the process: TotalAlloc's delta around it. Read in
// a process of the test's own, where only the test's goroutines allocate.
func memoryBoundPqAllocatedByteCount(f func()) int64 {
	var before runtime.MemStats
	var after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return int64(after.TotalAlloc - before.TotalAlloc)
}

// The live heap after two collections.
func memoryBoundPqHeapByteCount() int64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc)
}

// Runs f with the packet tunnel's process budget (32 MiB), the budget its
// device target sits in (memoryBoundPqIosTargetByteCount).
func withMemoryBoundPqIos(t *testing.T, f func()) {
	t.Helper()
	previous := MemoryBudget()
	SetMemoryBudget(memoryBoundPqIosTargetByteCount)
	defer SetMemoryBudget(previous)
	f()
}

// The most the binding's own signing and message may add to one derivation of
// the expanded key: the ML-DSA-87 signature and statement (about 12 KB
// measured over a bare derivation) with room for the allocator's classes.
const memoryBoundPqBindingSigningByteCount = 32 * 1024

// The most the published binding may retain: a 2,592-byte key, a 4,627-byte
// and a 64-byte signature (7.3 KB) and their message, in the allocator's
// size classes.
const memoryBoundPqBindingByteCount = 16 * 1024

// What the measuring process's own allocator and collector move a heap delta
// by, beside the owners measured.
const memoryBoundPqHeapSlackByteCount = 16 * 1024

// What the measuring process's own goroutines (the testing framework's and
// glog's flush daemon) may allocate during a call that allocates nothing.
const memoryBoundPqBackgroundByteCount = 1024

// The provider client of an iOS device publishes its post-quantum identity
// key at its first ClientKey publication, right after the tunnel starts,
// whatever the app's post quantum setting: the sdk builds the provider client
// on every device (DeviceLocalSettings.AllowProvider, a lifetime owner even
// with providing off) and runs its sessions Opportunistic
// (newDeviceLocalProviderWithOverrides), and a client whose sessions are on
// publishes the binding. The publication may derive the expanded ML-DSA-87
// key once, to sign the binding, and keep only the binding. The publisher is
// held at its barrier (beforeClientKeyPublishForTest) while the test builds
// the message it would send (clientKeyMessage).
func TestMemoryBoundPqProviderKeyPublicationDerivesOnceAndKeepsTheBinding(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	withMemoryBoundPqIos(t, func() {
		seed := bytes.Repeat([]byte{0x5c}, ed25519.SeedSize)
		kind := protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87
		// the unit: one derivation of the expanded key, and what it keeps
		heapBefore := memoryBoundPqHeapByteCount()
		var derivedKey any
		derivationByteCount := memoryBoundPqAllocatedByteCount(func() {
			privateKey, err := protocol.NewClientPostQuantumPrivateKey(kind, seed)
			if err != nil {
				t.Fatal(err)
			}
			derivedKey = privateKey
		})
		expandedByteCount := memoryBoundPqHeapByteCount() - heapBefore
		runtime.KeepAlive(derivedKey)
		derivedKey = nil

		publishing := make(chan struct{})
		release := make(chan struct{})
		var publishingOnce sync.Once
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.ControlPingTimeout = 0
		settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
		settings.ClientKeySeed = bytes.Clone(seed)
		settings.beforeClientKeyPublishForTest = func() {
			publishingOnce.Do(func() {
				close(publishing)
			})
			<-release
		}
		ctx, cancel := context.WithCancel(context.Background())
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		defer func() {
			close(release)
			client.Cancel()
			cancel()
		}()
		select {
		case <-publishing:
		case <-time.After(time.Minute):
			t.Fatal("the provider client never reached its publication")
		}
		keyManager := client.ClientKeyManager()
		if keyManager == nil {
			t.Fatal("the provider client has no key manager")
		}
		publicKey := keyManager.PublicKey()
		heapBefore = memoryBoundPqHeapByteCount()
		var message *protocol.ClientKey
		allocated := memoryBoundPqAllocatedByteCount(func() {
			message = keyManager.clientKeyMessage(publicKey)
		})
		// the message's binding is the one the manager keeps
		retained := memoryBoundPqHeapByteCount() - heapBefore
		if message.PostQuantumKey == nil {
			t.Fatal("the provider client's publication carries no post-quantum key")
		}
		bindingByteCount := len(message.PostQuantumKey.PublicKey) +
			len(message.PostQuantumKey.Ed25519BindingSignature) +
			len(message.PostQuantumKey.PostQuantumBindingSignature)
		runtime.KeepAlive(message)
		runtime.KeepAlive(keyManager)

		t.Logf("[memory-bound-pq] provider publication allocated=%d retained=%d binding=%d derivation_allocated=%d expanded_key=%d bound_allocated=%d bound_retained=%d",
			allocated, retained, bindingByteCount, derivationByteCount, expandedByteCount,
			derivationByteCount+memoryBoundPqBindingSigningByteCount, memoryBoundPqBindingByteCount+memoryBoundPqHeapSlackByteCount)
		if derivationByteCount+memoryBoundPqBindingSigningByteCount < allocated {
			t.Errorf("the publication allocated %d bytes, past one derivation (%d) and the binding's signing (%d): %.1f derivations",
				allocated, derivationByteCount, memoryBoundPqBindingSigningByteCount, float64(allocated)/float64(derivationByteCount))
		}
		if memoryBoundPqBindingByteCount+memoryBoundPqHeapSlackByteCount < retained {
			t.Errorf("the publication retained %d bytes, past the %d of its %d-byte binding (the expanded key is %d)",
				retained, memoryBoundPqBindingByteCount+memoryBoundPqHeapSlackByteCount, bindingByteCount, expandedByteCount)
		}
	})
}

// What the window client's publication may allocate with no post-quantum key:
// the Ed25519 key's message.
const memoryBoundPqWindowPublicationByteCount = 16 * 1024

// A window client (one per exit) publishes no post-quantum key, whatever its
// sessions: the generator skips it for every window client
// (ApiMultiClientGenerator.NewClientContext, SkipPostQuantumKeyPublication),
// since its providers seal Opportunistic and never read it. So no exit derives
// the expanded key, with the app's post quantum setting off (sessions Off or
// Opportunistic) or on (Required). Each window client is built through the
// generator's own entry point and captured at its transport's construction.
func TestMemoryBoundPqWindowClientPublicationDerivesNothing(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	// the process-wide message pool worker must not start inside a bubble
	GetMessagePoolAggregateStats()
	withMemoryBoundPqIos(t, func() {
		modeNames := map[EncryptionMode]string{
			EncryptionModeOff:           "off",
			EncryptionModeOpportunistic: "opportunistic",
			EncryptionModeRequired:      "required",
		}
		for _, mode := range []EncryptionMode{EncryptionModeOff, EncryptionModeOpportunistic, EncryptionModeRequired} {
			modeName := modeNames[mode]
			synctest.Test(t, func(t *testing.T) {
				fixture := newIdentityReuseFixture(t, t.Context(), nil, func(settings *ApiMultiClientGeneratorSettings) {
					settings.ClientControl = &refusingIdentityReuseControl{}
				})
				var windowClient *Client
				fixture.generator.newPlatformTransport = func(client *Client, _ *ClientAuth, _ TransportMode, _ *PlatformTransportSettings) apiWindowPlatformTransport {
					windowClient = client
					return newFakeWindowPlatformTransport(true)
				}
				args, err := fixture.generator.NewClientArgsForDestinationContext(t.Context(), fixture.destination)
				if err != nil {
					t.Fatal(err)
				}
				settings := closeWaitClientSettings()
				settings.EncryptionSettings.Mode = mode
				// the refusing control fails the setup once the client and its
				// key exist
				fixture.generator.NewClientContext(t.Context(), t.Context(), args, settings)
				synctest.Wait()
				if windowClient == nil || windowClient.ClientKeyManager() == nil {
					t.Fatalf("mode %s: no window client with a key manager was built", modeName)
				}
				keyManager := windowClient.ClientKeyManager()
				var message *protocol.ClientKey
				allocated := memoryBoundPqAllocatedByteCount(func() {
					message = keyManager.clientKeyMessage(keyManager.PublicKey())
				})
				t.Logf("[memory-bound-pq] window publication mode=%s publishes_post_quantum=%t allocated=%d bound=%d",
					modeName, keyManager.publishPostQuantumKey, allocated, memoryBoundPqWindowPublicationByteCount)
				if keyManager.publishPostQuantumKey || message.PostQuantumKey != nil {
					t.Errorf("mode %s: a window client publishes a post-quantum key", modeName)
				}
				if memoryBoundPqWindowPublicationByteCount < allocated {
					t.Errorf("mode %s: a window client's publication allocated %d bytes, past %d", modeName, allocated, memoryBoundPqWindowPublicationByteCount)
				}
				if err := fixture.generator.CloseAndWait(t.Context()); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
}

// What the pinned roots may keep: per root its 2,592-byte key and the parsed
// key (about 3 KiB).
const memoryBoundPqRootByteCount = 8 * 1024

// The pinned roots (platform_auth_roots.go) are parsed once per process, when
// the sdk builds a network space's policy (newSpacePlatformAuthPolicy),
// whatever the post quantum setting: each root keeps its key and its parsed
// form, and a later call allocates nothing.
func TestMemoryBoundPqPlatformAuthRootsParseOnce(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	withMemoryBoundPqIos(t, func() {
		heapBefore := memoryBoundPqHeapByteCount()
		var roots *protocol.PlatformRoots
		allocated := memoryBoundPqAllocatedByteCount(func() {
			var err error
			roots, err = DefaultPlatformAuthRoots()
			if err != nil {
				t.Fatal(err)
			}
		})
		retained := memoryBoundPqHeapByteCount() - heapBefore
		again := memoryBoundPqAllocatedByteCount(func() {
			DefaultPlatformAuthRoots()
		})
		rootCount := len(roots.KeyIds())
		bound := int64(rootCount) * memoryBoundPqRootByteCount
		t.Logf("[memory-bound-pq] platform auth roots=%d allocated=%d retained=%d again=%d bound=%d",
			rootCount, allocated, retained, again, bound)
		if rootCount != len(platformAuthRootPublicKeys) {
			t.Fatalf("%d of %d pinned roots parsed", rootCount, len(platformAuthRootPublicKeys))
		}
		if bound+memoryBoundPqHeapSlackByteCount < retained {
			t.Errorf("the %d pinned roots retain %d bytes, past %d", rootCount, retained, bound+memoryBoundPqHeapSlackByteCount)
		}
		if 2*bound < allocated {
			t.Errorf("parsing the %d pinned roots allocated %d bytes, past %d", rootCount, allocated, 2*bound)
		}
		if memoryBoundPqBackgroundByteCount < again {
			t.Errorf("a second read of the pinned roots allocated %d bytes", again)
		}
	})
}

// What one Required session keeps of its peer's verified post-quantum key:
// the 2,592-byte key and its parsed form (about 3 KiB).
const memoryBoundPqVerifiedKeyByteCount = 8 * 1024

// What one epoch's check may allocate: on the first epoch the key's hash and
// parse (about 9 KB measured) and the signature's verification; on a rekey
// the verification alone.
const (
	memoryBoundPqFirstEpochByteCount = 32 * 1024
	memoryBoundPqRekeyByteCount      = 16 * 1024
)

// A PQ-on client's Required session checks its peer's post-quantum identity
// proof on every epoch (decidePeerPostQuantumIdentity) and keeps the verified
// key across epochs, so a rekey checks only the new signature. With 4, 16 and
// 64 sessions held, each keeps one verified key; a first epoch's check and a
// rekey's each allocate their bound. A PQ-off client checks nothing.
func TestMemoryBoundPqPeerIdentityProofKeepsOneKeyPerSession(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	withMemoryBoundPqIos(t, func() {
		kind := protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87
		verifierClientId := NewId()
		type peer struct {
			clientId Id
			listed   *PeerClientPostQuantumKeyListing
			epochIds [2]Id
			exporter [2][]byte
			proofs   [2]*protocol.PostQuantumIdentityProof
		}
		newPeer := func(index int) *peer {
			seed := bytes.Repeat([]byte{byte(0x30 + index)}, ed25519.SeedSize)
			privateKey, err := protocol.NewClientPostQuantumPrivateKey(kind, seed)
			if err != nil {
				t.Fatal(err)
			}
			hash, err := protocol.ClientPostQuantumKeyHash(kind, privateKey.PublicKey().Bytes())
			if err != nil {
				t.Fatal(err)
			}
			p := &peer{
				clientId: NewId(),
				listed: &PeerClientPostQuantumKeyListing{
					Kind:     kind,
					KindName: protocol.ClientPostQuantumKeyKindName(kind),
					Hash:     hash,
				},
			}
			for epoch := range 2 {
				p.epochIds[epoch] = NewId()
				p.exporter[epoch] = bytes.Repeat([]byte{byte(index), byte(epoch)}, 16)
				p.proofs[epoch], err = protocol.NewPostQuantumIdentityProof(
					kind, privateKey, protocol.SequenceRole_SequenceRoleServer,
					[16]byte(p.clientId), [16]byte(verifierClientId), [16]byte(p.epochIds[epoch]), p.exporter[epoch],
				)
				if err != nil {
					t.Fatal(err)
				}
			}
			return p
		}
		decide := func(p *peer, epoch int, verifiedKey *protocol.VerifiedClientPostQuantumKey) peerPostQuantumIdentityDecision {
			return decidePeerPostQuantumIdentity(
				p.listed, false, p.proofs[epoch], verifiedKey,
				protocol.SequenceRole_SequenceRoleServer, p.clientId, verifierClientId, p.epochIds[epoch], p.exporter[epoch],
			)
		}
		type round struct {
			sessionCount   int
			retained       int64
			firstEpochMax  int64
			rekeyMax       int64
			perSession     int64
			sessionsFailed int
		}
		rounds := []round{}
		for _, sessionCount := range []int{4, 16, 64} {
			peers := make([]*peer, sessionCount)
			for i := range peers {
				peers[i] = newPeer(i)
			}
			r := round{sessionCount: sessionCount}
			verifiedKeys := make([]*protocol.VerifiedClientPostQuantumKey, sessionCount)
			heapBefore := memoryBoundPqHeapByteCount()
			for i, p := range peers {
				var decision peerPostQuantumIdentityDecision
				allocated := memoryBoundPqAllocatedByteCount(func() {
					decision = decide(p, 0, nil)
				})
				r.firstEpochMax = max(r.firstEpochMax, allocated)
				if decision.failure != "" || decision.mode != PeerIdentityModeHybrid {
					r.sessionsFailed += 1
				}
				verifiedKeys[i] = decision.verifiedKey
			}
			r.retained = memoryBoundPqHeapByteCount() - heapBefore
			r.perSession = r.retained / int64(sessionCount)
			for i, p := range peers {
				var decision peerPostQuantumIdentityDecision
				allocated := memoryBoundPqAllocatedByteCount(func() {
					decision = decide(p, 1, verifiedKeys[i])
				})
				r.rekeyMax = max(r.rekeyMax, allocated)
				if decision.failure != "" || decision.verifiedKey != verifiedKeys[i] {
					r.sessionsFailed += 1
				}
			}
			runtime.KeepAlive(verifiedKeys)
			rounds = append(rounds, r)
		}
		for _, r := range rounds {
			t.Logf("[memory-bound-pq] peer identity sessions=%d retained=%d per_session=%d first_epoch_max=%d rekey_max=%d bound_per_session=%d",
				r.sessionCount, r.retained, r.perSession, r.firstEpochMax, r.rekeyMax, memoryBoundPqVerifiedKeyByteCount)
		}
		for _, r := range rounds {
			if r.sessionsFailed != 0 {
				t.Errorf("%d of %d sessions' checks failed", r.sessionsFailed, r.sessionCount)
			}
			if bound := int64(r.sessionCount)*memoryBoundPqVerifiedKeyByteCount + memoryBoundPqHeapSlackByteCount; bound < r.retained {
				t.Errorf("%d sessions keep %d bytes, %d each, past %d", r.sessionCount, r.retained, r.perSession, bound)
			}
			if memoryBoundIosUnledgeredByteCount < r.retained {
				t.Errorf("%d sessions' verified keys retain %d bytes, past the %d an unledgered count may hold on iOS", r.sessionCount, r.retained, memoryBoundIosUnledgeredByteCount)
			}
			if memoryBoundPqFirstEpochByteCount < r.firstEpochMax {
				t.Errorf("a first epoch's check allocated %d bytes, past %d", r.firstEpochMax, memoryBoundPqFirstEpochByteCount)
			}
			if memoryBoundPqRekeyByteCount < r.rekeyMax {
				t.Errorf("a rekey's check allocated %d bytes, past %d", r.rekeyMax, memoryBoundPqRekeyByteCount)
			}
		}
	})
}

// A client tls connection to the api host and the server's state of it, over
// an in-memory pipe.
func newMemoryBoundPqTlsConn(t *testing.T, certificate tls.Certificate) (*tls.Conn, tls.ConnectionState) {
	t.Helper()
	clientRaw, serverRaw := net.Pipe()
	t.Cleanup(func() {
		clientRaw.Close()
		serverRaw.Close()
	})
	server := tls.Server(serverRaw, &tls.Config{Certificates: []tls.Certificate{certificate}})
	client := tls.Client(clientRaw, &tls.Config{ServerName: platformAuthTestApiHost, InsecureSkipVerify: true})
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- server.Handshake()
	}()
	if err := client.Handshake(); err != nil {
		t.Fatal(err)
	}
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}
	return client, server.ConnectionState()
}

// A front's proof header for a connection, with its certificate or without it
// (the client said it holds it).
func memoryBoundPqProofHeader(t *testing.T, front *platformAuthTestFront, state tls.ConnectionState, withCertificate bool) string {
	t.Helper()
	exporter, err := state.ExportKeyingMaterial(protocol.PlatformAuthExporterLabel, nil, protocol.PlatformAuthExporterSize)
	if err != nil {
		t.Fatal(err)
	}
	hash := protocol.PlatformCertificateHash(front.certificate)
	signature, err := protocol.SignPlatformAuthProof(front.serverKey, hash, protocol.PlatformServiceApi, exporter)
	if err != nil {
		t.Fatal(err)
	}
	proof := &protocol.PlatformAuthProof{
		CertificateHash: hash,
		Signature:       signature,
	}
	if withCertificate {
		proof.Certificate = front.certificate
	}
	encoded, err := proof.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawStdEncoding.EncodeToString(encoded)
}

// What one api connection's check may allocate: the proof header decoded (12
// KB with the certificate) and parsed, the certificate checked under the roots
// on first contact (its key parsed, 3 KiB) and the proof's signature checked.
const memoryBoundPqApiConnectionCheckByteCount = 64 * 1024

// What the policy's certificate cache may keep per certificate: the 7,332-byte
// certificate and its parsed key (3 KiB).
const memoryBoundPqHeldCertificateByteCount = 16 * 1024

// A PQ-on client checks the proof on the first answer of each api connection
// (G2, observeHttpResponse): the first contact with a front's certificate
// carries it (16 KB of header), later ones only its hash and the signature
// (6.2 KB). Each check allocates its bound. The verified certificates are
// cached by hash, at most CertificateCacheCapacity of them, however many
// fronts' certificates the client meets: after 64, the cache keeps 8. A
// PQ-off client arms no api request, at no cost, so it checks nothing.
func TestMemoryBoundPqPlatformAuthApiConnectionCheck(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	withMemoryBoundPqIos(t, func() {
		root := platformAuthTestKey(t, 0x01)
		certificate, _ := platformAuthTestTlsCertificate(t)
		front := newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-1*time.Hour), platformAuthTestNow.Add(71*time.Hour))
		settings := DefaultPlatformAuthSettings()
		policy := newPlatformAuthTestPolicy(t, root, settings)

		// post quantum off: an api request is not armed, so its answer is
		// never checked, and arming it allocates nothing
		request, err := http.NewRequest(http.MethodGet, "https://"+platformAuthTestApiHost+"/hello", nil)
		if err != nil {
			t.Fatal(err)
		}
		policy.SetPostQuantum(false)
		var offAttempt *platformAuthHttpAttempt
		offAllocated := memoryBoundPqAllocatedByteCount(func() {
			_, offAttempt = policy.armHttpRequest(request, nil)
		})
		policy.SetPostQuantum(true)
		if offAttempt != nil || offAllocated != 0 {
			t.Errorf("post quantum off: an api request was armed (%t), allocating %d bytes", offAttempt != nil, offAllocated)
		}

		type check struct {
			name      string
			header    int
			allocated int64
		}
		checks := []check{}
		for i, withCertificate := range []bool{true, false, false} {
			conn, state := newMemoryBoundPqTlsConn(t, certificate)
			header := memoryBoundPqProofHeader(t, front, state, withCertificate)
			before := platformAuthTestOutcomes(policy)[PlatformAuthOutcomeVerified]
			allocated := memoryBoundPqAllocatedByteCount(func() {
				policy.observeHttpResponse(platformAuthTestApiHost, protocol.PlatformServiceApi, conn, 2, header)
			})
			if after := platformAuthTestOutcomes(policy)[PlatformAuthOutcomeVerified]; after != before+1 {
				t.Fatalf("connection %d's proof was not verified: %v", i, platformAuthTestOutcomes(policy))
			}
			name := "held certificate"
			if withCertificate {
				name = "first contact"
			}
			checks = append(checks, check{name: name, header: len(header), allocated: allocated})
		}

		// fronts with a certificate each, more than the cache keeps
		const frontCount = 64
		fronts := make([]*platformAuthTestFront, frontCount)
		for i := range fronts {
			serverKey := platformAuthTestKey(t, byte(0x80+i))
			encoded, err := protocol.SignPlatformCertificate(root, &protocol.PlatformCertificate{
				Serial:    [protocol.PlatformCertificateSerialSize]byte{0x02, byte(i)},
				Purpose:   protocol.PlatformKeyPurposeServer,
				NotBefore: platformAuthTestNow.Add(-1 * time.Hour),
				NotAfter:  platformAuthTestNow.Add(71 * time.Hour),
				Names:     []string{protocol.PlatformServiceApi, protocol.PlatformServiceConnect},
				KeyKind:   protocol.PlatformKeyKindMlDsa87,
				PublicKey: serverKey.PublicKey().Bytes(),
			})
			if err != nil {
				t.Fatal(err)
			}
			fronts[i] = &platformAuthTestFront{serverKey: serverKey, certificate: encoded}
		}
		conn, state := newMemoryBoundPqTlsConn(t, certificate)
		headers := make([]string, frontCount)
		for i, front := range fronts {
			headers[i] = memoryBoundPqProofHeader(t, front, state, true)
		}
		// only the headers are the client's: the fronts' keys go first
		fronts = nil
		heapBefore := memoryBoundPqHeapByteCount()
		for _, header := range headers {
			policy.checkProofHeader(platformAuthTestApiHost, protocol.PlatformServiceApi, conn, header)
		}
		retained := memoryBoundPqHeapByteCount() - heapBefore
		runtime.KeepAlive(headers)
		runtime.KeepAlive(front)
		runtime.KeepAlive(conn)
		heldCount := func() int {
			policy.stateLock.Lock()
			defer policy.stateLock.Unlock()
			return len(policy.certificates)
		}()
		cacheBound := int64(settings.CertificateCacheCapacity) * memoryBoundPqHeldCertificateByteCount

		for _, c := range checks {
			t.Logf("[memory-bound-pq] platform auth api check %s header=%d allocated=%d bound=%d", c.name, c.header, c.allocated, memoryBoundPqApiConnectionCheckByteCount)
		}
		t.Logf("[memory-bound-pq] platform auth certificates met=%d held=%d capacity=%d retained=%d bound=%d",
			frontCount, heldCount, settings.CertificateCacheCapacity, retained, cacheBound)
		for _, c := range checks {
			if memoryBoundPqApiConnectionCheckByteCount < c.allocated {
				t.Errorf("an api connection's check (%s) allocated %d bytes, past %d", c.name, c.allocated, memoryBoundPqApiConnectionCheckByteCount)
			}
		}
		if heldCount != settings.CertificateCacheCapacity {
			t.Errorf("the policy holds %d certificates after meeting %d, want its capacity %d", heldCount, frontCount, settings.CertificateCacheCapacity)
		}
		if cacheBound < retained {
			t.Errorf("the certificates of %d fronts retain %d bytes, past %d", frontCount, retained, cacheBound)
		}
	})
}

// What one signature check of a key history (G6) or a directory record (G8)
// may allocate: the statement, the signer certificate checked under the roots
// when it comes with the answer, and the signature checked.
const memoryBoundPqSignatureCheckByteCount = 64 * 1024

// A PQ-on client checks the platform's attestation of each key history it
// resolves (G6, once per resolution: a Required session's peer) and the proof
// of each directory record it applies (G8). Each check allocates its bound.
// The signers' certificates are held by hash, at most
// SignerCertificateCacheCapacity of them, however many the client meets:
// after 64 of each purpose (a hello's directory certificates and the histories'
// signers), the cache keeps 16. A PQ-off client checks nothing, at no cost.
func TestMemoryBoundPqPlatformSignatureChecks(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	withMemoryBoundPqIos(t, func() {
		root := platformAuthTestKey(t, 0x01)
		settings := DefaultPlatformAuthSettings()
		policy := newPlatformAuthTestPolicy(t, root, settings)
		historySigner := newPlatformSignatureTestSigner(t, root, 0x61, protocol.PlatformKeyPurposeKeyHistory)
		directorySigner := newPlatformSignatureTestSigner(t, root, 0x62, protocol.PlatformKeyPurposeExtenderDirectory)
		attestation := platformSignatureTestAttestation()
		body := bytes.Repeat([]byte{0x6b}, 256)

		// post quantum off: an attestation is not checked, and the call
		// allocates nothing
		offAttestation := historySigner.attest(t, attestation, true)
		policy.SetPostQuantum(false)
		offAllocated := memoryBoundPqAllocatedByteCount(func() {
			policy.CheckKeyHistoryAttestation(attestation, offAttestation)
		})
		policy.SetPostQuantum(true)
		if offAllocated != 0 || 0 < len(policy.Stats().Outcomes) {
			t.Errorf("post quantum off: an attestation check allocated %d bytes and counted %v", offAllocated, policy.Stats().Outcomes)
		}

		type check struct {
			name      string
			allocated int64
		}
		checks := []check{}
		measure := func(name string, checkName string, f func() error) {
			before := platformSignatureTestCount(policy, checkName, PlatformAuthOutcomeVerified)
			var err error
			allocated := memoryBoundPqAllocatedByteCount(func() {
				err = f()
			})
			if err != nil {
				t.Fatal(err)
			}
			if after := platformSignatureTestCount(policy, checkName, PlatformAuthOutcomeVerified); after != before+1 {
				t.Fatalf("%s was not verified: %v", name, policy.Stats().Outcomes)
			}
			checks = append(checks, check{name: name, allocated: allocated})
		}
		withCertificate := historySigner.attest(t, attestation, true)
		measure("key history, certificate carried", PlatformSignatureCheckKeyHistory, func() error {
			return policy.CheckKeyHistoryAttestation(attestation, withCertificate)
		})
		held := historySigner.attest(t, attestation, false)
		measure("key history, certificate held", PlatformSignatureCheckKeyHistory, func() error {
			return policy.CheckKeyHistoryAttestation(attestation, held)
		})
		policy.HoldSignerCertificates(protocol.PlatformKeyPurposeExtenderDirectory, [][]byte{directorySigner.certificate})
		proof := directorySigner.prove(t, protocol.ExtenderDirectoryKindRecord, body)
		measure("directory record", PlatformSignatureCheckExtenderDirectory, func() error {
			return policy.CheckExtenderDirectoryProof(protocol.ExtenderDirectoryKindRecord, body, proof)
		})

		const signerCount = 64
		certificates := [][]byte{}
		for i := range signerCount {
			purpose := protocol.PlatformKeyPurposeExtenderDirectory
			if i%2 == 0 {
				purpose = protocol.PlatformKeyPurposeKeyHistory
			}
			certificates = append(certificates, newPlatformSignatureTestSigner(t, root, byte(0x80+i), purpose).certificate)
		}
		heapBefore := memoryBoundPqHeapByteCount()
		for i, certificate := range certificates {
			purpose := protocol.PlatformKeyPurposeExtenderDirectory
			if i%2 == 0 {
				purpose = protocol.PlatformKeyPurposeKeyHistory
			}
			policy.HoldSignerCertificates(purpose, [][]byte{certificate})
		}
		retained := memoryBoundPqHeapByteCount() - heapBefore
		runtime.KeepAlive(certificates)
		runtime.KeepAlive(historySigner)
		runtime.KeepAlive(directorySigner)
		runtime.KeepAlive(withCertificate)
		runtime.KeepAlive(held)
		runtime.KeepAlive(proof)
		heldCount := func() int {
			policy.stateLock.Lock()
			defer policy.stateLock.Unlock()
			return len(policy.signerCertificates)
		}()
		cacheBound := int64(settings.SignerCertificateCacheCapacity) * memoryBoundPqHeldCertificateByteCount

		for _, c := range checks {
			t.Logf("[memory-bound-pq] platform signature check %s allocated=%d bound=%d", c.name, c.allocated, memoryBoundPqSignatureCheckByteCount)
		}
		t.Logf("[memory-bound-pq] platform signer certificates met=%d held=%d capacity=%d retained=%d bound=%d",
			signerCount, heldCount, settings.SignerCertificateCacheCapacity, retained, cacheBound)
		for _, c := range checks {
			if memoryBoundPqSignatureCheckByteCount < c.allocated {
				t.Errorf("a %s check allocated %d bytes, past %d", c.name, c.allocated, memoryBoundPqSignatureCheckByteCount)
			}
		}
		if heldCount != settings.SignerCertificateCacheCapacity {
			t.Errorf("the policy holds %d signer certificates after meeting %d, want its capacity %d", heldCount, signerCount, settings.SignerCertificateCacheCapacity)
		}
		if cacheBound < retained {
			t.Errorf("the certificates of %d signers retain %d bytes, past %d", signerCount, retained, cacheBound)
		}
	})
}
