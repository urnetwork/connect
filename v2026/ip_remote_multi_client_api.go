package connect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	// "google.golang.org/protobuf/proto"

	// "github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/connect/v2026/protocol"
)

type MultiClientGeneratorClientArgs struct {
	ClientId   Id
	ClientAuth *ClientAuth
	P2pOnly    bool
	// The identity key seed of a reused identity, so its next Client
	// re-registers the same key. In memory only; never persisted or logged.
	clientKeySeed []byte
	// The identity's own (WindowClientIdentity). Never logged.
	provideSecretKeys          map[protocol.ProvideMode][]byte
	h1Preparation              *replacementH1Preparation
	h1PreparationPolicyVersion uint64
	// The destination's transport hint (EXTENDER.md K10), set for a window
	// client of a pinned stay. In memory only.
	transportHint *TransportHint
	// The identity was restored from the store (PROXYDRAIN1.md §3.5), so its
	// provider saw it before this process. It never parks for the candidate of
	// another destination. In memory only.
	restored bool
}

// NetworkClientCredentials is an optional in-process authority for the
// generator's existing derived-client lifecycle. It must honor ctx and keep
// the same ownership/authorization rules as the API. Implementations own
// their parent credential; SetByJwt updates only the default HTTP authority.
// A returned error never falls back to HTTP: a mint may already have committed.
// Each mint is one operation (api_idempotency.go): its ctx carries a key of
// its own (IdempotencyKeyFromContext), new for every mint, which an authority
// that keeps the route's record of keys (the server's hosted authority)
// records the mint under.
type NetworkClientCredentials interface {
	AuthNetworkClient(context.Context, *AuthNetworkClientArgs) (*AuthNetworkClientResult, error)
	RemoveNetworkClient(context.Context, *RemoveNetworkClientArgs) (*RemoveNetworkClientResult, error)
}

// A caller-owned discovery authority preserves request context, credentials,
// filters and ranking. A local error never falls back to public HTTP.
type NetworkProviderDiscovery interface {
	FindProviders2(context.Context, string, *FindProviders2Args) (*FindProviders2Result, error)
}

func DefaultApiMultiClientGeneratorSettings() *ApiMultiClientGeneratorSettings {
	return &ApiMultiClientGeneratorSettings{
		MigrateConnectTimeout:           60 * time.Second,
		MigrateMaxScheduleDelay:         5 * time.Minute,
		IdentityLoadTimeout:             5 * time.Second,
		RuntimeExcludeClientMaxCount:    defaultApiRuntimeExcludeClientMaxCount(),
		ReuseFixedDestinationIdentities: true,
		DiscoveryIdentityParkMaxCount:   4,
		DiscoveryIdentityParkMaxAge:     5 * time.Minute,
		DestinationLocationMaxCount:     256,

		// the platform acks a committed secret within a round trip or two; a
		// slow api must not leave a setup hanging past an ordinary ping wait
		ProvideRegistrationTimeout: 30 * time.Second,

		// the escrow a window client's contract needs
		BalanceProbeTransferByteCount: DefaultContractManagerSettings().StandardContractTransferByteCount,

		// measured on the iOS settings (see the fields)
		DiscoveryMemoryByteCount:            64 * 1024,
		DiscoveryDestinationMemoryByteCount: 4 * 1024,
		ExitSetupMemoryByteCount:            320 * 1024,
	}
}

// Retain one complete live-window generation for every normal maintenance
// opportunity across a channel lifetime. Reliability exclusions are rare in a
// healthy session, but this makes an incident's request and map growth finite
// without inventing a second unrelated sizing constant.
func apiRuntimeExcludeClientMaxCount(settings *MultiClientSettings) int {
	liveClientMaxCount := 0
	for _, windowSize := range settings.WindowSizes {
		liveClientMaxCount += max(0, windowSize.WindowSizeHardMax)
	}
	liveClientMaxCount = max(1, liveClientMaxCount)

	maintenanceCount := 1
	if 0 < settings.MaxClientLifetime && 0 < settings.WindowResizeTimeout {
		maintenanceCount = int(settings.MaxClientLifetime / settings.WindowResizeTimeout)
		if settings.MaxClientLifetime%settings.WindowResizeTimeout != 0 {
			maintenanceCount += 1
		}
	}
	return liveClientMaxCount * max(1, maintenanceCount)
}

func defaultApiRuntimeExcludeClientMaxCount() int {
	return apiRuntimeExcludeClientMaxCount(DefaultMultiClientSettings())
}

// Constructor policy is durable, but duplicate ids add no policy and should
// not inflate every discovery request. Preserve first-seen order and detach
// the generator from the caller's mutable slice.
func cloneUniqueApiExcludeClientIds(clientIds []Id) []Id {
	uniqueClientIds := make([]Id, 0, len(clientIds))
	seen := map[Id]bool{}
	for _, clientId := range clientIds {
		if seen[clientId] {
			continue
		}
		seen[clientId] = true
		uniqueClientIds = append(uniqueClientIds, clientId)
	}
	return uniqueClientIds
}

type ApiMultiClientGeneratorSettings struct {
	// Forces strict post-quantum identity (connect PQ-IDENTITY.md §3.6) for the
	// window clients of a post-quantum profile: every Required window client
	// refuses each peer without a post-quantum identity, and every
	// post-quantum discovery request asks for listed providers only
	// (`FindProviders2Args.RequirePostQuantumIdentity`). Off by default: the
	// platform starts strict by itself once 80% of the seal-proven providers
	// list a post-quantum key (owner decision D8), and its discovery answers say
	// so (`FindProviders2Result.PostQuantumIdentityStrict`).
	RequirePostQuantumIdentity bool
	// ControlTelemetryProbe marks only this generator's OOB control POSTs.
	// Captured at construction; telemetry only, untrusted by the server.
	ControlTelemetryProbe bool
	// ClientCredentials is captured at construction, not read from mutable
	// settings during a mint or retirement. Nil preserves the public API path.
	ClientCredentials NetworkClientCredentials
	// Captured per generator; nil retains the ordinary HTTP control path.
	ClientControl NetworkClientControl
	// Captured per generator; nil preserves ordinary HTTP discovery.
	ProviderDiscovery NetworkProviderDiscovery
	// ReuseFixedDestinationIdentities parks a fixed destination's torn-down
	// identity for its next dial instead of retiring it and minting another.
	// Captured at construction. See ip_remote_multi_client_identity_reuse.go.
	ReuseFixedDestinationIdentities bool
	// DiscoveryIdentityParkMaxCount bounds the identities a discovery
	// generator parks for its next candidates instead of retiring them. Only
	// an identity no provider can have seen parks: args never handed to a
	// client, or a client whose platform transports never registered. Four
	// covers one expansion pass, which requests at most four candidates.
	// Non-positive retires every discovery identity, as before. Captured at
	// construction. See ip_remote_multi_client_identity_reuse.go.
	DiscoveryIdentityParkMaxCount int
	// DestinationLocationMaxCount bounds the discovered locations the generator
	// keeps by destination, for the window identities recorded for them
	// (WindowClientIdentity.Location); the oldest go first. A window asks for
	// a few destinations at a time, so 256 covers every one it may dial.
	DestinationLocationMaxCount int
	// DiscoveryIdentityParkMaxAge retires a parked discovery identity that no
	// candidate took in time, so an idle window holds no stale credentials.
	// Five minutes is far inside the platform's idle reaping. Non-positive
	// retires every discovery identity, as before. Captured at construction.
	DiscoveryIdentityParkMaxAge time.Duration
	// MigrateConnectTimeout bounds the temporary second platform transport.
	// If it cannot establish a route in this interval, it is closed and the
	// old transport remains until the server's drain fallback evicts it.
	// Non-positive uses the default.
	MigrateConnectTimeout time.Duration
	// MigrateMaxScheduleDelay bounds an absolute server-provided migration
	// time, protecting the retained request/state from clock skew or a
	// malformed far-future value. Non-positive uses the default.
	MigrateMaxScheduleDelay time.Duration
	// ProvideRegistrationTimeout bounds a new window client's wait for the
	// platform to commit its provide secret when its `ControlPingTimeout` is
	// unset. Non-positive uses the default.
	ProvideRegistrationTimeout time.Duration
	// BalanceProbeTransferByteCount is the contract size a held window's
	// balance probe asks for (ProbeBalance): a window contract's standard
	// size, so the platform checks the escrow a window client's contract
	// needs. Non-positive asks for ContractManagerSettings'
	// StandardContractTransferByteCount default.
	BalanceProbeTransferByteCount ByteCount
	// IdentityLoadTimeout bounds the optional persisted-window identity load.
	// Continuity restoration is abandoned after this deadline so a slow remote
	// store cannot hold both window enumerators ahead of provider discovery.
	// Values <= 0 use the caller's generator deadline.
	IdentityLoadTimeout time.Duration
	// RuntimeExcludeClientMaxCount bounds Reliability and app-removal
	// exclusions added after construction. Under the default multi-client
	// settings the strict bound is 2,400 ids: about 38 KiB of raw ids, with the
	// complete JSON request pinned below 512 KiB by a wire-format test. Arbitrary
	// custom settings can select a different bound. On overflow the oldest
	// runtime exclusion is evicted, allowing eventual recovery instead of
	// permanently closing discovery.
	// Constructor-supplied exclusions are durable and do not consume this cap.
	// Values <= 0 use the derived default.
	RuntimeExcludeClientMaxCount int
	// PlatformTransportSettingsGenerator customizes window transports. Tests
	// use it to inject userspace sockets; nil or a nil result retains the
	// production defaults. The returned settings are copied before use.
	PlatformTransportSettingsGenerator func() *PlatformTransportSettings
	// PlatformTransportMode forces a carrier for deterministic measurements.
	// The zero value retains automatic production selection.
	PlatformTransportMode TransportMode
	// PlatformTransportModePreferences configures Auto. Nil retains the
	// per-transport production defaults. Lower values are preferred; equal
	// healthy modes remain active in parallel.
	PlatformTransportModePreferences map[TransportMode]int
	// PlatformTransportCreated observes each concrete window transport after
	// construction. Integration measurements use it to force a completed P2P
	// route after promotion; nil has no production effect. The callback must not
	// block the window setup path.
	PlatformTransportCreated func(client *Client, transport *PlatformTransport)
	// TransportDelay, when set, offers the delay header on every window
	// client's platform transport and P2P streams (DELAY.md, D3). Nil offers
	// nothing.
	TransportDelay *TransportDelaySettings
	// What a discovery (NextDestinations and its variants) counts in the API
	// share of the device's connect ledger while it runs, beside
	// DiscoveryDestinationMemoryByteCount for each destination it asks for
	// (net_http_api_memory.go): its find-providers2 requests with their
	// hellos, which it covers, their answers decoded, and the destinations
	// built from them; the answers' bodies are reserved as they are read.
	// Measured on the iOS settings (memory_bound_scratch_control_test.go,
	// 2026-12-17): see DiscoveryDestinationMemoryByteCount. Non-positive
	// with it counts no discovery: its requests are counted as any request.
	// A discovery is small work, counted and never refused or held for the
	// share (owner 2026-12-19: count all, limit the big); it takes a slot of
	// the requests' concurrency limit, as the request it is does
	// (ClientStrategySettings.ApiRequestConcurrencyLedgerMultiple).
	DiscoveryMemoryByteCount ByteCount
	// What a discovery holds beside DiscoveryMemoryByteCount for each
	// destination it asks for: a provider of the answer decoded, and its
	// destination and location built. On the iOS settings a discovery
	// allocated 58.5 KB for one destination, 68.4 KB for 4, 116-122 KB for 16
	// and 287 KB for 64, of them its answer's body, 0.55 KB a provider: about
	// 54 KB and 3.5-4 KB a destination. So 64 KiB and 4 KiB a destination:
	// 68 KiB for one, 128 KiB for 16; and 32 held at the platform retained
	// 35-44 KB each. Non-positive charges no destination.
	DiscoveryDestinationMemoryByteCount ByteCount
	// What an exit's setup (NewClientContext) holds until it ends: the window
	// client with its encryption manager, certificate and goroutines, and its
	// key and provide secret registrations, which it covers
	// (net_http_api_memory.go). A setup is large work: admitted against a
	// room of the API share's size, so at most the share over this many exits
	// set up at once, and the rest wait their turn in arrival order within
	// their setup deadline, holding nothing; it counts the same in the share.
	// The exit's mint before it is a request of its own
	// (ApiRequestMemoryByteCount). 320 KiB: on the iOS
	// settings an exit's setup and mint allocated 285-316 KB, the mint 50-55
	// KB of it, and a setup held at its registrations retained 194-309 KB
	// with its 9-11 goroutines' stacks, one alone, and 241-255 KB each, 16
	// at once (memory_bound_scratch_control_test.go, 2026-12-17). So one sets
	// up at a time in the iOS share, 512 KiB, with room for three requests
	// beside it. Non-positive admits every setup at once: its requests are
	// counted as any request.
	ExitSetupMemoryByteCount ByteCount
}

// What a discovery that asks for count destinations holds in the API share
// (DiscoveryMemoryByteCount), 0 for none.
func (self *ApiMultiClientGeneratorSettings) discoveryMemoryByteCount(count int) ByteCount {
	if self.DiscoveryMemoryByteCount <= 0 && self.DiscoveryDestinationMemoryByteCount <= 0 {
		return 0
	}
	return max(0, self.DiscoveryMemoryByteCount) + ByteCount(max(0, count))*max(0, self.DiscoveryDestinationMemoryByteCount)
}

type apiWindowPlatformTransport interface {
	ConnectedNotify() <-chan struct{}
	IsConnected() bool
	Close()
}

type apiWindowClientTransport struct {
	current  apiWindowPlatformTransport
	settings *PlatformTransportSettings
	auth     ClientAuth
	// One change counter for this client's extender addresses across every
	// transport generation (K1). Each transport bumps it, and so does a
	// migration swap, so a watcher subscribed to it never has to notice that
	// the transport under it was replaced.
	extenderIpsMonitor *MonitorValue[uint64]
	// Initial setup owns the transport before the provide secret is committed.
	// Live policy migration must not replace that transport until setup returns.
	initializing bool
	// policyVersion identifies the target mode/preferences used to construct
	// current. A concurrent policy change schedules one follow-up replacement.
	policyVersion uint64
	migrating     bool
	// the platform definitively refused this client's credential, so its
	// identity must be retired rather than parked for reuse
	refused bool
	// when setup began; a client that outlived a failed attempt served its
	// window, and its identity rotates out instead of being parked
	createTime time.Time
	// a transport generation replaced by migration may have registered;
	// current is asked at teardown (windowTransportMayHaveConnected)
	replacedMayHaveConnected bool
	// the client's move memory, shared by every transport generation
	// (resident_move.go). Read through residentMoveTrackerWithLock.
	residentMoveTracker *ResidentMoveTracker
	// The strategy of a client pinned to an extender (K10), which every
	// generation of its transport dials with, H1 only, whatever the window's
	// mode policy. Nil for every other client. It closes with the client.
	pinnedStrategy *ClientStrategy
}

// The client's move memory: the one its transport settings carry, and for a
// state a fixture built without one, a memory of its own. Call with the
// generator's transportLock.
func (self *apiWindowClientTransport) residentMoveTrackerWithLock() *ResidentMoveTracker {
	if self.residentMoveTracker == nil {
		if self.settings != nil && self.settings.ResidentMoveTracker != nil {
			self.residentMoveTracker = self.settings.ResidentMoveTracker
		} else {
			self.residentMoveTracker = NewResidentMoveTracker()
		}
	}
	return self.residentMoveTracker
}

// The move view of a window transport. A platform transport answers for
// itself; any other (a fixture) is a family-agnostic carrier of unknown mode,
// relay carried when it reports an extender address.
func windowResidentMoveTransport(transport apiWindowPlatformTransport) ResidentMoveTransport {
	if moveTransport, ok := transport.(ResidentMoveTransport); ok {
		return moveTransport
	}
	return &windowResidentMoveTransportView{transport: transport}
}

type windowResidentMoveTransportView struct {
	transport apiWindowPlatformTransport
}

func (self *windowResidentMoveTransportView) IpFamily() int {
	return 0
}

func (self *windowResidentMoveTransportView) IsConnected() bool {
	return self.transport.IsConnected()
}

func (self *windowResidentMoveTransportView) ActiveMode() TransportMode {
	return TransportModeNone
}

func (self *windowResidentMoveTransportView) RelayCarried() bool {
	if source, ok := self.transport.(interface{ ExtenderIps() []netip.Addr }); ok {
		return 0 < len(source.ExtenderIps())
	}
	return false
}

// Whether a window transport may have registered with the platform, and so
// carried its client to a provider. A transport that cannot say is assumed to.
func windowTransportMayHaveConnected(transport apiWindowPlatformTransport) bool {
	if transport == nil {
		return false
	}
	if everConnected, ok := transport.(interface{ EverConnected() bool }); ok {
		return everConnected.EverConnected()
	}
	return true
}

// apiTransportCreationLifecycle closes the Add-versus-Wait race around both
// initial window transports and asynchronous migration replacements.
type apiTransportCreationLifecycle struct {
	mutex             sync.Mutex
	active            int
	closed            bool
	idle              chan struct{}
	beforeWaitForTest func()
}

// Admission and the zero-to-one idle generation are published under one lock
// so teardown cannot miss a creator between its closed check and wait capture.
func (self *apiTransportCreationLifecycle) begin() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.closed {
		return false
	}
	if self.active == 0 {
		self.idle = make(chan struct{})
	}
	self.active += 1
	return true
}

// The final admitted creator closes its generation only after the generated
// transport callback has returned to its caller.
func (self *apiTransportCreationLifecycle) end() {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.active -= 1
	if self.active == 0 {
		close(self.idle)
	}
}

// Closing rejects later creators and joins the exact active generation. A
// canceled caller may stop waiting without reopening creation.
func (self *apiTransportCreationLifecycle) closeAndWait(ctx context.Context) error {
	self.mutex.Lock()
	self.closed = true
	if self.active == 0 {
		self.mutex.Unlock()
		return nil
	}
	idle := self.idle
	self.mutex.Unlock()
	if self.beforeWaitForTest != nil {
		self.beforeWaitForTest()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-idle:
		return nil
	}
}

type ApiMultiClientGenerator struct {
	ctx    context.Context
	cancel context.CancelFunc

	specs          []*ProviderSpec
	clientStrategy *ClientStrategy

	// Constructor exclusions are durable for the generator lifetime. Runtime
	// exclusions use a lazy bounded FIFO ring so repeated Reliability churn
	// cannot grow every subsequent discovery request without limit.
	excludeLock                  sync.Mutex
	excludeClientIds             []Id
	runtimeExcludeClientIds      []Id
	runtimeExcludeClientIdSet    map[Id]bool
	runtimeExcludeClientHead     int
	runtimeExcludeClientMaxCount int

	apiUrl      string
	platformUrl string

	deviceDescription       string
	deviceSpec              string
	appVersion              string
	sourceClientId          *Id
	clientSettingsGenerator func() *ClientSettings
	settings                *ApiMultiClientGeneratorSettings
	clientCredentials       NetworkClientCredentials
	clientControl           NetworkClientControl
	providerDiscovery       NetworkProviderDiscovery
	controlTelemetryProbe   bool
	reuseFixedIdentities    bool
	discoveryParkMaxCount   int
	discoveryParkMaxAge     time.Duration
	// Window carriers created without an explicit caller budget all belong to
	// this generator. Separate generators never contend through a package root.
	defaultPlatformTransportBudget *PlatformTransportBudget

	transportPolicyLock        sync.RWMutex
	platformTransportMode      TransportMode
	platformModePreferences    map[TransportMode]int
	platformTransportPolicyVer uint64

	// While set, every discovery request asks only for modern providers
	// (`FindProviders2Args.RequireModernProvider`) and leaves
	// `PostQuantumEncryption` unset, and fixed and restored destinations are
	// returned only once the platform confirms them modern
	// (SetPostQuantumEncryption).
	postQuantumEncryption atomic.Bool
	// While set, with postQuantumEncryption, every such request also asks only
	// for providers the platform lists with a post-quantum identity key
	// (`FindProviders2Args.RequirePostQuantumIdentity`): the generator's
	// settings force strict post-quantum identity
	// (`ApiMultiClientGeneratorSettings.RequirePostQuantumIdentity`, PQ-IDENTITY.md §3.6).
	postQuantumIdentity atomic.Bool
	// The platform's word, from the latest answer to a post-quantum request,
	// that strict post-quantum identity has started
	// (`FindProviders2Result.PostQuantumIdentityStrict`). Each such answer sets
	// or clears it; a failed request says nothing.
	platformPostQuantumIdentity atomic.Bool

	// The exit class and carrier every request asks for, and the observer of
	// what the answers say about them (ip_remote_multi_client_api_exit_filter.go).
	exitFilter apiExitFilter

	// While set, the generator gives no destination at all
	// (ip_remote_multi_client_api_hold.go).
	destinationHold atomic.Bool

	// The locations discovery answered by destination, for the identities
	// recorded for them (ip_remote_multi_client_api_location.go).
	destinationLocations *destinationLocations

	// The platform's override of the strict window handover, as the latest
	// discovery answer carried it (StrictWindowHandoverOverride).
	strictWindowHandoverOverride strictWindowHandoverOverride
	// Whether the latest answer to a request carrying `select` echoed it
	// (SelectorMode).
	providerSelectorMode providerSelectorMode

	api *BringYourApi

	// window identity persistence (PROXYDRAIN1.md §3.5); nil state behavior
	// is identical to no persistence
	identityState *windowIdentityState

	// A window client used to discard its PlatformTransport handle. Retaining
	// one bounded entry per live client lets ResidentMigrate build a
	// replacement before closing the old route. The map is bounded by the
	// quality/speed window hard maxima; each state permits at most one
	// temporary replacement.
	transportLock     sync.Mutex
	transports        map[*Client]*apiWindowClientTransport
	transportIdle     chan struct{}
	transportCreation apiTransportCreationLifecycle
	retirementOnce    sync.Once
	retirements       *lifecycleAdmission
	// Keep only the first finite failure; a long-lived generator must not
	// retain every remote response or a growing error chain.
	retirementStateLock sync.Mutex
	retirementErr       error
	// Injectable lifecycle barriers for deterministic ownership tests.
	beforeRetirementWaitForTest func()
	// Nil outside package tests. Observes each move report as it is sent, on
	// the sending goroutine.
	sendResidentMoveResultForTest func(client *Client, result *protocol.ResidentMoveResult)
	newPlatformTransport          func(
		client *Client,
		auth *ClientAuth,
		targetMode TransportMode,
		settings *PlatformTransportSettings,
	) apiWindowPlatformTransport
	// Observes the strategy each window transport is built with; a pinned
	// stay's is its own (K10).
	platformTransportStrategyForTest func(client *Client, clientStrategy *ClientStrategy)
}

func NewApiMultiClientGeneratorWithDefaults(
	ctx context.Context,
	specs []*ProviderSpec,
	clientStrategy *ClientStrategy,
	excludeClientIds []Id,
	apiUrl string,
	byJwt string,
	platformUrl string,
	deviceDescription string,
	deviceSpec string,
	appVersion string,
	sourceClientId *Id,
) *ApiMultiClientGenerator {
	return NewApiMultiClientGenerator(
		ctx,
		specs,
		clientStrategy,
		excludeClientIds,
		apiUrl,
		byJwt,
		platformUrl,
		deviceDescription,
		deviceSpec,
		appVersion,
		sourceClientId,
		DefaultClientSettings,
		DefaultApiMultiClientGeneratorSettings(),
	)
}

func NewApiMultiClientGenerator(
	ctx context.Context,
	specs []*ProviderSpec,
	clientStrategy *ClientStrategy,
	excludeClientIds []Id,
	apiUrl string,
	byJwt string,
	platformUrl string,
	deviceDescription string,
	deviceSpec string,
	appVersion string,
	sourceClientId *Id,
	clientSettingsGenerator func() *ClientSettings,
	settings *ApiMultiClientGeneratorSettings,
) *ApiMultiClientGenerator {
	generatorCtx, generatorCancel := context.WithCancel(ctx)
	api := NewBringYourApi(generatorCtx, clientStrategy, apiUrl)
	api.SetByJwt(byJwt)
	transportIdle := make(chan struct{})
	close(transportIdle)

	// A window never exits through its own device: the device's client
	// (sourceClientId) is excluded like any constructor exclusion, whatever the
	// caller passed. Its window would carry the device's traffic back to the
	// device, and a balance probe for it would ask for a contract to the
	// device's own client, which the platform refuses.
	if sourceClientId != nil && *sourceClientId != (Id{}) {
		excludeClientIds = append(slices.Clone(excludeClientIds), *sourceClientId)
	}

	platformTransportMode := settings.PlatformTransportMode
	if platformTransportMode == TransportModeNone {
		platformTransportMode = TransportModeAuto
	}
	runtimeExcludeClientMaxCount := settings.RuntimeExcludeClientMaxCount
	if runtimeExcludeClientMaxCount <= 0 {
		runtimeExcludeClientMaxCount = defaultApiRuntimeExcludeClientMaxCount()
	}
	return &ApiMultiClientGenerator{
		ctx:                            generatorCtx,
		cancel:                         generatorCancel,
		specs:                          specs,
		clientStrategy:                 clientStrategy,
		excludeClientIds:               cloneUniqueApiExcludeClientIds(excludeClientIds),
		runtimeExcludeClientMaxCount:   runtimeExcludeClientMaxCount,
		apiUrl:                         apiUrl,
		platformUrl:                    platformUrl,
		deviceDescription:              deviceDescription,
		deviceSpec:                     deviceSpec,
		appVersion:                     appVersion,
		sourceClientId:                 sourceClientId,
		clientSettingsGenerator:        clientSettingsGenerator,
		settings:                       settings,
		clientCredentials:              settings.ClientCredentials,
		clientControl:                  settings.ClientControl,
		providerDiscovery:              settings.ProviderDiscovery,
		controlTelemetryProbe:          settings.ControlTelemetryProbe,
		reuseFixedIdentities:           settings.ReuseFixedDestinationIdentities,
		discoveryParkMaxCount:          settings.DiscoveryIdentityParkMaxCount,
		discoveryParkMaxAge:            settings.DiscoveryIdentityParkMaxAge,
		defaultPlatformTransportBudget: DefaultPlatformTransportBudget(),
		platformTransportMode:          platformTransportMode,
		platformModePreferences:        maps.Clone(settings.PlatformTransportModePreferences),
		platformTransportPolicyVer:     1,
		api:                            api,
		identityState:                  newWindowIdentityState(generatorCtx, nil),
		destinationLocations:           newDestinationLocations(settings.DestinationLocationMaxCount),
		transports:                     map[*Client]*apiWindowClientTransport{},
		transportIdle:                  transportIdle,
	}
}

// SetByJwt updates the network credential used to mint and retire future
// derived window clients. A generator can outlive the device API's startup
// refresh; retaining its constructor token eventually makes later window
// expansion and cleanup authenticate with an expired credential.
func (self *ApiMultiClientGenerator) SetByJwt(byJwt string) {
	self.api.SetByJwt(byJwt)
}

func normalizePlatformTransportTargetMode(mode TransportMode) TransportMode {
	switch mode {
	case TransportModeH3, TransportModeH1, TransportModeH3Dns, TransportModeH3DnsPump:
		return mode
	default:
		return TransportModeAuto
	}
}

func (self *ApiMultiClientGenerator) platformTransportPolicy() (
	mode TransportMode,
	preferences map[TransportMode]int,
	version uint64,
) {
	self.transportPolicyLock.RLock()
	defer self.transportPolicyLock.RUnlock()
	return normalizePlatformTransportTargetMode(self.platformTransportMode), maps.Clone(self.platformModePreferences), self.platformTransportPolicyVer
}

// SetPlatformTransportPolicy applies one target mode or Auto policy to new and
// live window transports. Existing windows use the same make-before-break path
// as resident migration; a policy change racing an in-flight replacement is
// detected by version and schedules one follow-up replacement.
func (self *ApiMultiClientGenerator) SetPlatformTransportPolicy(
	mode TransportMode,
	preferences map[TransportMode]int,
) {
	mode = normalizePlatformTransportTargetMode(mode)
	if mode == TransportModeAuto {
		preferences = normalizeTransportModePreferences(preferences)
	} else {
		preferences = nil
	}

	self.transportPolicyLock.Lock()
	if self.platformTransportMode == mode && maps.Equal(self.platformModePreferences, preferences) {
		self.transportPolicyLock.Unlock()
		return
	}
	self.platformTransportMode = mode
	self.platformModePreferences = maps.Clone(preferences)
	self.platformTransportPolicyVer += 1
	self.transportPolicyLock.Unlock()

	self.transportLock.Lock()
	clients := make([]*Client, 0, len(self.transports))
	for client, state := range self.transports {
		// a pinned client keeps H1 through its extender whatever the policy (K10)
		if state != nil && !state.initializing && state.pinnedStrategy == nil {
			clients = append(clients, client)
		}
	}
	self.transportLock.Unlock()
	for _, client := range clients {
		self.MigrateClientTransport(client, nil, time.Now())
	}
}

// SetIdentityStore enables window identity persistence (PROXYDRAIN1.md
// §3.5): live (client identity, destination) pairs are mirrored to the
// store, and a restarted process reuses the persisted identities against
// their destinations instead of minting fresh ones — keeping the egress
// providers' NAT flows (keyed by source client id) resumable. Set before
// the multi client starts expanding the window.
func (self *ApiMultiClientGenerator) SetIdentityStore(store MultiClientIdentityStore) {
	self.identityState = newWindowIdentityState(self.ctx, store)
}

// CloseTransportCreationAndWait prevents later window or migration transports
// and joins every creator that entered before this call, including retirement
// of carriers a migration unlinked or discarded. PlatformTransportCreated
// has therefore returned for every generated transport when this returns.
func (self *ApiMultiClientGenerator) CloseTransportCreationAndWait(ctx context.Context) error {
	return self.transportCreation.closeAndWait(ctx)
}

// The retirement gate is lazy so focused tests that construct the generator
// literally retain the same zero-value behavior as production constructors.
func (self *ApiMultiClientGenerator) retirementLifecycle() *lifecycleAdmission {
	self.retirementOnce.Do(func() {
		self.retirements = newLifecycleAdmission()
	})
	return self.retirements
}

// Only fixed stage/class strings cross the final join boundary. HTTP bodies,
// credential errors, identities, and remote URLs never enter the stored error.
func (self *ApiMultiClientGenerator) recordRetirementError(stage string, err error) {
	if err == nil {
		return
	}
	cause := errors.New("request failed")
	if errors.Is(err, context.DeadlineExceeded) {
		cause = context.DeadlineExceeded
	} else if errors.Is(err, context.Canceled) {
		cause = context.Canceled
	}
	self.retirementStateLock.Lock()
	defer self.retirementStateLock.Unlock()
	if self.retirementErr == nil {
		self.retirementErr = fmt.Errorf("client retirement %s: %w", stage, cause)
	}
}

// CloseAndWait prevents new transports, cancels every generated client, waits
// until each channel has handed its client back through RemoveClientWithArgs,
// and joins the resulting Client/OOB retirement workers. A successful return
// therefore makes every generated client's message-pool ownership terminal.
func (self *ApiMultiClientGenerator) CloseAndWait(ctx context.Context) error {
	closeOwned := func() {
		if self.cancel != nil {
			self.cancel()
		}
		if self.api != nil {
			self.api.Close()
		}
	}
	// A canceled waiter must still stop this generator's private context.
	// All clients are canceled below before the potentially bounded joins.
	defer closeOwned()

	// Before any client is canceled, so every later teardown retires its
	// identity instead of parking it.
	self.retireParkedIdentities()

	if err := self.CloseTransportCreationAndWait(ctx); err != nil {
		return err
	}

	self.transportLock.Lock()
	clients := make([]*Client, 0, len(self.transports))
	transports := make([]apiWindowPlatformTransport, 0, len(self.transports))
	for client, state := range self.transports {
		clients = append(clients, client)
		if state != nil && state.current != nil {
			transports = append(transports, state.current)
		}
	}
	transportIdle := self.transportIdle
	if 0 < len(self.transports) && transportIdle == nil {
		transportIdle = make(chan struct{})
		self.transportIdle = transportIdle
	}
	self.transportLock.Unlock()

	// Stop physical ingress before canceling the client. The channel owner sees
	// Client.Done and synchronously admits its retirement before deleting the
	// matching transport entry, so the idle edge below cannot outrun admission.
	for _, transport := range transports {
		transport.Close()
	}
	for _, client := range clients {
		client.Cancel()
	}
	if 0 < len(clients) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-transportIdle:
		}
	}

	retirements := self.retirementLifecycle()
	retirements.close()
	if self.beforeRetirementWaitForTest != nil {
		self.beforeRetirementWaitForTest()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-retirements.Done():
	}

	// The parent DeviceLocal deliberately outlives destination replacement.
	// Cancel the generator's private context only after live-window retirement
	// has authenticated its final contract cleanup and client removal. This
	// stops the API context and identity writer without making RemoveClientArgs
	// misclassify a destination change as process shutdown.
	closeOwned()
	identityErr := self.identityState.CloseAndWait(ctx)
	self.retirementStateLock.Lock()
	defer self.retirementStateLock.Unlock()
	return errors.Join(identityErr, self.retirementErr)
}

func (self *ApiMultiClientGenerator) NextDestinations(count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	return self.NextDestinationsContext(self.ctx, count, excludeDestinations, rankMode)
}

// NextDestinationsWithIpFamily implements MultiClientGeneratorWithIpFamily.
func (self *ApiMultiClientGenerator) NextDestinationsWithIpFamily(count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter) (map[MultiHopId]DestinationStats, error) {
	destinations, _, err := self.nextDestinationsContext(self.ctx, count, excludeDestinations, nil, rankMode, ipFamily, nil)
	return destinations, err
}

// The cancellation-bounded form of family discovery. It uses the same request, identity and exclusion owner.
// Wrappers that constrain discovery must override this method as well as
// NextDestinationsWithIpFamily, retaining their count, exclusion, rank and family
// policy while forwarding the caller's context. The same holds for the
// selector-mode methods of MultiClientGeneratorWithCapabilities.
func (self *ApiMultiClientGenerator) NextDestinationsWithIpFamilyContext(ctx context.Context, count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter) (map[MultiHopId]DestinationStats, error) {
	destinations, _, err := self.nextDestinationsContext(ctx, count, excludeDestinations, nil, rankMode, ipFamily, nil)
	return destinations, err
}

// Implements MultiClientGeneratorWithCapabilities: family discovery in
// selector mode.
func (self *ApiMultiClientGenerator) NextDestinationsWithCapabilities(count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter, providerSelect FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	return self.nextDestinationsContext(self.ctx, count, excludeDestinations, nil, rankMode, ipFamily, &providerSelect)
}

// Implements MultiClientGeneratorWithCapabilities: the cancellation-bounded
// form, with the same request, identity and exclusion owner.
func (self *ApiMultiClientGenerator) NextDestinationsWithCapabilitiesContext(ctx context.Context, count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter, providerSelect FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	return self.nextDestinationsContext(ctx, count, excludeDestinations, nil, rankMode, ipFamily, &providerSelect)
}

// Implements multiClientGeneratorWindowDiscovery: discovery in the generator's
// own lifetime whose request also names the window's destinations
// (ip_remote_multi_client_window_destinations.go).
func (self *ApiMultiClientGenerator) nextDestinationsForWindow(count int, excludeDestinations []MultiHopId, windowDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter, providerSelect *FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	return self.nextDestinationsContext(self.ctx, count, excludeDestinations, windowDestinations, rankMode, ipFamily, cloneFindProvidersSelect(providerSelect))
}

// Implements multiClientGeneratorWindowDiscovery: the cancellation-bounded
// form.
func (self *ApiMultiClientGenerator) nextDestinationsForWindowContext(ctx context.Context, count int, excludeDestinations []MultiHopId, windowDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter, providerSelect *FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	return self.nextDestinationsContext(ctx, count, excludeDestinations, windowDestinations, rankMode, ipFamily, cloneFindProvidersSelect(providerSelect))
}

// Implements MultiClientGeneratorWithCapabilities.
func (self *ApiMultiClientGenerator) SelectorMode() (selectorMode bool, known bool) {
	return self.providerSelectorMode.get()
}

// Implements MultiClientGeneratorWithPostQuantumEncryption. While it is set,
// each later find-providers2 request, a window's discovery, a family top-up
// and a named redial alike, asks only for modern providers
// (`FindProviders2Args.RequireModernProvider`) and does not send
// `PostQuantumEncryption`. Fixed `ClientId` specs and restored window
// identities, which have nothing to discover, are returned only once a named
// request with the same requirement confirms every hop modern, and a restored
// identity the platform does not confirm is forgotten
// (nextDestinationsContext). Unset, they are returned with no request.
//
// When the generator's settings force strict post-quantum identity
// (`ApiMultiClientGeneratorSettings.RequirePostQuantumIdentity`), each such
// request also asks only for providers the platform lists with a post-quantum
// identity key (`FindProviders2Args.RequirePostQuantumIdentity`).
//
// It reads nothing but the generator's own settings. Its caller may hold a
// lock the client settings factory takes: the sdk's device builds its multi
// client under its state lock, and that factory takes the same lock, so
// calling the factory here deadlocked every post-quantum connect.
func (self *ApiMultiClientGenerator) SetPostQuantumEncryption(postQuantumEncryption bool) {
	self.postQuantumIdentity.Store(postQuantumEncryption && self.requiresPostQuantumIdentity())
	self.postQuantumEncryption.Store(postQuantumEncryption)
}

// ExcludeClientIds snapshots durable constructor exclusions followed by
// runtime exclusions in oldest-to-newest order.
func (self *ApiMultiClientGenerator) ExcludeClientIds() []Id {
	self.excludeLock.Lock()
	defer self.excludeLock.Unlock()
	excludeClientIds := slices.Clone(self.excludeClientIds)
	for i := range len(self.runtimeExcludeClientIds) {
		index := (self.runtimeExcludeClientHead + i) % len(self.runtimeExcludeClientIds)
		excludeClientIds = append(excludeClientIds, self.runtimeExcludeClientIds[index])
	}
	return excludeClientIds
}

// ExcludeClientId implements MultiClientGeneratorExcluder. The exclusion lives
// in the runtime FIFO. Duplicate and constructor-excluded ids are no-ops. Once
// the bounded history is full, the oldest runtime id becomes eligible again;
// this limits request growth and lets a long-lived generator recover after the
// provider population changes instead of failing closed forever.
func (self *ApiMultiClientGenerator) ExcludeClientId(clientId Id) {
	self.excludeLock.Lock()
	defer self.excludeLock.Unlock()
	if slices.Contains(self.excludeClientIds, clientId) ||
		self.runtimeExcludeClientIdSet[clientId] {
		return
	}
	maxCount := self.runtimeExcludeClientMaxCount
	if maxCount <= 0 {
		maxCount = defaultApiRuntimeExcludeClientMaxCount()
		self.runtimeExcludeClientMaxCount = maxCount
	}
	if self.runtimeExcludeClientIdSet == nil {
		self.runtimeExcludeClientIdSet = map[Id]bool{}
	}
	if len(self.runtimeExcludeClientIds) < maxCount {
		self.runtimeExcludeClientIds = append(self.runtimeExcludeClientIds, clientId)
	} else {
		oldestClientId := self.runtimeExcludeClientIds[self.runtimeExcludeClientHead]
		delete(self.runtimeExcludeClientIdSet, oldestClientId)
		self.runtimeExcludeClientIds[self.runtimeExcludeClientHead] = clientId
		self.runtimeExcludeClientHead =
			(self.runtimeExcludeClientHead + 1) % len(self.runtimeExcludeClientIds)
	}
	self.runtimeExcludeClientIdSet[clientId] = true
}

// Implements multiClientGeneratorExclusions: whether any hop of the
// destination, its exit or an intermediary, is excluded now, by the
// constructor or at runtime (ExcludeClientId). An excluded provider carries
// none of the routes the generator returns; RemoveProvider's own cut of live
// window clients matches the exit alone.
func (self *ApiMultiClientGenerator) excludesDestination(destination MultiHopId) bool {
	self.excludeLock.Lock()
	defer self.excludeLock.Unlock()
	for _, clientId := range destination.Ids() {
		if self.runtimeExcludeClientIdSet[clientId] || slices.Contains(self.excludeClientIds, clientId) {
			return true
		}
	}
	return false
}

// Implements multiClientGeneratorIdentityRestore: a window keeps the identity
// of an exit it judged held, warned, gapped or in an ack stall out of the
// snapshot a restart restores, and puts it back once the exit recovers
// (ip_remote_multi_client_exit_stall.go). Args without a credential name no
// recorded identity.
func (self *ApiMultiClientGenerator) setIdentityRestorable(args *MultiClientGeneratorClientArgs, restorable bool) {
	if args == nil || args.ClientAuth == nil {
		return
	}
	self.identityState.SetRestorable(args.ClientId, args.ClientAuth.InstanceId, restorable)
}

// NextDestinationsContext implements MultiClientGeneratorContext. Discovery is
// owned by the caller's maintenance deadline rather than only by the
// generator's process-lifetime context.
func (self *ApiMultiClientGenerator) NextDestinationsContext(ctx context.Context, count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	destinations, _, err := self.nextDestinationsContext(ctx, count, excludeDestinations, nil, rankMode, IpFamilyFilterDefault, nil)
	return destinations, err
}

// The discovery body shared by the plain, the family-filtered and the
// selector-mode entry points. The filter rides
// straight into find-providers2; the server treats the empty filter as
// v4-capable. A non-nil providerSelect puts the request in selector mode, and
// selectorMode reports whether the answer echoed it.
//
// Fixed `ClientId` specs and restored window identities are their own
// destinations, with nothing to discover. Without the modern requirement
// (SetPostQuantumEncryption) they are returned with no request, as always.
// Under it the platform must confirm them first, since a provider counts as
// modern only with a positive capability probe handshake (owner, 2026-11-13).
// One find-providers2 request names every hop of every such destination by
// `ClientId` with `RequireModernProvider`, and a destination is returned only
// when the answer names each of its hops. A restored destination left out of
// a successful answer is forgotten (windowIdentityState.ForgetRestored). A
// failed confirmation drops all of them from this answer, so none is dialed
// unconfirmed, and forgets none. The confirmation runs beside the discovery
// request, so the call still takes one platform round trip, and it carries no
// `select`, so it says nothing about selector mode.
//
// The generator's exclusions (ExcludeClientIds: the constructor's, and a
// provider the user removed or a reliability verdict cut) hold for every
// destination returned, whichever way it was found, and for every hop of it.
// Discovery sends them to the platform. A fixed spec or restored destination
// with an excluded hop is left out before any request, and a restored one is
// forgotten, so a provider is never handed back through the identity it held
// before the restart. The exclusions are read again once the requests are
// back, so a provider excluded while they were out is left out of this
// answer too. A destination the caller excludes (`excludeDestinations`, the
// window's own) is only skipped: its restored identity stays pending.
//
// The user's opt-out of nearby locations holds the same way for a destination
// found outside the requested location, restored or answered to a request
// from before the opt-out (ip_remote_multi_client_strict_location.go).
//
// The discovery request names windowDestinations, the exits the asking
// window holds, as its `WindowDestinations`; the confirmation names none.
func (self *ApiMultiClientGenerator) nextDestinationsContext(ctx context.Context, count int, excludeDestinations []MultiHopId, windowDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter, providerSelect *FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	if self.destinationHold.Load() {
		return map[MultiHopId]DestinationStats{}, false, nil
	}
	// the discovery's memory, counted in the device's connect ledger, and a
	// slot of the requests' concurrency limit; it covers its requests
	// (net_http_api_memory.go)
	var endMemory func()
	var err error
	ctx, _, endMemory, err = self.clientStrategy.beginApiOperation(ctx, self.settings.discoveryMemoryByteCount(count), apiOperationRequest)
	if err != nil {
		return nil, false, err
	}
	defer endMemory()
	excludeClientIds := self.ExcludeClientIds()
	excludeDestinationsIds := [][]Id{}
	for _, excludeDestination := range excludeDestinations {
		excludeDestinationsIds = append(excludeDestinationsIds, excludeDestination.Ids())
	}
	var windowDestinationsIds [][]Id
	for _, windowDestination := range windowDestinations {
		windowDestinationsIds = append(windowDestinationsIds, windowDestination.Ids())
	}
	// the fixed and restored destinations, which discovery does not check
	undiscoveredDestinations := map[MultiHopId]bool{}

	// A fixed-destination spec (an explicit client id, e.g. a known network peer)
	// is its own destination — there is nothing to discover. Short-circuit
	// find-providers2 for these so a peer connect is a direct send with no platform
	// round trip (and does not hang if the server would not return the peer),
	// unless the modern requirement asks the platform to confirm them below.
	// Specs that need discovery (location / group / best-available) still go
	// through the api below.
	excludedClientIds := map[Id]bool{}
	for _, id := range excludeClientIds {
		excludedClientIds[id] = true
	}
	discoverySpecs := []*ProviderSpec{}
	for _, spec := range self.specs {
		if spec.ClientId == nil {
			discoverySpecs = append(discoverySpecs, spec)
			continue
		}
		clientId := *spec.ClientId
		if excludedClientIds[clientId] {
			continue
		}
		destination, err := NewMultiHopId(clientId)
		if err != nil {
			continue
		}
		if slices.Contains(excludeDestinations, destination) {
			continue
		}
		undiscoveredDestinations[destination] = true
	}

	// destinations with a restored identity pending reuse are listed among the
	// discovered ones (PROXYDRAIN1.md §3.5), in no order of their own
	// (ip_remote_multi_client_answer_order.go): one that is tried re-forms the
	// restarted window against the SAME provider, so its NAT flows resume
	identityLoadCtx := ctx
	cancelIdentityLoad := func() {}
	if 0 < self.settings.IdentityLoadTimeout {
		identityLoadCtx, cancelIdentityLoad = context.WithTimeout(ctx, self.settings.IdentityLoadTimeout)
	}
	restoredDestinations, err := self.identityState.RestoredDestinationsContext(identityLoadCtx)
	cancelIdentityLoad()
	if err != nil {
		// Persistence is a continuity optimization, never an availability
		// dependency. If its narrower budget expires (or the optional store
		// fails), continue this SAME discovery attempt with fresh identities.
		// Only cancellation of the authoritative generator call stops work.
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		restoredDestinations = nil
	}
	for _, destination := range restoredDestinations {
		if self.excludesDestination(destination) ||
			self.refusesLocationMatch(self.identityState.RestoredLocationMatch(destination)) {
			// a provider this generator excludes, or one outside the location
			// the user keeps to: forgotten, so it never comes back through the
			// identity it held
			self.identityState.ForgetRestored(destination)
			continue
		}
		if slices.Contains(excludeDestinations, destination) {
			continue
		}
		undiscoveredDestinations[destination] = true
	}

	// one read for both requests, so the undiscovered destinations and the
	// discovered ones are judged under the same setting
	requireModern := self.postQuantumEncryption.Load()
	requirePostQuantumIdentity := requireModern && self.postQuantumIdentity.Load()

	// Every hop of every undiscovered destination, once each. The restored
	// identities are capped (maxRestoredWindowIdentityCount), so one request
	// holds them with the fixed specs: the platform reads any number of named
	// providers and bounds only the request body, by megabytes.
	confirmClientIds := []Id{}
	if requireModern {
		seenClientIds := map[Id]bool{}
		for destination := range undiscoveredDestinations {
			for _, clientId := range destination.Ids() {
				if !seenClientIds[clientId] {
					seenClientIds[clientId] = true
					confirmClientIds = append(confirmClientIds, clientId)
				}
			}
		}
	}
	// the hops the confirmation answered modern, and their locations; nil
	// until it succeeds
	var modernClientIds map[Id]bool
	var confirmedLocations map[Id]*ProviderLocation
	var confirmErr error
	confirmDone := make(chan struct{})
	if 0 < len(confirmClientIds) {
		confirmSpecs := make([]*ProviderSpec, 0, len(confirmClientIds))
		for _, clientId := range confirmClientIds {
			confirmSpecs = append(confirmSpecs, &ProviderSpec{ClientId: &clientId})
		}
		// No exclusions ride the request: the destinations above already
		// passed them here, as without the requirement. The platform still
		// applies its own rules for named providers, as for a named redial.
		confirmFindProviders2 := &FindProviders2Args{
			Specs:                      confirmSpecs,
			ExcludeClientIds:           []Id{},
			Count:                      len(confirmSpecs),
			RankMode:                   rankMode,
			RequireModernProvider:      true,
			RequirePostQuantumIdentity: requirePostQuantumIdentity,
		}
		go HandleError(func() {
			defer close(confirmDone)
			modernClientIds, confirmErr = HandleError2(func() (map[Id]bool, error) {
				result, err := self.findProviders2(ctx, confirmFindProviders2)
				if err != nil {
					return nil, err
				}
				answeredClientIds := map[Id]bool{}
				answeredLocations := map[Id]*ProviderLocation{}
				for _, provider := range result.Providers {
					if provider != nil {
						answeredClientIds[provider.ClientId] = true
						if provider.Location != nil {
							// only the places the platform knows
							// (provider_location_places.go)
							answeredLocations[provider.ClientId] = provider.Location.withoutRepeatedPlaces()
						}
					}
				}
				confirmedLocations = answeredLocations
				return answeredClientIds, nil
			}, func(err error) (map[Id]bool, error) {
				return nil, err
			})
		})
	} else {
		close(confirmDone)
	}

	var discoveryResult *FindProviders2Result
	var discoveryErr error
	if 0 < len(discoverySpecs) {
		findProviders2 := &FindProviders2Args{
			Specs:                      discoverySpecs,
			ExcludeClientIds:           excludeClientIds,
			ExcludeDestinations:        excludeDestinationsIds,
			WindowDestinations:         windowDestinationsIds,
			Count:                      count,
			RankMode:                   rankMode,
			IpFamily:                   ipFamily,
			RequireModernProvider:      requireModern,
			RequirePostQuantumIdentity: requirePostQuantumIdentity,
			Select:                     cloneFindProvidersSelect(providerSelect),
		}
		discoveryResult, discoveryErr = self.findProviders2(ctx, findProviders2)
	}
	<-confirmDone

	destinations := map[MultiHopId]DestinationStats{}
	for destination := range undiscoveredDestinations {
		// the exclusions as they stand now the requests are back: a provider
		// excluded while they were out is not handed back by this answer
		// either. A restored identity is forgotten; a fixed spec has none.
		locationMatch := self.identityState.RestoredLocationMatch(destination)
		if self.excludesDestination(destination) || self.refusesLocationMatch(locationMatch) {
			self.identityState.ForgetRestored(destination)
			continue
		}
		if !requireModern {
			destinations[destination] = DestinationStats{
				Location:      self.undiscoveredLocation(destination, nil),
				LocationMatch: locationMatch,
				undiscovered:  true,
			}
			continue
		}
		if modernClientIds == nil {
			// the confirmation failed, or had no hop to ask about: never
			// dialed unconfirmed, and kept for the next call
			continue
		}
		modern := 0 < destination.Len()
		for _, clientId := range destination.Ids() {
			if !modernClientIds[clientId] {
				modern = false
				break
			}
		}
		if modern {
			destinations[destination] = DestinationStats{
				Location:      self.undiscoveredLocation(destination, confirmedLocations),
				LocationMatch: locationMatch,
				undiscovered:  true,
			}
		} else {
			// a destination with no restored identity forgets nothing
			self.identityState.ForgetRestored(destination)
		}
	}

	selectorMode := false
	if 0 < len(discoverySpecs) {
		if discoveryErr != nil {
			// prefer returning any fixed destinations over failing the whole call
			if 0 < len(destinations) {
				return destinations, false, nil
			}
			return nil, false, discoveryErr
		}
		selectorMode = self.observeSelectorMode(providerSelect, discoveryResult)
		discoveredDestinations := map[MultiHopId]DestinationStats{}
		addProviderDestinations(discoveredDestinations, discoveryResult.Providers, selectorMode)
		for destination, stats := range discoveredDestinations {
			// discovery sent the exclusions, and whether it was strict, as
			// they stood before it
			if self.excludesDestination(destination) || self.refusesLocationMatch(stats.LocationMatch) {
				self.identityState.ForgetRestored(destination)
				continue
			}
			destinations[destination] = stats
		}
	} else if confirmErr != nil {
		// with nothing to discover, a failed confirmation fails the call
		return nil, false, confirmErr
	}

	// for the identities recorded for them (ip_remote_multi_client_api_location.go)
	self.destinationLocations.putAll(destinations)
	return destinations, selectorMode, nil
}

// Implements MultiClientGeneratorWithClientId: one find-providers2 request that
// names only clientId, so the platform's exclusions decide whether the provider
// may be dialed again. While SetPostQuantumEncryption is set, the request also
// requires a modern provider, so a provider that is not modern is answered
// empty too. An id this generator excludes is answered empty without a
// request, as discovery would never return it either, and so is one it
// excluded while the request was out. The answer keeps the level discovery
// found the provider at (ip_remote_multi_client_strict_location.go).
func (self *ApiMultiClientGenerator) NextDestinationsForClientId(clientId Id, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	destinations, _, err := self.nextDestinationsForClientId(clientId, excludeDestinations, nil, rankMode, nil)
	return destinations, err
}

// Implements MultiClientGeneratorWithCapabilities: NextDestinationsForClientId
// in selector mode, so the named provider is answered with its labels.
func (self *ApiMultiClientGenerator) NextDestinationsForClientIdWithCapabilities(clientId Id, excludeDestinations []MultiHopId, rankMode string, providerSelect FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	return self.nextDestinationsForClientId(clientId, excludeDestinations, nil, rankMode, &providerSelect)
}

// Implements multiClientGeneratorWindowDiscovery: the by-id request that also
// names the window's destinations
// (ip_remote_multi_client_window_destinations.go).
func (self *ApiMultiClientGenerator) nextDestinationsForClientIdForWindow(clientId Id, excludeDestinations []MultiHopId, windowDestinations []MultiHopId, rankMode string, providerSelect *FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	return self.nextDestinationsForClientId(clientId, excludeDestinations, windowDestinations, rankMode, providerSelect)
}

// The by-id request body. A non-nil providerSelect puts it in selector mode;
// an excluded id makes no request and reports nothing about the server. The
// exclusions are read again once the answer is back, as discovery reads them
// (nextDestinationsContext), so no route with an excluded hop is returned.
// The request names windowDestinations, the exits the asking window holds,
// as its `WindowDestinations`.
func (self *ApiMultiClientGenerator) nextDestinationsForClientId(clientId Id, excludeDestinations []MultiHopId, windowDestinations []MultiHopId, rankMode string, providerSelect *FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	destinations := map[MultiHopId]DestinationStats{}
	if self.destinationHold.Load() {
		return destinations, false, nil
	}
	excludeClientIds := self.ExcludeClientIds()
	if slices.Contains(excludeClientIds, clientId) {
		return destinations, false, nil
	}
	excludeDestinationsIds := [][]Id{}
	for _, excludeDestination := range excludeDestinations {
		excludeDestinationsIds = append(excludeDestinationsIds, excludeDestination.Ids())
	}
	var windowDestinationsIds [][]Id
	for _, windowDestination := range windowDestinations {
		windowDestinationsIds = append(windowDestinationsIds, windowDestination.Ids())
	}
	result, err := self.findProviders2(self.ctx, &FindProviders2Args{
		Specs: []*ProviderSpec{
			{ClientId: &clientId},
		},
		ExcludeClientIds:           excludeClientIds,
		ExcludeDestinations:        excludeDestinationsIds,
		WindowDestinations:         windowDestinationsIds,
		Count:                      1,
		RankMode:                   rankMode,
		RequireModernProvider:      self.postQuantumEncryption.Load(),
		RequirePostQuantumIdentity: self.postQuantumEncryption.Load() && self.postQuantumIdentity.Load(),
		Select:                     cloneFindProvidersSelect(providerSelect),
	})
	if err != nil {
		return nil, false, err
	}
	selectorMode := self.observeSelectorMode(providerSelect, result)
	addProviderDestinations(destinations, result.Providers, selectorMode)
	for destination, stats := range destinations {
		// asked for by name, not in a location
		if stats.LocationMatch == LocationMatchExact {
			_, stats.LocationMatch = self.destinationLocations.get(destination)
			destinations[destination] = stats
		}
		if self.excludesDestination(destination) || self.refusesLocationMatch(stats.LocationMatch) {
			delete(destinations, destination)
		}
	}
	self.destinationLocations.putAll(destinations)
	return destinations, selectorMode, nil
}

// Whether the answer to a request is in selector mode: the request carried
// `select` and the answer echoed it. Every answer to a request that carried
// it is recorded for SelectorMode.
func (self *ApiMultiClientGenerator) observeSelectorMode(providerSelect *FindProvidersSelect, result *FindProviders2Result) bool {
	if providerSelect == nil {
		return false
	}
	selectorMode := result.Select != nil
	self.providerSelectorMode.observe(selectorMode)
	return selectorMode
}

// A request's own copy of the window's `select`, so the caller's value is
// never shared with a request in flight. nil stays nil (legacy mode).
func cloneFindProvidersSelect(providerSelect *FindProvidersSelect) *FindProvidersSelect {
	if providerSelect == nil {
		return nil
	}
	cloned := *providerSelect
	return &cloned
}

// What the platform's answers to requests carrying `select` said: none yet,
// echoed, or not echoed. Each answer replaces the last, so a server deployed
// or rolled back mid-session is followed. Safe for concurrent use.
type providerSelectorMode struct {
	value atomic.Int32
}

const (
	providerSelectorModeUnknown int32 = 0
	providerSelectorModeEchoed  int32 = 1
	providerSelectorModeLegacy  int32 = 2
)

// Records one answer to a request that carried `select`: echoed or not.
func (self *providerSelectorMode) observe(selectorMode bool) {
	if selectorMode {
		self.value.Store(providerSelectorModeEchoed)
	} else {
		self.value.Store(providerSelectorModeLegacy)
	}
}

// The last recorded answer's mode; known is false until an answer is
// recorded.
func (self *providerSelectorMode) get() (selectorMode bool, known bool) {
	switch self.value.Load() {
	case providerSelectorModeEchoed:
		return true, true
	case providerSelectorModeLegacy:
		return false, true
	default:
		return false, false
	}
}

// Sends one discovery request through the injected provider discovery when
// there is one, else the api.
func (self *ApiMultiClientGenerator) findProviders2(ctx context.Context, findProviders2 *FindProviders2Args) (*FindProviders2Result, error) {
	findProviders2, exitFilter := self.exitFilter.stamp(findProviders2)
	var result *FindProviders2Result
	var err error
	defer func() {
		self.exitFilter.observe(exitFilter, findProviders2, result, err)
	}()
	if self.providerDiscovery != nil {
		discoveryCtx, cancel := context.WithTimeout(ctx, self.clientStrategy.settings.RequestTimeout)
		result, err = self.providerDiscovery.FindProviders2(discoveryCtx, self.api.ByJwt(), findProviders2)
		cancel()
	} else {
		result, err = self.api.FindProviders2SyncWithCtx(ctx, findProviders2)
	}
	if err == nil && result == nil {
		err = errors.New("provider discovery returned no result")
	}
	if err == nil {
		// every answer sets the override, or clears it; a failed request says
		// nothing about it
		self.strictWindowHandoverOverride.observe(result.WindowStrictHandover)
		if findProviders2.RequireModernProvider {
			// only an answer to a post-quantum request speaks for strict mode
			self.platformPostQuantumIdentity.Store(result.PostQuantumIdentityStrict)
		}
	}
	return result, err
}

// Implements MultiClientGeneratorWithStrictWindowHandoverOverride.
func (self *ApiMultiClientGenerator) StrictWindowHandoverOverride() (enabled bool, set bool) {
	return self.strictWindowHandoverOverride.get()
}

// The platform's override of the strict window handover, as one discovery
// answer at a time sets it: none, on or off. Safe for concurrent use.
type strictWindowHandoverOverride struct {
	value atomic.Int32
}

const (
	strictWindowHandoverOverrideNone int32 = 0
	strictWindowHandoverOverrideOn   int32 = 1
	strictWindowHandoverOverrideOff  int32 = 2
)

// Takes one answer's override, nil for none.
func (self *strictWindowHandoverOverride) observe(windowStrictHandover *bool) {
	value := strictWindowHandoverOverrideNone
	if windowStrictHandover != nil {
		if *windowStrictHandover {
			value = strictWindowHandoverOverrideOn
		} else {
			value = strictWindowHandoverOverrideOff
		}
	}
	self.value.Store(value)
}

func (self *strictWindowHandoverOverride) get() (enabled bool, set bool) {
	switch self.value.Load() {
	case strictWindowHandoverOverrideOn:
		return true, true
	case strictWindowHandoverOverrideOff:
		return false, true
	default:
		return false, false
	}
}

// Adds each discovered provider as a destination with its discovery stats and
// labels (server FP2-PROTOCOL.md §7.1). In selector mode the labels are the
// answer's, and the ip label is the category placement reads. Otherwise, and
// for a provider an echoed answer left unlabelled, they come from the proven
// category with dualproto (§5.4). A v6-only provider keeps its v6-only
// category there: the two-axis model has no label for it, and reading it as
// ipv4, the doc's label, would route v4 flows into an exit that cannot carry
// them.
func addProviderDestinations(destinations map[MultiHopId]DestinationStats, providers []*FindProvidersProvider, selectorMode bool) {
	for _, provider := range providers {
		ids := []Id{}
		if 0 < len(provider.IntermediaryIds) {
			ids = append(ids, provider.IntermediaryIds...)
		}
		ids = append(ids, provider.ClientId)
		// Keep the destination plus the nearest supported intermediaries.
		if maximumMultiHopIdLength < len(ids) {
			ids = ids[len(ids)-maximumMultiHopIdLength:]
		}
		if destination, err := NewMultiHopId(ids...); err == nil {
			ipFamily := provider.IpFamily.Normalize()
			capabilities := providerCapabilitiesFromIpFamily(ipFamily)
			overflowStep := 0
			if selectorMode {
				if provider.Capabilities != nil {
					capabilities = provider.Capabilities.Normalize()
					ipFamily = capabilities.IpFamily()
				}
				overflowStep = max(0, provider.OverflowStep)
			}
			// the location names only the places the platform knows
			// (provider_location_places.go)
			destinations[destination] = DestinationStats{
				EstimatedBytesPerSecond: provider.EstimatedBytesPerSecond,
				Tier:                    provider.Tier,
				NetworkOnly:             provider.NetworkOnly,
				ReputationFailures:      normalizeProviderReputationFailures(provider.ReputationFailedNames),
				Location:                provider.Location.withoutRepeatedPlaces(),
				LocationMatch:           LocationMatch(provider.Match).Normalize(),
				IpFamily:                ipFamily,
				Capabilities:            capabilities,
				OverflowStep:            overflowStep,
			}
		}
	}
}

func (self *ApiMultiClientGenerator) NewClientArgs() (*MultiClientGeneratorClientArgs, error) {
	return self.NewClientArgsContext(self.ctx)
}

// NewClientArgsContext implements MultiClientGeneratorContext. Authentication
// must not be able to park the sole candidate producer beyond its maintenance
// budget.
func (self *ApiMultiClientGenerator) NewClientArgsContext(ctx context.Context) (*MultiClientGeneratorClientArgs, error) {
	var preparation *replacementH1Preparation
	var preparationPolicyVersion uint64
	switch prepare := ctx.Value(replacementH1PreparationKey{}).(type) {
	case replacementH1MintPreparation:
		_, _, version := self.platformTransportPolicy()
		if prepare.socket.ctx.Err() == nil && prepare.socket.current() && prepare.policyVersion == version {
			preparation, preparationPolicyVersion = prepare.socket, prepare.policyVersion
		} else if ctx.Err() == nil {
			preparation, preparationPolicyVersion = self.prepareReplacementH1ForMint(self.ctx)
		}
	case bool:
		if prepare {
			preparation, preparationPolicyVersion = self.prepareReplacementH1ForMint(self.ctx)
		}
	}
	defer func() {
		if preparation != nil {
			preparation.cancel()
		}
	}()
	auth := func() (string, error) {
		// note the derived client id will be inferred by the api jwt
		authNetworkClient := &AuthNetworkClientArgs{
			SourceClientId: self.sourceClientId,
			Description:    self.deviceDescription,
			DeviceSpec:     self.deviceSpec,
		}

		result, err := self.authNetworkClient(ctx, authNetworkClient)
		if err != nil {
			return "", err
		}
		if result == nil {
			return "", errors.New("client auth returned no result")
		}
		if result.Error != nil {
			return "", errors.New(result.Error.Message)
		}
		if result.ByClientJwt == "" {
			return "", errors.New("client auth returned no credential")
		}

		return result.ByClientJwt, nil
	}

	if byJwtStr, err := auth(); err == nil {
		byJwt, err := ParseByJwtUnverified(byJwtStr)
		if err != nil {
			// in this case we cannot clean up the client because we don't know the client id
			panic(err)
		}

		clientAuth := &ClientAuth{
			ClientInfo: ClientInfoFromContext(self.ctx), StreamLeaseVersion: 1,
			ByJwt:      byJwtStr,
			InstanceId: NewId(),
			AppVersion: self.appVersion,
		}
		args := &MultiClientGeneratorClientArgs{
			ClientId: byJwt.ClientId, ClientAuth: clientAuth,
			provideSecretKeys: newWindowProvideSecretKeys(),
		}
		if ctx.Err() == nil {
			args.h1Preparation = preparation
			args.h1PreparationPolicyVersion = preparationPolicyVersion
			preparation = nil
		}
		return args, nil
	} else {
		return nil, err
	}
}

type replacementH1MintPreparation struct {
	socket        *replacementH1Preparation
	policyVersion uint64
}

func (self *ApiMultiClientGenerator) prepareReplacementH1ForMint(ctx context.Context) (*replacementH1Preparation, uint64) {
	if self.sourceClientId == nil || self.clientCredentials != nil || self.settings == nil || self.newPlatformTransport != nil {
		return nil, 0
	}
	mode, _, version := self.platformTransportPolicy()
	if mode != TransportModeH1 {
		return nil, 0
	}
	settings := self.newPlatformTransportSettings()
	if !settings.EnableH1Plus || !settings.V2H1Auth || normalizeIpFamily(settings.IpFamily) != 0 {
		return nil, 0
	}
	return self.clientStrategy.prepareReplacementH1(ctx, self.platformUrl, settings), version
}

// One call is one mint and one operation (api_idempotency.go), with a key of
// its own: the window's expansion, and each retry of a failed mint on the
// window's timer, is a new operation. Over HTTP the api's call is the
// operation, which retries with its key while its outcome is unknown, until
// its deadline. In process the operation's key rides ctx to the authority,
// which records the mint under it, and the call is sent once: no answer is lost
// on the way back, and an ambiguous callback error is final for this attempt,
// never a second public mint.
func (self *ApiMultiClientGenerator) authNetworkClient(ctx context.Context, args *AuthNetworkClientArgs) (*AuthNetworkClientResult, error) {
	if self.clientCredentials == nil {
		return self.api.AuthNetworkClientSyncWithCtx(ctx, args)
	}
	operation := NewIdempotentOperation(self.api.idempotentOperationSettings)
	// Match the HTTP strategy's finite outer request budget, which is the
	// operation's deadline.
	authCtx, cancel := context.WithTimeout(WithIdempotencyKey(ctx, operation.Key()), self.clientStrategy.settings.RequestTimeout)
	defer cancel()
	return self.clientCredentials.AuthNetworkClient(authCtx, args)
}

// NewClientArgsForDestination implements `MultiClientGeneratorWithDestination`
// (PROXYDRAIN1.md §3.5): reuse the restored identity persisted for this
// destination with its keys (client id, jwt, instance id and keys stay the
// same, so the provider's NAT flows resume), otherwise mint fresh args. Either
// way the live (identity, destination) pair is recorded to the store, so the
// NEXT restart can restore it.
func (self *ApiMultiClientGenerator) NewClientArgsForDestination(destination MultiHopId) (*MultiClientGeneratorClientArgs, error) {
	return self.NewClientArgsForDestinationContext(self.ctx, destination)
}

// NewClientArgsForDestinationContext implements
// MultiClientGeneratorWithDestinationContext. The args of a pinned stay's
// destination carry its transport hint (K10), whichever identity they hold.
func (self *ApiMultiClientGenerator) NewClientArgsForDestinationContext(ctx context.Context, destination MultiHopId) (*MultiClientGeneratorClientArgs, error) {
	args, err := self.newClientArgsForDestinationContext(ctx, destination)
	if err != nil {
		return nil, err
	}
	args.transportHint = providerSpecsTransportHint(self.specs, destination)
	return args, nil
}

func (self *ApiMultiClientGenerator) newClientArgsForDestinationContext(ctx context.Context, destination MultiHopId) (*MultiClientGeneratorClientArgs, error) {
	// the destination's own last identity, parked after a failed attempt
	if args := self.takeParkedIdentity(destination); args != nil {
		return args, nil
	}
	identity, err := self.identityState.TakeRestoredContext(ctx, destination)
	if err != nil {
		return nil, err
	}
	if identity != nil && 0 < len(identity.ProvideSecretKeys) {
		self.identityState.Record(identity)
		args := self.identityClientArgs(identity)
		args.restored = true
		return args, nil
	}
	// an identity no provider has seen, parked by an earlier discovery
	// candidate, now for this destination
	args := self.takeParkedDiscoveryIdentity(destination)
	if args == nil {
		args, err = self.NewClientArgsContext(ctx)
		if err != nil {
			if identity != nil {
				// the window goes back to this exit at its next dial
				self.identityState.PutBackRestored(identity)
			}
			return nil, err
		}
		location, locationMatch := self.destinationLocations.get(destination)
		self.identityState.Record(&WindowClientIdentity{
			ClientId:          args.ClientId,
			ByJwt:             args.ClientAuth.ByJwt,
			InstanceId:        args.ClientAuth.InstanceId,
			Destination:       destination,
			Location:          location,
			LocationMatch:     locationMatch,
			ProvideSecretKeys: args.provideSecretKeys,
		})
	}
	if identity != nil {
		// one stored without its keys, as an app's file and earlier versions
		// do, is left behind: its exit has a new client now, so pages load
		// right away
		self.retireIdentities([]*WindowClientIdentity{identity})
	}
	return args, nil
}

// The client args of a recorded identity.
func (self *ApiMultiClientGenerator) identityClientArgs(identity *WindowClientIdentity) *MultiClientGeneratorClientArgs {
	return &MultiClientGeneratorClientArgs{
		ClientId: identity.ClientId,
		ClientAuth: &ClientAuth{
			ClientInfo: ClientInfoFromContext(self.ctx), StreamLeaseVersion: 1,
			ByJwt:      identity.ByJwt,
			InstanceId: identity.InstanceId,
			AppVersion: self.appVersion,
		},
		provideSecretKeys: identity.ProvideSecretKeys,
	}
}

func (self *ApiMultiClientGenerator) RemoveClientArgs(args *MultiClientGeneratorClientArgs) {
	if args.h1Preparation != nil {
		args.h1Preparation.cancel()
	}
	// Args that never reached a generated Client still own a platform identity.
	// Admit their asynchronous removal before launch so CloseAndWait cannot
	// cancel the API underneath it. If close already won, retain the historical
	// bounded best effort: no owner can join a producer admitted after close.
	retirements := self.retirementLifecycle()
	retirementAdmitted := retirements.start()
	go HandleError(func() {
		if retirementAdmitted {
			defer retirements.finish()
		}
		retireTimeout := self.clientStrategy.settings.RequestTimeout
		if retireTimeout < 30*time.Second {
			retireTimeout = 30 * time.Second
		}
		removeCtx, removeCancel := context.WithTimeout(context.Background(), retireTimeout)
		defer removeCancel()
		self.recordRetirementError("identity", self.removeClientArgsAndWait(removeCtx, args, true, args.clientKeySeed))
	})
}

// removeClientArgsAndWait is the joined form used by the generated Client's
// retirement worker. RemoveClientArgs is intentionally asynchronous for
// construction failures on the window-maintenance path, but a successful
// CloseAndWait must not cancel the generator API while that final request is
// still in flight. The caller supplies the already-bounded retirement context.
// An open fixed generator parks a `reusable` identity for its destination's
// next dial instead of retiring it (see ip_remote_multi_client_identity_reuse.go).
func (self *ApiMultiClientGenerator) removeClientArgsAndWait(
	ctx context.Context,
	args *MultiClientGeneratorClientArgs,
	reusable bool,
	clientKeySeed []byte,
	afterRetirement ...func(context.Context) error,
) error {
	// Preserve restartable identities when the generator's parent is already
	// closing. With no store, still make the same best-effort removal attempt as
	// RemoveClientArgs; a strategy whose own owner has already closed may reject
	// it, and the server-side idle reaper remains the backstop.
	select {
	case <-self.ctx.Done():
		if self.identityState.hasStore() {
			return nil
		}
	default:
		// the identity stays registered and live; no resident cleanup runs
		if self.parkIdentity(args, reusable, clientKeySeed) {
			return nil
		}
		instanceId := Id{}
		if args.ClientAuth != nil {
			instanceId = args.ClientAuth.InstanceId
		}
		if !self.identityState.RemoveIfCurrent(args.ClientId, instanceId) {
			return nil
		}
	}

	var result *RemoveNetworkClientResult
	var err error
	if self.clientCredentials != nil {
		// The existing drain/retirement lifecycle above owns this call and its
		// bounded context. Switching authorities cannot revoke before drain.
		result, err = self.clientCredentials.RemoveNetworkClient(ctx, &RemoveNetworkClientArgs{ClientId: args.ClientId})
	} else {
		result, err = HttpPostWithStrategy(
			ctx,
			self.clientStrategy,
			fmt.Sprintf("%s/network/remove-client", self.apiUrl),
			&RemoveNetworkClientArgs{ClientId: args.ClientId},
			self.api.ByJwt(),
			&RemoveNetworkClientResult{},
			NewNoopApiCallback[*RemoveNetworkClientResult](),
		)
	}
	if err != nil {
		return err
	}
	if result == nil || result.Error != nil {
		return errors.New("client retirement response absent or rejected")
	}
	// Only a successful authority response permits resident cleanup. The
	// identity-state skips above preserve both SQL and Redis ownership.
	for _, after := range afterRetirement {
		if after != nil {
			if err := after(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

func (self *ApiMultiClientGenerator) RemoveClientWithArgs(client *Client, args *MultiClientGeneratorClientArgs) {
	// The asynchronous owner must not observe caller mutations after capture.
	ownedArgs := *args
	if args.ClientAuth != nil {
		auth := *args.ClientAuth
		ownedArgs.ClientAuth = &auth
	}
	args = &ownedArgs
	retirements := self.retirementLifecycle()
	retirementAdmitted := retirements.start()
	// Capture while the generator still owns its carrier; the immutable token
	// is only committed after every join and a successful SQL retirement.
	residentRetirement, captureDone := self.prepareResidentRetirement(args)
	var transport apiWindowPlatformTransport
	// Only a failed attempt's identity is reused; an untracked client's age
	// is unknown.
	reusable := false
	// whether this client's conversation with its exit, or the one its next
	// dial starts, is encrypted
	encrypted := self.postQuantumEncryption.Load() || client.EncryptionSessionManager().RequireEncryption()
	self.transportLock.Lock()
	if state := self.transports[client]; state != nil {
		delete(self.transports, client)
		transport = state.current
		reusable = !state.refused && time.Since(state.createTime) < windowIdentityReuseMaxClientAge
		if _, fixed := self.FixedDestinationSize(); !fixed || encrypted {
			// a discovery identity moves to another provider, and a chosen
			// exit takes back a client it may have seen only without
			// encryption, so either parks only when no provider can have
			// seen it
			reusable = reusable && !args.P2pOnly && !state.replacedMayHaveConnected && !windowTransportMayHaveConnected(transport)
		}
		if len(self.transports) == 0 && self.transportIdle != nil {
			close(self.transportIdle)
		}
	}
	self.transportLock.Unlock()
	if transport != nil {
		transport.Close()
	}

	// Keep the derived network-client identity alive until this client's
	// contract-close controls have finished. Removing the identity first makes
	// those controls authenticate with a JWT that the server has already
	// revoked, so every close returns 401 and the server has to reap the open
	// contracts later. Besides leaking cleanup work, that ordering creates a
	// large, window-size-dependent source of database and log noise in the
	// latency simulator.
	//
	// The channel owner cancels the client immediately after this method
	// returns. Retire asynchronously so a slow WebRTC/stream teardown never
	// blocks window replacement. CloseAndWait joins every Client-owned producer
	// of contract-close controls; closing and joining the OOB boundary after
	// that proves all admitted cleanup requests and callbacks are done before
	// RemoveClientArgs revokes the identity. A close report's cleanup retries a
	// transient failure inside its one admitted request, so this join gives each
	// in-flight report its whole ContractManagerSettings.CloseReportRetry budget
	// and no more. These asynchronous owners remain until actually joined, even
	// when CloseAndWait's caller has timed out. Only then does identity removal
	// start its independent finite budget.
	go HandleError(func() {
		if retirementAdmitted {
			defer retirements.finish()
		}
		// A Redis driver may outlive its context. Even a discarded late capture
		// remains this retirement owner's responsibility until it actually exits.
		if captureDone != nil {
			defer func() { <-captureDone }()
		}
		<-client.Done()
		// The generator, not Client, owns this external carrier. Route removal
		// and Close only cancel it; its socket/receive workers may still retain
		// pooled frames (even after the admission claim ends). Join outside
		// every generator lock before publishing retirement completion. Like provider teardown,
		// this asynchronous owner remains until the carrier is actually done;
		// CloseAndWait's caller context bounds waiting, not resource ownership.
		var drainErr error
		if joiningTransport, ok := transport.(interface {
			CloseAndWait(context.Context) error
		}); ok {
			drainErr = joiningTransport.CloseAndWait(context.Background())
		}
		drainErr = errors.Join(drainErr, client.CloseAndWait(context.Background()))
		if clientOob, ok := client.ClientOob().(interface {
			CloseAndWait(context.Context) error
		}); ok {
			drainErr = errors.Join(drainErr, clientOob.CloseAndWait(context.Background()))
		}
		if drainErr != nil {
			self.recordRetirementError("drain", drainErr)
			return
		}
		// A parked identity keeps this client's key, so its next client
		// re-registers the same key instead of appending a signed generation.
		var clientKeySeed []byte
		if clientKeyManager := client.ClientKeyManager(); clientKeyManager != nil {
			clientKeySeed = clientKeyManager.Seed()
		}
		retireTimeout := self.clientStrategy.settings.RequestTimeout
		if retireTimeout < 30*time.Second {
			retireTimeout = 30 * time.Second
		}
		retireCtx, retireCancel := context.WithTimeout(context.Background(), retireTimeout)
		defer retireCancel()

		self.recordRetirementError("identity", self.removeClientArgsAndWait(retireCtx, args, reusable, clientKeySeed, residentRetirement))
	})
}

func (self *ApiMultiClientGenerator) NewClientSettings() *ClientSettings {
	return self.clientSettingsGenerator()
}

// Whether the generator's settings force strict post-quantum identity.
func (self *ApiMultiClientGenerator) requiresPostQuantumIdentity() bool {
	return self.settings != nil && self.settings.RequirePostQuantumIdentity
}

// The encryption settings a new window client runs with. Strict post-quantum
// identity (PQ-IDENTITY.md §3.6) is the client settings' switch, the
// generator settings' switch, or the platform's word on its latest answer to a
// post-quantum request: the rule for when strict starts is the platform's to
// apply. A Required window client made before the word keeps checking every
// listed provider; other modes never check. The settings passed in are never
// modified.
func (self *ApiMultiClientGenerator) windowClientEncryptionSettings(encryption *EncryptionSettings) *EncryptionSettings {
	if encryption == nil || encryption.Mode != EncryptionModeRequired || encryption.RequirePostQuantumIdentity ||
		!(self.requiresPostQuantumIdentity() || self.platformPostQuantumIdentity.Load()) {
		return encryption
	}
	// a copy: a generator may share the settings it hands out
	strict := *encryption
	strict.RequirePostQuantumIdentity = true
	return &strict
}

// ClientReadTimeout reads the same copied settings used to construct this
// client's platform carrier (and reused by migration generations). The
// transport's setting, not a second MultiClient default, owns H1 liveness.
func (self *ApiMultiClientGenerator) ClientReadTimeout(client *Client) (time.Duration, bool) {
	self.transportLock.Lock()
	defer self.transportLock.Unlock()
	state := self.transports[client]
	if state == nil || state.settings == nil {
		return 0, false
	}
	return state.settings.ReadTimeout, true
}

// Implements MultiClientGeneratorCarrierRedial: closes the client's platform
// connection and dials again at once, as a network change does
// (PlatformTransport.Kick). False for a client this generator does not track
// or whose transport cannot be kicked. Kick does not block, so it runs
// outside transportLock.
func (self *ApiMultiClientGenerator) RedialClientCarrier(client *Client) bool {
	kickable := func() interface{ Kick() } {
		self.transportLock.Lock()
		defer self.transportLock.Unlock()
		state := self.transports[client]
		if state == nil || state.current == nil {
			return nil
		}
		transport, _ := state.current.(interface{ Kick() })
		return transport
	}()
	if kickable == nil {
		return false
	}
	kickable.Kick()
	return true
}

// ClientMayHaveConnected implements MultiClientGeneratorCarrierWitness:
// whether a platform transport of the client may have registered, and so
// carried it to a provider. False only for a client this generator still
// tracks whose every transport generation so far never registered, as one
// waiting for a slot of its carrier budget never does: the same proof a
// discovery identity's reuse rests on (RemoveClientWithArgs). A client it does
// not track may have connected.
func (self *ApiMultiClientGenerator) ClientMayHaveConnected(client *Client) bool {
	self.transportLock.Lock()
	defer self.transportLock.Unlock()
	state := self.transports[client]
	if state == nil {
		return true
	}
	return state.replacedMayHaveConnected || windowTransportMayHaveConnected(state.current)
}

// An exit setup admitted against the API share's setup room before it began
// (ApiMultiClientGenerator.admitClientSetup): its memory, which covers the
// setup's requests, and its end, which gives the room back once the setup has
// ended.
type clientSetupAdmission struct {
	memory *apiRequestMemory
	end    func()
}

type clientSetupAdmissionKey struct{}

// ctx with an admitted setup, which the setup's generator takes in place of
// admitting it again (beginClientSetup). Nil leaves ctx as it is.
func withClientSetupAdmission(ctx context.Context, admission *clientSetupAdmission) context.Context {
	if admission == nil {
		return ctx
	}
	return context.WithValue(ctx, clientSetupAdmissionKey{}, admission)
}

func clientSetupAdmissionFrom(ctx context.Context) *clientSetupAdmission {
	admission, _ := ctx.Value(clientSetupAdmissionKey{}).(*clientSetupAdmission)
	return admission
}

// Admits one exit setup against the API share's setup room, at
// ExitSetupMemoryByteCount, waiting its turn within ctx and holding nothing
// of the share while it waits (net_http_api_memory.go). The window admits a
// setup this way before its setup deadline starts
// (newMultiClientChannelClient), so a setup that waited its turn has its
// whole deadline: at the iOS 512-KiB share one setup runs at a time, and the
// sixth of six used to wait past its deadline in line (owner 2026-12-19: one
// at a time, fair deadline). A service refresh's args can carry an H1 socket
// dialed ahead (prepareReplacementH1), which waits with the setup: for at
// most the strategy's HandshakeTimeout, after which it is closed and the
// setup dials its own, and its carrier claim leaves the H1s their room. An
// error, with nothing held, when ctx ended first.
func (self *ApiMultiClientGenerator) admitClientSetup(ctx context.Context) (*clientSetupAdmission, error) {
	_, memory, end, err := self.clientStrategy.beginApiOperation(ctx, self.settings.ExitSetupMemoryByteCount, apiOperationAdmitted)
	if err != nil {
		return nil, err
	}
	return &clientSetupAdmission{memory: memory, end: end}, nil
}

// The memory of a setup made within callCtx: the admission its caller made
// when callCtx carries one, which the caller ends, or else one admitted now
// within callCtx, which the returned end ends.
func (self *ApiMultiClientGenerator) beginClientSetup(callCtx context.Context) (*apiRequestMemory, func(), error) {
	if admission := clientSetupAdmissionFrom(callCtx); admission != nil {
		return admission.memory, func() {}, nil
	}
	_, memory, end, err := self.clientStrategy.beginApiOperation(callCtx, self.settings.ExitSetupMemoryByteCount, apiOperationAdmitted)
	if err != nil {
		return nil, nil, err
	}
	return memory, end, nil
}

func (self *ApiMultiClientGenerator) NewClient(
	ctx context.Context,
	args *MultiClientGeneratorClientArgs,
	clientSettings *ClientSettings,
) (*Client, error) {
	return self.NewClientContext(ctx, ctx, args, clientSettings)
}

// NewClientContext implements MultiClientGeneratorContext. ctx owns the
// successfully-created client; callCtx only bounds setup. Keeping them
// separate avoids the subtle failure where a setup deadline later cancels an
// otherwise healthy long-lived client.
func (self *ApiMultiClientGenerator) NewClientContext(
	ctx context.Context,
	callCtx context.Context,
	args *MultiClientGeneratorClientArgs,
	clientSettings *ClientSettings,
) (*Client, error) {
	if args.h1Preparation != nil {
		defer args.h1Preparation.cancelIfUnowned()
	}
	if !self.transportCreation.begin() {
		return nil, errors.New("platform transport creation is closed")
	}
	defer self.transportCreation.end()
	// The setup's memory in the device's connect ledger: admitted, its room
	// waited for before the setup's deadline began when its caller admitted it
	// (newMultiClientChannelClient), and held until it ends. It covers the
	// window client's registrations below (net_http_api_memory.go).
	setupMemory, endSetupMemory, err := self.beginClientSetup(callCtx)
	if err != nil {
		return nil, err
	}
	defer endSetupMemory()
	clientOob := self.newClientOob(ctx, args.ClientAuth.ByJwt)
	if setupMemory != nil {
		clientOob.api.coverRequests(setupMemory)
		defer clientOob.api.coverRequests(nil)
	}
	if 0 < len(args.clientKeySeed) {
		// a reused identity keeps its registered key; the settings are this
		// client's own copy
		clientSettings.ClientKeySeed = bytes.Clone(args.clientKeySeed)
	}
	// window clients are the non-provider client connections that measure
	// transport delay (DELAY.md D3)
	clientSettings.TransportDelay = self.settings.TransportDelay
	// A window client is the consumer of its relationship: its provider seals
	// Opportunistic and checks it with Ed25519 alone, so no peer reads its
	// post-quantum key. Leaving the key off keeps the 7.3 KB binding and its
	// ML-DSA signing out of the registration a required client waits for below
	// (PQ-IDENTITY.md §3.1). The window client still checks its provider's
	// post-quantum identity under Required.
	clientSettings.SkipPostQuantumKeyPublication = true
	// A client whose sessions are required (a post-quantum window client)
	// seals its traffic from the first application byte, and the provider can
	// open it only with this client's identity key: from the contract the
	// platform issues it or from its /key/<client_id> fetch, and both read the
	// platform's processed registration. So setup waits for that registration
	// below, as the capability probe's clients do (server
	// qualityprobe/providertunnel). Without the wait the provider resolves no
	// key for a client minted moments ago, drops every sealed frame unacked,
	// and the window fails a healthy candidate (2026-11-15: post-quantum
	// windows found peers and failed every one).
	if clientSettings.EncryptionSettings != nil && clientSettings.EncryptionSettings.Mode == EncryptionModeRequired {
		clientSettings.ClientKeyRegistrationRequired = true
	}
	clientSettings.EncryptionSettings = self.windowClientEncryptionSettings(clientSettings.EncryptionSettings)
	client := NewClient(ctx, args.ClientId, clientOob, clientSettings)
	// the Date of the window client's control answers measures the clock its
	// contracts are judged on
	clientOob.SetPlatformClock(client.PlatformClock())
	settings := self.newPlatformTransportSettings()
	settings.TransportDelay = self.settings.TransportDelay
	// propagate so the client-level logger covers the platform transport
	settings.Log = client.Log()
	if args.P2pOnly {
		settings.TransportGenerator = func() (sendTransport Transport, receiveTransport Transport) {
			// only use the platform transport for control
			sendTransport = NewSendClientTransport(DestinationId(ControlId))
			receiveTransport = NewReceiveGatewayTransport()
			return
		}
	}
	// the counter is installed on the per-client settings before the first
	// transport is built, so every generation this client ever gets -- the
	// first and every migration replacement, which reuse these settings --
	// publishes its extender addresses through the same monitor (K1)
	extenderIpsMonitor := NewMonitorValue[uint64](0)
	settings.ExtenderIpsMonitor = extenderIpsMonitor
	// one move memory for every generation of this client: the moves it has
	// seen, and the target its reconnects prefer after a move (D10)
	residentMoveTracker := NewResidentMoveTracker()
	settings.ResidentMoveTracker = residentMoveTracker
	// the settings are reused by every migration generation, so a refusal on
	// any of them marks the identity
	authorizationClosed := settings.AuthorizationClosed
	settings.AuthorizationClosed = func(cause AuthorizationCloseCause) {
		self.noteWindowCredentialRefused(client, cause)
		if authorizationClosed != nil {
			authorizationClosed(cause)
		}
	}
	// a pinned stay's client dials through its own strategy, which lives as
	// long as the client (K10)
	var pinnedStrategy *ClientStrategy
	if hint := args.transportHint; hint != nil && hint.ExtenderIp.IsValid() {
		pinnedStrategy = self.clientStrategy.newPinnedExtenderClientStrategy(client.Ctx(), hint.ExtenderIp)
	}
	initialSettings := *settings
	_, _, preparationPolicyVersion := self.platformTransportPolicy()
	if args.h1PreparationPolicyVersion == preparationPolicyVersion {
		initialSettings.h1Preparation = args.h1Preparation
	}
	transport, _, policyVersion := self.createPlatformTransport(client, args.ClientAuth, &initialSettings, pinnedStrategy)
	auth := *args.ClientAuth
	self.transportLock.Lock()
	if self.transports == nil {
		self.transports = map[*Client]*apiWindowClientTransport{}
	}
	if len(self.transports) == 0 {
		self.transportIdle = make(chan struct{})
	}
	self.transports[client] = &apiWindowClientTransport{
		createTime:          time.Now(),
		current:             transport,
		settings:            settings,
		auth:                auth,
		initializing:        true,
		policyVersion:       policyVersion,
		extenderIpsMonitor:  extenderIpsMonitor,
		residentMoveTracker: residentMoveTracker,
		pinnedStrategy:      pinnedStrategy,
	}
	self.transportLock.Unlock()
	// Enable return traffic for this client and block until the platform has
	// committed the provide secret. The companion (Stream) contract on the return
	// path is verified against this secret, so using the client before it is
	// registered races and fails verification ("Contract verification failed").
	// The oob ack means the secret is committed (an in-band control ack only
	// means the message was delivered, not processed).
	// Network is also enabled so a same-network provider can return traffic
	// under the network relationship (no companion contract), which the
	// provider echoes for network-mode flows. Cross-network providers continue
	// to use the companion (Stream) return path.
	provideAck := make(chan error, 1)
	client.ContractManager().LoadProvideSecretKeys(args.provideSecretKeys)
	client.ContractManager().SetProvideModesWithReturnTrafficWithOobAckCallback(
		map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		},
		func(err error) {
			select {
			case provideAck <- err:
			default:
			}
		},
	)
	provideTimeout := clientSettings.ControlPingTimeout
	if provideTimeout <= 0 {
		provideTimeout = self.settings.ProvideRegistrationTimeout
	}
	if provideTimeout <= 0 {
		provideTimeout = DefaultApiMultiClientGeneratorSettings().ProvideRegistrationTimeout
	}
	provideTimer := time.NewTimer(provideTimeout)
	defer provideTimer.Stop()
	// A constructed client owns joined retirement even when registration
	// fails. The window must not revoke its args again before that drain.
	failSetup := func(err error) (*Client, error) {
		if credentialRefusedSetupError(err) {
			self.noteWindowCredentialRefused(client, AuthorizationCloseRejected)
		}
		self.RemoveClientWithArgs(client, args)
		client.Cancel()
		return nil, &multiClientSetupError{err: &localControlRegistrationError{err: err}, argsOwned: true}
	}
	select {
	case err := <-provideAck:
		if err != nil {
			return failSetup(err)
		}
	case <-provideTimer.C:
		return failSetup(fmt.Errorf("provide secret registration timed out"))
	case <-callCtx.Done():
		return failSetup(callCtx.Err())
	case <-ctx.Done():
		return failSetup(ctx.Err())
	}
	// A transport delivery ack does not prove the platform has published the
	// identity key that the provider needs to authenticate this client's proof.
	// Keep setup owned by callCtx until the processed registration completes.
	if clientSettings.ClientKeyRegistrationRequired {
		keyManager := client.ClientKeyManager()
		var registrationErr error
		if keyManager == nil {
			registrationErr = errors.New("client key manager is unavailable")
		} else {
			registrationErr = keyManager.WaitForRegistration(callCtx)
		}
		if registrationErr != nil {
			return failSetup(fmt.Errorf("client key registration: %w", registrationErr))
		}
	}
	self.transportLock.Lock()
	if state := self.transports[client]; state != nil {
		state.initializing = false
	}
	self.transportLock.Unlock()
	// the window's mode policy never applies to a pinned client
	_, _, currentPolicyVersion := self.platformTransportPolicy()
	if policyVersion != currentPolicyVersion && pinnedStrategy == nil {
		self.MigrateClientTransport(client, nil, time.Now())
	}
	return client, nil
}

func (self *ApiMultiClientGenerator) newPlatformTransportSettings() *PlatformTransportSettings {
	generatedSettings := DefaultPlatformTransportSettings()
	if self.settings.PlatformTransportSettingsGenerator != nil {
		if candidate := self.settings.PlatformTransportSettingsGenerator(); candidate != nil {
			generatedSettings = candidate
		}
	}
	// The generator may return shared fixture state. Window-specific changes
	// must not mutate it or race another window.
	value := *generatedSettings
	if self.settings.PlatformTransportSettingsGenerator == nil || value.PlatformTransportBudget == nil {
		value.PlatformTransportBudget = self.defaultPlatformTransportBudget
	}
	return &value
}

func (self *ApiMultiClientGenerator) createPlatformTransport(
	client *Client,
	auth *ClientAuth,
	settings *PlatformTransportSettings,
	pinnedStrategy *ClientStrategy,
) (apiWindowPlatformTransport, TransportMode, uint64) {
	targetMode, modePreferences, policyVersion := self.platformTransportPolicy()
	clientStrategy := self.clientStrategy
	if pinnedStrategy != nil {
		// a pinned stay dials H1 through its extender only: the window's mode
		// policy does not apply, since only H1 runs through an extender (K10)
		targetMode = TransportModeH1
		modePreferences = nil
		clientStrategy = pinnedStrategy
	}
	settingsValue := *settings
	if modePreferences != nil {
		settingsValue.ModePreferences = maps.Clone(modePreferences)
	}
	effectiveSettings := &settingsValue
	var transport apiWindowPlatformTransport
	if self.platformTransportStrategyForTest != nil {
		self.platformTransportStrategyForTest(client, clientStrategy)
	}
	if self.newPlatformTransport != nil {
		transport = self.newPlatformTransport(client, auth, targetMode, effectiveSettings)
	} else {
		transport = NewPlatformTransportWithTargetMode(
			client.Ctx(),
			clientStrategy,
			client.RouteManager(),
			self.platformUrl,
			auth,
			targetMode,
			effectiveSettings,
		)
	}
	if self.settings.PlatformTransportCreated != nil {
		if platformTransport, ok := transport.(*PlatformTransport); ok {
			self.settings.PlatformTransportCreated(client, platformTransport)
		}
	}
	return transport, targetMode, policyVersion
}

// A migration owns the carrier it unlinks, not just its indexed replacement.
// Close cancels socket workers but does not prove their buffers and callbacks
// have unwound. Keep that retirement in the already-admitted migration worker
// so generator/DeviceLocal joins cannot overlook an old generation. Call only
// outside transport/policy locks. Make-before-break publishes its replacement
// before retiring the old carrier; failed replacements are simply discarded.
// The join caller's deadline never abandons resource ownership.
func closeApiWindowPlatformTransportAndWait(transport apiWindowPlatformTransport) {
	transport.Close()
	if joining, ok := transport.(interface {
		CloseAndWait(context.Context) error
	}); ok {
		_ = joining.CloseAndWait(context.Background())
	}
}

// MigrateClientTransport implements MultiClientGeneratorTransportMigrator: a
// migrate by name, which is a drain and every policy change.
// The call is deliberately non-blocking: server jitter, connect waiting, and
// handoff happen off the receive path. A duplicate frame while one migration
// is pending is ignored, bounding overlap to one replacement per client.
func (self *ApiMultiClientGenerator) MigrateClientTransport(
	client *Client,
	args *MultiClientGeneratorClientArgs,
	migrateTime time.Time,
) {
	self.migrateClientTransport(client, migrateTime, nil)
}

// MoveClientTransport implements MultiClientGeneratorTransportMover
// (server/connect/MOVE.md §5.2). A drain, a client that does not honor
// moves, and a compulsory move no carrier can use a target for migrate by
// name exactly as MigrateClientTransport does. Otherwise the replacement
// dials the move's target with the platform hostname kept for TLS and HTTP,
// make-before-break. A repeated move id is dropped. An advisory move is
// declined by the rules of PlanResidentMove, while a move is in progress,
// and when the memory budget cannot hold the replacement beside the old
// carrier; each decline and each failed move sends one ResidentMoveResult.
// Non-blocking, like MigrateClientTransport.
func (self *ApiMultiClientGenerator) MoveClientTransport(
	client *Client,
	args *MultiClientGeneratorClientArgs,
	move *ResidentMove,
) {
	if move == nil {
		return
	}
	self.migrateClientTransport(client, move.MigrateTime, move)
}

// The one migration entry. `move` is nil for a migrate by name.
func (self *ApiMultiClientGenerator) migrateClientTransport(
	client *Client,
	migrateTime time.Time,
	move *ResidentMove,
) {
	if !self.transportCreation.begin() {
		return
	}
	async := false
	defer func() {
		if !async {
			self.transportCreation.end()
		}
	}()
	// a decline is reported once the locks are released. The send never
	// waits, so the receive path that delivered the move is not held.
	var declineReport *protocol.ResidentMoveResult
	defer func() {
		if declineReport != nil {
			self.sendResidentMoveResult(client, declineReport)
		}
	}()
	self.transportLock.Lock()
	state := self.transports[client]
	if state == nil {
		self.transportLock.Unlock()
		return
	}
	moving := move.Moving() && state.settings != nil && state.settings.EnableMove
	var residentMoveTracker *ResidentMoveTracker
	if moving {
		residentMoveTracker = state.residentMoveTrackerWithLock()
		if !residentMoveTracker.AdmitMoveId(*move.MoveId, state.settings.MoveIdDedupeCount) {
			// a repeat of a move this client already handled
			self.transportLock.Unlock()
			return
		}
	}
	if state.initializing || state.migrating {
		self.transportLock.Unlock()
		if moving && move.Advisory() {
			declineReport = NewResidentMoveDeclined(
				*move.MoveId,
				protocol.ResidentMoveReason_ResidentMoveReasonMoveInProgress,
				0,
			)
		}
		return
	}
	current := state.current
	settings := state.settings
	auth := state.auth
	// a migration keeps a pinned client on its extender (K10)
	pinnedStrategy := state.pinnedStrategy
	if !moving {
		state.migrating = true
	}
	self.transportLock.Unlock()

	var movePlan *ResidentMovePlan
	if moving {
		// the plan reads the live carrier, so it is made with no lock held;
		// a decline leaves the state untouched
		movePlan = PlanResidentMove(
			move,
			[]ResidentMoveTransport{windowResidentMoveTransport(current)},
			settings,
			residentMoveTracker,
			time.Now(),
		)
		if movePlan.Declined {
			declineReport = NewResidentMoveDeclined(*move.MoveId, movePlan.DeclineReason, movePlan.DeclineIpFamily)
			return
		}
		admitted := func() bool {
			self.transportLock.Lock()
			defer self.transportLock.Unlock()
			if self.transports[client] != state || state.current != current ||
				state.initializing || state.migrating {
				return false
			}
			state.migrating = true
			return true
		}()
		if !admitted {
			if move.Advisory() {
				declineReport = NewResidentMoveDeclined(
					*move.MoveId,
					protocol.ResidentMoveReason_ResidentMoveReasonMoveInProgress,
					0,
				)
			}
			return
		}
	}

	// A failed replacement releases before its close/join. Its deferred
	// cleanup must not release a successor admitted during that join.
	releaseMigration := sync.OnceFunc(func() {
		self.transportLock.Lock()
		defer self.transportLock.Unlock()
		if self.transports[client] == state {
			state.migrating = false
		}
	})
	async = true
	go HandleError(func() {
		defer self.transportCreation.end()
		defer func() {
			releaseMigration()
			_, _, currentPolicyVersion := self.platformTransportPolicy()
			stalePolicy := false
			self.transportLock.Lock()
			if self.transports[client] == state {
				stalePolicy = state.policyVersion != currentPolicyVersion && state.pinnedStrategy == nil
			}
			self.transportLock.Unlock()
			if stalePolicy {
				self.MigrateClientTransport(client, nil, time.Now())
			}
		}()

		maxScheduleDelay := self.settings.MigrateMaxScheduleDelay
		if maxScheduleDelay <= 0 {
			maxScheduleDelay = DefaultApiMultiClientGeneratorSettings().MigrateMaxScheduleDelay
		}
		now := time.Now()
		if latest := now.Add(maxScheduleDelay); latest.Before(migrateTime) {
			migrateTime = latest
		}
		if wait := time.Until(migrateTime); 0 < wait {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-client.Ctx().Done():
				return
			case <-timer.C:
			}
		}

		// Recheck ownership after the scheduled wait. The client might have
		// been removed while its migration was merely pending.
		self.transportLock.Lock()
		stillCurrent := self.transports[client] == state && state.current == current
		self.transportLock.Unlock()
		if !stillCurrent {
			return
		}

		if movePlan != nil && movePlan.Dial != nil {
			self.moveWindowTransport(client, state, current, settings, auth, pinnedStrategy, movePlan.Dial, move, residentMoveTracker, releaseMigration)
			return
		}

		next, _, nextPolicyVersion := self.createPlatformTransport(client, &auth, settings, pinnedStrategy)
		brokeBeforeMake := false
		if nextPlatform, ok := next.(*PlatformTransport); ok {
			if currentPlatform, ok := current.(*PlatformTransport); ok &&
				!nextPlatform.CanMakeBeforeBreakFrom(currentPlatform) {
				if nextPlatform.h1BudgetReservation != nil || currentPlatform.h1BudgetReservation != nil {
					// A retiring replacement may still own the bounded H1 handoff.
					// Capacity refusal must leave the live carrier usable.
					releaseMigration()
					closeApiWindowPlatformTransportAndWait(next)
					return
				}
				// Two full H3 claims can exceed the platform memory cap. Recheck
				// ownership before releasing the old carrier.
				self.transportLock.Lock()
				stillCurrent := self.transports[client] == state && state.current == current
				self.transportLock.Unlock()
				if !stillCurrent {
					closeApiWindowPlatformTransportAndWait(next)
					return
				}
				closeApiWindowPlatformTransportAndWait(current)
				brokeBeforeMake = true
			}
		}
		connectTimeout := self.migrateConnectTimeout()
		connectTimer := time.NewTimer(connectTimeout)
		defer connectTimer.Stop()
		for !next.IsConnected() {
			notify := next.ConnectedNotify()
			// Capture notify before the second state check so a connection
			// transition cannot be missed between the two operations.
			if next.IsConnected() {
				break
			}
			select {
			case <-client.Ctx().Done():
				closeApiWindowPlatformTransportAndWait(next)
				return
			case <-notify:
			case <-connectTimer.C:
				if brokeBeforeMake {
					// The old full-H3 working set was released to respect the
					// memory cap. It is no longer a usable fallback, so install the
					// replacement even if its first dial has not connected yet. The
					// PlatformTransport owns its reconnect loop and will continue
					// trying under the requested policy.
					swapped := false
					self.transportLock.Lock()
					if self.transports[client] == state && state.current == current {
						state.replacedMayHaveConnected = state.replacedMayHaveConnected || windowTransportMayHaveConnected(current)
						state.current = next
						state.policyVersion = nextPolicyVersion
						swapped = true
					}
					self.transportLock.Unlock()
					if !swapped {
						closeApiWindowPlatformTransportAndWait(next)
						return
					}
					state.noteExtenderIpsChanged()
					return
				}
				// Keep the old transport: it is still a valid route, and the
				// server's drain excuse/reconnect path remains the backstop. Closing
				// the failed replacement also returns any temporary handoff loan.
				// Release before close so observers may admit a successor; the
				// worker's deferred cleanup cannot release that successor.
				releaseMigration()
				closeApiWindowPlatformTransportAndWait(next)
				return
			}
		}

		swapped := false
		self.transportLock.Lock()
		if self.transports[client] == state && state.current == current {
			state.replacedMayHaveConnected = state.replacedMayHaveConnected || windowTransportMayHaveConnected(current)
			state.current = next
			state.policyVersion = nextPolicyVersion
			swapped = true
		}
		self.transportLock.Unlock()
		if !swapped {
			closeApiWindowPlatformTransportAndWait(next)
			return
		}
		// the addresses a watcher reads come from the current transport, so
		// the replacement itself is a change even when neither transport moved
		state.noteExtenderIpsChanged()
		// Only now break the old route. For the interval between next becoming
		// connected and this close, RouteManager can carry traffic over both.
		if !brokeBeforeMake {
			closeApiWindowPlatformTransportAndWait(current)
		}
	})
}

// Sends one move report from the window client, best effort.
func (self *ApiMultiClientGenerator) sendResidentMoveResult(client *Client, result *protocol.ResidentMoveResult) {
	if self.sendResidentMoveResultForTest != nil {
		self.sendResidentMoveResultForTest(client, result)
	}
	SendResidentMoveResult(client, result)
}

// The bound on a replacement transport connecting: the generator's setting,
// else its default.
func (self *ApiMultiClientGenerator) migrateConnectTimeout() time.Duration {
	if connectTimeout := self.settings.MigrateConnectTimeout; 0 < connectTimeout {
		return connectTimeout
	}
	return DefaultApiMultiClientGeneratorSettings().MigrateConnectTimeout
}

// Runs one move whose replacement dials targets (MOVE.md §5.2), on the
// migration worker after the migrate time. Make-before-break: the old carrier
// closes only after the replacement resolved. A strict (advisory) move
// resolves when the replacement arrives at its target, fails when every moved
// family's target failed, and otherwise times out; on failure the old carrier
// stays, the failed targets are held and the move reports its failure. A
// compulsory move tries its target once per carrier, then dials by name,
// and resolves when the replacement connects at all, waiting no later than
// the move's close time. A move never breaks before it makes: when the memory
// budget cannot hold the replacement beside the old carrier, an advisory move
// is declined, and a compulsory one keeps the old carrier, which the platform
// closes at the close time, after which its own reconnect runs. A client
// pinned to an extender (K10) builds its replacement with its own strategy,
// as every generation of it does.
func (self *ApiMultiClientGenerator) moveWindowTransport(
	client *Client,
	state *apiWindowClientTransport,
	current apiWindowPlatformTransport,
	settings *PlatformTransportSettings,
	auth ClientAuth,
	pinnedStrategy *ClientStrategy,
	dial *ResidentMoveDial,
	move *ResidentMove,
	residentMoveTracker *ResidentMoveTracker,
	releaseMigration func(),
) {
	// from here on, transports dial as usual: the replacement that stays
	// keeps any preference its arrival recorded
	defer dial.Conclude()
	startTime := time.Now()

	moveSettings := *settings
	moveSettings.ResidentMoveTracker = residentMoveTracker
	moveSettings.ResidentMoveDial = dial
	next, _, nextPolicyVersion := self.createPlatformTransport(client, &auth, &moveSettings, pinnedStrategy)

	if nextPlatform, ok := next.(*PlatformTransport); ok {
		if currentPlatform, ok := current.(*PlatformTransport); ok &&
			!nextPlatform.CanMakeBeforeBreakFrom(currentPlatform) {
			closeApiWindowPlatformTransportAndWait(next)
			if dial.Strict() {
				self.sendResidentMoveResult(client, NewResidentMoveDeclined(
					dial.MoveId(),
					protocol.ResidentMoveReason_ResidentMoveReasonMemoryBudget,
					0,
				))
			}
			return
		}
	}

	connectTimeout := self.migrateConnectTimeout()
	if !move.CloseTime.IsZero() {
		// the platform closes the old carrier at the close time, so waiting
		// past it keeps nothing
		if untilClose := time.Until(move.CloseTime); 0 < untilClose && untilClose < connectTimeout {
			connectTimeout = untilClose
		}
	}
	resolution := dial.Wait(client.Ctx(), next, connectTimeout)
	if resolution == ResidentMoveResolutionCanceled {
		closeApiWindowPlatformTransportAndWait(next)
		return
	}

	// the report of a move that did not arrive at its target. The send never
	// waits; it goes over whichever carrier is current when it is made.
	failureReport := func() *protocol.ResidentMoveResult {
		if failure, ok := dial.Failure(); ok {
			return NewResidentMoveFailed(dial.MoveId(), failure)
		}
		if resolution == ResidentMoveResolutionTimedOut {
			return NewResidentMoveFailed(dial.MoveId(), ResidentMoveFailure{
				Reason:  protocol.ResidentMoveReason_ResidentMoveReasonConnectTimeout,
				Elapsed: time.Since(startTime),
			})
		}
		return nil
	}

	if resolution != ResidentMoveResolutionConnected {
		// Keep the old transport: it is still a valid route. Disarm before
		// closing the replacement, so the close is the definitive "migration
		// released" signal (as the migrate by name does).
		releaseMigration()
		closeApiWindowPlatformTransportAndWait(next)
		if report := failureReport(); report != nil {
			self.sendResidentMoveResult(client, report)
		}
		return
	}

	swapped := false
	func() {
		self.transportLock.Lock()
		defer self.transportLock.Unlock()
		if self.transports[client] == state && state.current == current {
			state.replacedMayHaveConnected = state.replacedMayHaveConnected || windowTransportMayHaveConnected(current)
			state.current = next
			state.policyVersion = nextPolicyVersion
			swapped = true
		}
	}()
	if !swapped {
		closeApiWindowPlatformTransportAndWait(next)
		return
	}
	state.noteExtenderIpsChanged()
	if dial.Arrived() {
		residentMoveTracker.NoteMoved(time.Now())
	}
	// Only now break the old route. For the interval between next becoming
	// connected and this close, RouteManager can carry traffic over both.
	closeApiWindowPlatformTransportAndWait(current)
	if !dial.Arrived() {
		// a compulsory move that connected by name: a target that failed is
		// still reported
		if report := failureReport(); report != nil {
			self.sendResidentMoveResult(client, report)
		}
	}
}

// Bumps the per-client change counter, which is how a transport swap reaches
// a watcher subscribed across generations. A state built by a test fixture
// without a counter changes nothing.
func (self *apiWindowClientTransport) noteExtenderIpsChanged() {
	if self.extenderIpsMonitor == nil {
		return
	}
	self.extenderIpsMonitor.Update(func(count uint64) uint64 {
		return count + 1
	})
}

// ClientExtenderIps implements MultiClientGeneratorWithExtenderIps: the
// extenders carrying this client's live platform transport, with the change
// channel armed immediately before the read (K1). A client with no transport
// -- removed, or a fixture that never installed one -- reports no addresses
// and no channel, which parks its watcher until the client itself ends.
func (self *ApiMultiClientGenerator) ClientExtenderIps(client *Client) ([]netip.Addr, <-chan struct{}) {
	var transport apiWindowPlatformTransport
	var extenderIpsMonitor *MonitorValue[uint64]
	func() {
		self.transportLock.Lock()
		defer self.transportLock.Unlock()
		if state := self.transports[client]; state != nil {
			transport = state.current
			extenderIpsMonitor = state.extenderIpsMonitor
		}
	}()
	if extenderIpsMonitor == nil {
		return nil, nil
	}
	// subscribe, then read: a change in between would otherwise close a
	// channel nobody holds and the watcher would sit on a stale set
	_, change := extenderIpsMonitor.Get()
	source, ok := transport.(interface{ ExtenderIps() []netip.Addr })
	if !ok {
		return nil, change
	}
	return source.ExtenderIps(), change
}

func (self *ApiMultiClientGenerator) FixedDestinationSize() (int, bool) {
	specClientIds := []Id{}
	for _, spec := range self.specs {
		if spec.ClientId != nil {
			specClientIds = append(specClientIds, *spec.ClientId)
		}
	}
	// self.log.Infof("[multi]eval fixed %d/%d\n", len(specClientIds), len(self.specs))
	return len(specClientIds), len(specClientIds) == len(self.specs)
}
