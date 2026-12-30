package connect

// The scratch memory of the control plane in the iOS packet tunnel, at its
// 32/32 policy (memory_bound_scratch_control_helpers_test.go for the method).
//
// The tunnel is killed by jetsam at a 50-MB footprint within half a second of
// its start, when its windows discover exits, mint a network client for each,
// register each client's keys and provide secret, and contract with them, all
// at once. On main the device's ledgers charged only bytes an owner holds on
// purpose: of the control plane, only the API answers' bodies while they were
// read, in the device's connect ledger (net_http_body_ledger.go). Everything
// else an operation allocated or kept while it waited on the platform was
// charged nothing: the request, its JSON and protobuf encodings, the HTTP/2
// and TLS machinery around it, the decoded answer, the goroutines and their
// stacks. Now each request, each discovery and each exit setup counts its
// measured cost in the ledger's API share (net_http_api_memory.go; owner
// 2026-12-19: count all, limit the big): a request or a discovery past the
// requests' concurrency limit, and an exit setup past its room, waits in
// admission holding nothing but its caller.
//
// Operations, each through its real entry point on the iOS settings:
//   - window discovery: ApiMultiClientGenerator.NextDestinationsContext, the
//     window's exit list (find-providers2)
//   - network client mint: ApiMultiClientGenerator.NewClientArgsContext, one
//     per exit (auth-client)
//   - exit setup: NewClientArgsContext and NewClientContext, a window client
//     each, with its processed key registration and provide secret
//     registration (connect/control); the tunnel start's burst
//   - contract create: ContractManager.CreateContract through the client's
//     api control (connect/control), and TakeContract
//   - contract close: ContractManager.CloseContract, whose report a
//     ControlSync of its own delivers in band and resends until the platform
//     acknowledges it, at most CloseReportSyncMaxCount at once (8 on iOS)
//   - client key registration: ClientKeyManager.SetSeed and
//     WaitForPublication, of a window client (Ed25519) and of a device client
//     that publishes its post-quantum key (ML-DSA-87)
//   - peer key lookup: BringYourApi.GetClientKeySync (key/<client_id>)
//   - contract verification: ContractManager.Verify, the provider's check of
//     each contract it receives (its failure logs "exit contract verification
//     failed")
//   - client key signature: ClientKeyManager.SignTo and VerifyClientKeySignature
//   - key history verification: VerifyClientKeyHistory (secp256k1 recovery)
//
// The last three run on their caller's goroutine with no request and start
// none, so they have a per-operation measure only.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Providers in a discovery answer and the destinations a discovery asks for.
const memoryBoundScratchControlProviderCount = 16

// Operations run one after the other for a per-operation measure.
const memoryBoundScratchControlRunCount = 32

// Cold peer key lookups held at once (checkMemoryBoundScratchControlColdLookups).
const memoryBoundScratchControlInFlightCount = 32

// API requests held at once for an in-flight measure: four times the
// requests' concurrency limit (memoryBoundScratchControlRequestBound), 128.
func memoryBoundScratchControlRequestInFlightCount() int {
	return 4 * memoryBoundScratchControlRequestBound()
}

// Window clients set up one after the other, and at once: a tunnel start's
// restored windows ask for about this many exits together.
const memoryBoundScratchControlExitRunCount = 8
const memoryBoundScratchControlExitInFlightCount = 16

// Contracts closed while the platform does not answer, as an outage closes
// every open and queued contract of a client at once: an iOS device's are
// about 100 to 300 (defaultContractManagerSettingsWithMemoryTarget), and more
// clients each close theirs.
const memoryBoundScratchControlCloseInFlightCount = 1024

// The window's discovery of its exits, through the generator: the request,
// its JSON, the answer read into the ledger and decoded, and the destinations
// built from it.
func TestMemoryBoundScratchControlDiscoveryPerOperation(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{providerCount: memoryBoundScratchControlProviderCount})
	if remote == nil {
		return
	}
	device := newMemoryBoundScratchControlDevice(t, remote)
	generator := device.newGenerator(t, remote, DefaultClientSettings)
	measure := measureMemoryBoundScratchControlPerOperation(t, memoryBoundScratchControlRunCount, device.reservedByteCount, func(int) {
		destinations, err := generator.NextDestinationsContext(device.ctx, memoryBoundScratchControlProviderCount, nil, "quality")
		if err != nil || len(destinations) != memoryBoundScratchControlProviderCount {
			t.Fatalf("discovery found %d destinations: %v", len(destinations), err)
		}
	})
	memoryBoundScratchControlCheckPerOperation(t, "window discovery", measure)
}

// Window discoveries held at the platform, as every window of a tunnel start
// and each window's refill ask at once.
func TestMemoryBoundScratchControlDiscoveryInFlight(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{providerCount: memoryBoundScratchControlProviderCount})
	if remote == nil {
		return
	}
	device := newMemoryBoundScratchControlDevice(t, remote)
	generator := device.newGenerator(t, remote, DefaultClientSettings)
	discover := func() {
		destinations, err := generator.NextDestinationsContext(device.ctx, memoryBoundScratchControlProviderCount, nil, "quality")
		if err != nil || len(destinations) != memoryBoundScratchControlProviderCount {
			t.Errorf("discovery found %d destinations: %v", len(destinations), err)
		}
	}
	// the connection the discoveries share
	discover()
	var waitGroup sync.WaitGroup
	remote.checkInFlight(memoryBoundScratchControlInFlightOperations{
		name:             "window discovery",
		path:             "/network/find-providers2",
		heldPerOperation: 1,
		admittedCount:    memoryBoundScratchControlDiscoveryBound(),
		charged:          device.usedByteCount,
		waitQueued:       device.waitQueued,
		goroutineCount:   1,
		start: func(i int, ready <-chan struct{}, measured <-chan struct{}) {
			waitGroup.Add(1)
			go func() {
				defer waitGroup.Done()
				memoryBoundScratchControlCall(ready, measured, discover)
			}()
		},
		join: waitGroup.Wait,
	}, memoryBoundScratchControlRequestInFlightCount())
}

// The mint of a network client for one exit: the request with its idempotency
// key, the answer and the credential parsed from it.
func TestMemoryBoundScratchControlMintPerOperation(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{})
	if remote == nil {
		return
	}
	device := newMemoryBoundScratchControlDevice(t, remote)
	generator := device.newGenerator(t, remote, DefaultClientSettings)
	measure := measureMemoryBoundScratchControlPerOperation(t, memoryBoundScratchControlRunCount, device.reservedByteCount, func(int) {
		if _, err := generator.NewClientArgsContext(device.ctx); err != nil {
			t.Fatalf("mint: %v", err)
		}
	})
	memoryBoundScratchControlCheckPerOperation(t, "network client mint", measure)
}

// Mints held at the platform, one for each exit the windows ask for at once.
func TestMemoryBoundScratchControlMintInFlight(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{})
	if remote == nil {
		return
	}
	device := newMemoryBoundScratchControlDevice(t, remote)
	generator := device.newGenerator(t, remote, DefaultClientSettings)
	mint := func() {
		if _, err := generator.NewClientArgsContext(device.ctx); err != nil {
			t.Errorf("mint: %v", err)
		}
	}
	mint()
	var waitGroup sync.WaitGroup
	remote.checkInFlight(memoryBoundScratchControlInFlightOperations{
		name:             "network client mint",
		path:             "/network/auth-client",
		heldPerOperation: 1,
		admittedCount:    memoryBoundScratchControlRequestBound(),
		charged:          device.usedByteCount,
		waitQueued:       device.waitQueued,
		goroutineCount:   1,
		start: func(i int, ready <-chan struct{}, measured <-chan struct{}) {
			waitGroup.Add(1)
			go func() {
				defer waitGroup.Done()
				memoryBoundScratchControlCall(ready, measured, mint)
			}()
		},
		join: waitGroup.Wait,
	}, memoryBoundScratchControlRequestInFlightCount())
}

// One exit's setup, as the window's expansion makes it: the mint, the window
// client with its encryption manager and self-signed certificate, its
// processed key registration and its provide secret registration.
func TestMemoryBoundScratchControlExitSetupPerOperation(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{})
	if remote == nil {
		return
	}
	device := newMemoryBoundScratchControlDevice(t, remote)
	generator := device.newGenerator(t, remote, memoryBoundScratchControlWindowClientSettings)
	exits := newMemoryBoundScratchControlExits(t, device.ctx, generator)
	measure := measureMemoryBoundScratchControlPerOperation(t, memoryBoundScratchControlExitRunCount, device.reservedByteCount, func(int) {
		exits.setup()
	})
	memoryBoundScratchControlCheckPerOperation(t, "exit setup", measure)
}

// The tunnel start's burst: the windows' exits set up at once, each held at
// its key and provide registrations (two connect/control requests an exit).
// The window mints ahead and pools the args as candidates, and the mint is a
// request of its own (the mint tests), so each exit's caller mints before the
// baseline and the measure is the setups' (NewClientContext,
// ExitSetupMemoryByteCount). It sees 192 KiB of heap or 128 KiB of stacks that a
// setup holds outside its ledger; less can pass within the allowance.
func TestMemoryBoundScratchControlExitSetupInFlight(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{})
	if remote == nil {
		return
	}
	device := newMemoryBoundScratchControlDevice(t, remote)
	generator := device.newGenerator(t, remote, memoryBoundScratchControlWindowClientSettings)
	exits := newMemoryBoundScratchControlExits(t, device.ctx, generator)
	exits.setup()
	var waitGroup sync.WaitGroup
	remote.checkInFlight(memoryBoundScratchControlInFlightOperations{
		name:             "exit setup",
		path:             "/connect/control",
		heldPerOperation: 2,
		admittedCount:    memoryBoundScratchControlExitSetupBound(),
		charged:          device.usedByteCount,
		waitQueued:       device.waitQueued,
		goroutineCount:   11,
		start: func(i int, ready <-chan struct{}, measured <-chan struct{}) {
			args := exits.mint()
			waitGroup.Add(1)
			go func() {
				defer waitGroup.Done()
				memoryBoundScratchControlCall(ready, measured, func() {
					if args != nil {
						exits.setupMinted(args)
					}
				})
			}()
		},
		join: waitGroup.Wait,
	}, memoryBoundScratchControlExitInFlightCount)
}

// One contract, created through the client's api control and taken, as a send
// sequence asks for its first contract to a destination.
func TestMemoryBoundScratchControlContractCreatePerOperation(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{})
	if remote == nil {
		return
	}
	device := newMemoryBoundScratchControlDevice(t, remote)
	client := device.newClient(t, remote, memoryBoundScratchControlContractClientSettings())
	manager := client.ContractManager()
	measure := measureMemoryBoundScratchControlPerOperation(t, memoryBoundScratchControlRunCount, device.reservedByteCount, func(int) {
		contractKey := memoryBoundContractKey()
		manager.CreateContract(contractKey, 0, 0)
		if manager.TakeContract(device.ctx, contractKey, 30*time.Second) == nil {
			t.Fatal("no contract")
		}
	})
	memoryBoundScratchControlCheckPerOperation(t, "contract create", measure)
}

// Contract requests held at the platform, as every exit of a tunnel start asks
// for its first contract at once.
func TestMemoryBoundScratchControlContractCreateInFlight(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{})
	if remote == nil {
		return
	}
	device := newMemoryBoundScratchControlDevice(t, remote)
	client := device.newClient(t, remote, memoryBoundScratchControlContractClientSettings())
	manager := client.ContractManager()
	take := func(contractKey ContractKey) {
		if manager.TakeContract(device.ctx, contractKey, 30*time.Second) == nil {
			t.Error("no contract")
		}
	}
	contractKey := memoryBoundContractKey()
	manager.CreateContract(contractKey, 0, 0)
	take(contractKey)
	contractKeys := []ContractKey{}
	var waitGroup sync.WaitGroup
	remote.checkInFlight(memoryBoundScratchControlInFlightOperations{
		name:             "contract create",
		path:             "/connect/control",
		heldPerOperation: 1,
		admittedCount:    memoryBoundScratchControlRequestBound(),
		charged:          device.usedByteCount,
		waitQueued:       device.waitQueued,
		goroutineCount:   2,
		// the caller hands its request to the api's goroutine, which waits
		// in admission in its place
		waitingGoroutineCount: 1,
		start: func(i int, ready <-chan struct{}, measured <-chan struct{}) {
			contractKey := memoryBoundContractKey()
			contractKeys = append(contractKeys, contractKey)
			waitGroup.Add(1)
			go func() {
				defer waitGroup.Done()
				memoryBoundScratchControlCall(ready, measured, func() {
					manager.CreateContract(contractKey, 0, 0)
				})
			}()
		},
		join: func() {
			waitGroup.Wait()
			for _, contractKey := range contractKeys {
				take(contractKey)
			}
			contractKeys = nil
		},
	}, memoryBoundScratchControlRequestInFlightCount())
}

// A window client's key rotation, registered with the platform (Ed25519, its
// post-quantum key left off as the generator leaves it).
func TestMemoryBoundScratchControlKeyRegistrationPerOperation(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{})
	if remote == nil {
		return
	}
	device := newMemoryBoundScratchControlDevice(t, remote)
	settings := memoryBoundScratchControlWindowClientSettings()
	settings.ClientKeyRegistrationRequired = true
	settings.SkipPostQuantumKeyPublication = true
	client := device.newClient(t, remote, settings)
	keyManager := client.ClientKeyManager()
	if err := keyManager.WaitForPublication(device.ctx); err != nil {
		t.Fatal(err)
	}
	measure := measureMemoryBoundScratchControlPerOperation(t, memoryBoundScratchControlRunCount, device.reservedByteCount, func(int) {
		seed := make([]byte, ed25519.SeedSize)
		rand.Read(seed)
		if err := keyManager.SetSeed(seed); err != nil {
			t.Fatal(err)
		}
		if err := keyManager.WaitForPublication(device.ctx); err != nil {
			t.Fatal(err)
		}
	})
	memoryBoundScratchControlCheckPerOperation(t, "client key registration", measure)
}

// A device client's key rotation, published with its post-quantum key: the
// ML-DSA-87 key derived from the seed and its binding signed.
func TestMemoryBoundScratchControlPostQuantumKeyRegistrationPerOperation(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{})
	if remote == nil {
		return
	}
	device := newMemoryBoundScratchControlDevice(t, remote)
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	client := device.newClient(t, remote, settings)
	keyManager := client.ClientKeyManager()
	if err := keyManager.WaitForPublication(device.ctx); err != nil {
		t.Fatal(err)
	}
	measure := measureMemoryBoundScratchControlPerOperation(t, memoryBoundScratchControlExitRunCount, device.reservedByteCount, func(int) {
		seed := make([]byte, ed25519.SeedSize)
		rand.Read(seed)
		if err := keyManager.SetSeed(seed); err != nil {
			t.Fatal(err)
		}
		if err := keyManager.WaitForPublication(device.ctx); err != nil {
			t.Fatal(err)
		}
	})
	memoryBoundScratchControlCheckPerOperation(t, "post-quantum client key registration", measure)
}

// The lookup of a peer's identity key, as a required window client's
// encryption prefilter makes for each candidate.
func TestMemoryBoundScratchControlPeerKeyLookupPerOperation(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{})
	if remote == nil {
		return
	}
	device := newMemoryBoundScratchControlDevice(t, remote)
	peerId := NewId()
	measure := measureMemoryBoundScratchControlPerOperation(t, memoryBoundScratchControlRunCount, device.reservedByteCount, func(int) {
		result, err := device.api.GetClientKeySync(&GetClientKeyArgs{ClientId: peerId})
		if err != nil || len(result.PublicKey) != ed25519.PublicKeySize {
			t.Fatalf("peer key lookup: %v", err)
		}
	})
	memoryBoundScratchControlCheckPerOperation(t, "peer key lookup", measure)
}

// Peer key lookups held at the platform, one for each candidate the windows
// evaluate at once.
func TestMemoryBoundScratchControlPeerKeyLookupInFlight(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{})
	if remote == nil {
		return
	}
	// One route, on which a lookup is one request. With every route, a
	// lookup on a network where no route has answered yet, as at a tunnel
	// start or after a network change, races up to ApiRaceRouteMaxCount of
	// them within the strategy's copy slots (net_http_api_race.go), which
	// TestMemoryBoundScratchControlPeerKeyLookupColdNetworkCopies measures;
	// the per-operation measure keeps every route.
	device := newMemoryBoundScratchControlDeviceWithSettings(t, remote, func(settings *ClientStrategySettings) {
		settings.EnableResilient = false
	})
	if routes := device.routeDescriptions(); len(routes) != 1 {
		t.Fatalf("routes %v, want one", routes)
	}
	// a peer each: identical lookups in flight share one request
	// (net_http_get_coalesce.go)
	lookup := func() {
		result, err := device.api.GetClientKeySync(&GetClientKeyArgs{ClientId: NewId()})
		if err != nil || len(result.PublicKey) != ed25519.PublicKeySize {
			t.Errorf("peer key lookup: %v", err)
		}
	}
	lookup()
	var waitGroup sync.WaitGroup
	remote.checkInFlight(memoryBoundScratchControlInFlightOperations{
		name:             "peer key lookup",
		path:             "/key/",
		heldPerOperation: 1,
		admittedCount:    memoryBoundScratchControlRequestBound(),
		charged:          device.usedByteCount,
		waitQueued:       device.waitQueued,
		goroutineCount:   1,
		start: func(i int, ready <-chan struct{}, measured <-chan struct{}) {
			waitGroup.Add(1)
			go func() {
				defer waitGroup.Done()
				memoryBoundScratchControlCall(ready, measured, lookup)
			}()
		},
		join: waitGroup.Wait,
	}, memoryBoundScratchControlRequestInFlightCount())
}

// Peer key lookups of distinct peers on a network no route has answered on,
// held at the platform with every route of the device's strategy, as a
// tunnel start makes them. Each lookup races its routes, at most
// ApiRaceRouteMaxCount of them, and every attempt past a lookup's first holds
// one of the strategy's ApiRaceCopyMaxCount copy slots
// (net_http_api_race.go): 32 lookups are 40 attempts at the platform at the
// iOS 32 MiB. Before the bounds they were three or four attempts each as
// their dials went, up to 128. The attempts' memory past each request's own
// is charged to no ledger; this measures what they retain and checks their
// count, with the device's strategy on no connect ledger, so every lookup
// races at once: with the ledger its requests' concurrency limit lets 32
// lookups run at a time and the rest wait their turn there, which
// TestMemoryBoundScratchControlPeerKeyLookupInFlight measures.
func TestMemoryBoundScratchControlPeerKeyLookupColdNetworkCopies(t *testing.T) {
	checkMemoryBoundScratchControlColdLookups(t, memoryBoundScratchControlInFlightCount, 40)
}

// One lookup alone is out on every place of its race.
func TestMemoryBoundScratchControlPeerKeyLookupColdNetworkCopiesOfOne(t *testing.T) {
	checkMemoryBoundScratchControlColdLookups(t, 1, 4)
}

// Three lookups are the most a width of four holds over one of two: the
// copies bound them from the third on.
func TestMemoryBoundScratchControlPeerKeyLookupColdNetworkCopiesOfThree(t *testing.T) {
	checkMemoryBoundScratchControlColdLookups(t, 3, 11)
}

// Holds lookupCount cold lookups at the platform and checks that they are
// wantHeldCount attempts. A test of its own for each count, in a process of
// its own: a request an earlier round launched as it was released would count
// in the next.
func checkMemoryBoundScratchControlColdLookups(t *testing.T, lookupCount int, wantHeldCount int) {
	t.Helper()
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{})
	if remote == nil {
		return
	}
	device := newMemoryBoundScratchControlDevice(t, remote)
	device.strategy.SetResponseBodyBudget(nil)
	if routes := device.routeDescriptions(); len(routes) != 5 {
		t.Fatalf("routes %v, want the normal and the four resilient", routes)
	}
	settings := device.strategy.settings
	var waitGroup sync.WaitGroup
	remote.hold("/key/")
	first := readMemoryBoundScratchControlSample()
	before := readMemoryBoundScratchControlSample()
	for range lookupCount {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			result, err := device.api.GetClientKeySync(&GetClientKeyArgs{ClientId: NewId()})
			if err != nil || len(result.PublicKey) != ed25519.PublicKeySize {
				t.Errorf("peer key lookup: %v", err)
			}
		}()
	}
	remote.waitHeld(wantHeldCount)
	during := readMemoryBoundScratchControlSample()
	released := remote.release()
	waitGroup.Wait()
	inFlight := newMemoryBoundScratchControlInFlight(lookupCount, first, before, during, device.usedByteCount())
	t.Logf(
		"memory bound scratch control cold peer key lookups: %d lookups, %d attempts held, heap %d B stack %d B (%d B per lookup) goroutines %d; noise %d B; bound %d attempts, %d routes a lookup, %d copies",
		lookupCount, released, inFlight.heapByteCount, inFlight.stackByteCount, inFlight.byteCount()/int64(lookupCount),
		inFlight.goroutineCount, inFlight.noiseByteCount, wantHeldCount, settings.ApiRaceRouteMaxCount, settings.ApiRaceCopyMaxCount,
	)
	if released != wantHeldCount {
		t.Errorf("%d lookups held %d attempts at the platform, want the %d of the bound", lookupCount, released, wantHeldCount)
	}
}

// Operations run one after the other for the per-operation measure of the
// three that run on their caller's goroutine, which allocate nothing: enough
// that the runtime's own rare allocations in the window, a P's timer heap
// growing as the scavenger sleeps (16-48 B), come to less than a byte an
// operation.
const memoryBoundScratchControlCallerRunCount = 1024

// The provider's check of a contract it receives, on the receive sequence's
// goroutine, with the provide mode's keyed MAC: 0 B allocated per op (was
// 514-688 B, an HMAC keyed for each contract), charged 0 B.
func TestMemoryBoundScratchControlContractVerifyPerOperation(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{})
	if remote == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultClientSettings()
	settings.SkipClientKeyPublication = true
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()
	manager := client.ContractManager()
	manager.InitProvideSecretKeys()
	func() {
		manager.mutex.Lock()
		defer manager.mutex.Unlock()
		manager.provideModes[protocol.ProvideMode_Network] = true
	}()
	secret, ok := manager.GetProvideSecretKey(protocol.ProvideMode_Network)
	if !ok {
		t.Fatal("no provide secret")
	}
	storedContractBytes, err := ProtoMarshal(&protocol.StoredContract{
		ContractId:        NewId().Bytes(),
		TransferByteCount: uint64(manager.StandardContractTransferByteCount()),
		SourceId:          NewId().Bytes(),
		DestinationId:     client.ClientId().Bytes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	storedContractHmac := SignStoredContract(settings.ContractManagerSettings, secret, storedContractBytes)
	measure := measureMemoryBoundScratchControlPerOperation(t, memoryBoundScratchControlCallerRunCount, func() int64 { return 0 }, func(int) {
		if !manager.Verify(storedContractHmac, storedContractBytes, protocol.ProvideMode_Network) {
			t.Fatal("the contract did not verify")
		}
	})
	memoryBoundScratchControlCheckPerOperation(t, "contract verification", measure)
}

// A signature by the client's identity key and its check, as each peer
// session's identity proof makes them. The signature is the caller's output,
// so it goes into the caller's array (SignTo): 0 B allocated per op (was
// 66-241 B, Sign's new 64-B slice), charged 0 B.
func TestMemoryBoundScratchControlClientKeySignaturePerOperation(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{})
	if remote == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultClientSettings()
	settings.SkipClientKeyPublication = true
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()
	keyManager := client.ClientKeyManager()
	publicKey := keyManager.PublicKey()
	data := make([]byte, 64)
	rand.Read(data)
	var signature [ed25519.SignatureSize]byte
	measure := measureMemoryBoundScratchControlPerOperation(t, memoryBoundScratchControlCallerRunCount, func() int64 { return 0 }, func(int) {
		keyManager.SignTo(&signature, data)
		if !VerifyClientKeySignature(publicKey, data, signature[:]) {
			t.Fatal("the signature did not verify")
		}
	})
	memoryBoundScratchControlCheckPerOperation(t, "client key signature", measure)
}

// The verification of a peer's signed key history, two generations recovered
// from their secp256k1 signatures, on the stack: 0 B allocated per op (was
// 46.2-47.0 KB: encoding/json, the predecessor verified and encoded again,
// math/big), charged 0 B.
func TestMemoryBoundScratchControlKeyHistoryVerifyPerOperation(t *testing.T) {
	remote := memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{})
	if remote == nil {
		return
	}
	clientId := goldenClientKeyId()
	history := goldenClientKeyHistory()
	policy := goldenClientKeyPolicy(t)
	measure := measureMemoryBoundScratchControlPerOperation(t, memoryBoundScratchControlCallerRunCount, func() int64 { return 0 }, func(int) {
		if _, _, err := VerifyClientKeyHistory(clientId, history, policy); err != nil {
			t.Fatal(err)
		}
	})
	memoryBoundScratchControlCheckPerOperation(t, "key history verification", measure)
}

// The report of one contract close, until its ControlSync waits for the
// platform's acknowledgment. The client has no carrier, so nothing
// acknowledges it, and the bubble's quiescence is the barrier. The client's
// close report ledger charges each report CloseReportByteCount from its close
// and CloseReportSyncByteCount while its ControlSync delivers it: 16.6 KiB
// for the 4.8-5.8 KB a report allocates. Before the ledger nothing was
// charged for 5.0-5.2 KB.
func TestMemoryBoundScratchControlContractClosePerOperation(t *testing.T) {
	if memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{}) == nil {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		settings := memoryBoundScratchControlCloseClientSettings()
		client := newMemoryBoundIosContractEncryptionClient(t, settings)
		manager := client.ContractManager()
		// the warm-up's report and every measured one deliver through a
		// ControlSync of their own, under the bound
		count := settings.ContractManagerSettings.CloseReportSyncMaxCount - 1
		if count < 1 {
			t.Fatalf("close report bound %d", settings.ContractManagerSettings.CloseReportSyncMaxCount)
		}
		reserved := func() int64 {
			reservedByteCount, _ := manager.closeReportLedgerByteCounts()
			return int64(reservedByteCount)
		}
		measure := measureMemoryBoundScratchControlPerOperation(t, count, reserved, func(int) {
			manager.CloseContract(NewId(), kib(1), 0)
			synctest.Wait()
		})
		memoryBoundScratchControlCheckPerOperation(t, "contract close", measure)
	})
}

// The reports of contracts closed while the platform does not answer, as an
// outage or a network change closes every contract of a client at once. The
// client's close report ledger holds what they retain: 1024 unacknowledged
// reports, 8 of them delivering, are charged 384 KiB (256 bytes a report and
// 16 KiB a ControlSync) and retain 220-229 KB of heap and 0-96 KiB of
// stacks, with 16 goroutines. Before the reports waited as what their frames
// are built from, 1024 retained 834-929 KB, and before the ledger nothing
// was charged.
func TestMemoryBoundScratchControlContractCloseInFlight(t *testing.T) {
	if memoryBoundScratchControlInChild(t, memoryBoundScratchControlPlatformSettings{}) == nil {
		return
	}
	measure := func(count int) (inFlight memoryBoundScratchControlInFlight) {
		synctest.Test(t, func(t *testing.T) {
			client := newMemoryBoundIosContractEncryptionClient(t, memoryBoundScratchControlCloseClientSettings())
			manager := client.ContractManager()
			first := readMemoryBoundScratchControlSample()
			before := readMemoryBoundScratchControlSample()
			for range count {
				manager.CloseContract(NewId(), kib(1), 0)
			}
			synctest.Wait()
			during := readMemoryBoundScratchControlSample()
			_, charged := manager.closeReportLedgerByteCounts()
			inFlight = newMemoryBoundScratchControlInFlight(count, first, before, during, int64(charged))
		})
		return
	}
	memoryBoundScratchControlCheckInFlight(t, "contract close", memoryBoundScratchControlInFlightBound(), 2, 0, measure(1), measure(memoryBoundScratchControlCloseInFlightCount))
}
