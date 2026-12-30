package connect

import (
	"context"
	// "encoding/json"
	// "encoding/base64"
	// "bytes"
	"fmt"
	// "io"
	// "net"
	// "net/http"
	// "errors"
	// "strings"
	// "github.com/urnetwork/glog/v2026"
	"sync"
	"sync/atomic"
	"time"
)

// FIXME rename to Api
type BringYourApi struct {
	ctx    context.Context
	cancel context.CancelFunc

	clientStrategy *ClientStrategy

	apiUrl string

	// the operations whose POSTs carry an idempotency key: one per call of a
	// keyed route, which lasts the strategy's request budget, as the call did
	// before keys (api_idempotency.go)
	idempotentOperationSettings *IdempotentOperationSettings

	mutex sync.Mutex
	byJwt string

	// the memory of the operation whose requests the api's control requests
	// are, nil for none (coverRequests, net_http_api_memory.go)
	requestOperation atomic.Pointer[apiRequestMemory]
	// the clock each control answer's Date is a sample of (SetPlatformClock)
	platformClock atomic.Pointer[PlatformClock]
}

// func NewBringYourApi(clientStrategy *ClientStrategy, apiUrl string) *BringYourApi {
// 	return NewBringYourApiWithContext(context.Background(), clientStrategy, apiUrl)
// }

func NewBringYourApi(ctx context.Context, clientStrategy *ClientStrategy, apiUrl string) *BringYourApi {
	cancelCtx, cancel := context.WithCancel(ctx)

	return &BringYourApi{
		ctx:            cancelCtx,
		cancel:         cancel,
		clientStrategy: clientStrategy,
		apiUrl:         apiUrl,
		// a call's retries of an outcome that is unknown fit in the request
		// budget its callers bound it by (the multi-client generator's mint),
		// so a call ends when it did before keys
		idempotentOperationSettings: clientStrategy.IdempotentOperationSettings(),
	}
}

// The POST transport of one call whose route deduplicates by idempotency key:
// the call is one operation, with a key of its own, which its requests carry
// while its outcome is unknown, and a caller that calls again starts another
// (api_idempotency.go).
func (self *BringYourApi) idempotentHttpPostRaw() HttpPostRawFunction {
	return NewIdempotentOperation(self.idempotentOperationSettings).HttpPostRaw(func(ctx context.Context, requestUrl string, requestBodyBytes []byte, byJwt string) ([]byte, error) {
		return HttpPostWithStrategyRaw(ctx, self.clientStrategy, requestUrl, requestBodyBytes, byJwt)
	})
}

// Measures the platform's clock into `clock` from the Date of each answer to
// this api's control calls (/connect/control), which every provider makes as
// it registers and as it closes contracts, before it makes any contract of its
// own (platform_clock.go). Nil measures nothing, the default.
func (self *BringYourApi) SetPlatformClock(clock *PlatformClock) {
	self.platformClock.Store(clock)
}

// this gets attached to api calls that need it
func (self *BringYourApi) SetByJwt(byJwt string) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.byJwt = byJwt
}

func (self *BringYourApi) ByJwt() string {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	return self.byJwt
}

func (self *BringYourApi) Close() {
	self.cancel()
}

// Covers the control requests made through the api with memory, an
// operation's memory in its strategy's API share, while the operation runs:
// an exit's setup covers its window client's registrations
// (ApiMultiClientGenerator.NewClientContext, net_http_api_memory.go). A
// request made once the operation has ended reserves its own. Nil covers
// none.
func (self *BringYourApi) coverRequests(memory *apiRequestMemory) {
	self.requestOperation.Store(memory)
}

type AuthLoginCallback ApiCallback[*AuthLoginResult]

// `model.AuthLoginArgs`
type AuthLoginArgs struct {
	UserAuth    string `json:"user_auth,omitempty"`
	AuthJwtType string `json:"auth_jwt_type,omitempty"`
	AuthJwt     string `json:"auth_jwt,omitempty"`
}

// `model.AuthLoginResult`
type AuthLoginResult struct {
	UserName    string                  `json:"user_name,omitempty"`
	UserAuth    string                  `json:"user_auth,omitempty"`
	AuthAllowed []string                `json:"auth_allowed,omitempty"`
	Error       *AuthLoginResultError   `json:"error,omitempty"`
	Network     *AuthLoginResultNetwork `json:"network,omitempty"`
}

// `model.AuthLoginResultError`
type AuthLoginResultError struct {
	SuggestedUserAuth string `json:"suggested_user_auth,omitempty"`
	Message           string `json:"message"`
}

// `model.AuthLoginResultNetwork`
type AuthLoginResultNetwork struct {
	ByJwt string `json:"by_jwt"`
}

// One call is one operation: a request whose answer is lost is retried with
// the call's idempotency key, which mints no second session.
func (self *BringYourApi) AuthLogin(authLogin *AuthLoginArgs, callback AuthLoginCallback) {
	go HandleError(func() {
		HttpPostWithRawFunction(
			self.ctx,
			self.idempotentHttpPostRaw(),
			fmt.Sprintf("%s/auth/login", self.apiUrl),
			authLogin,
			self.ByJwt(),
			&AuthLoginResult{},
			callback,
		)
	})
}

type AuthLoginWithPasswordCallback ApiCallback[*AuthLoginWithPasswordResult]

type AuthLoginWithPasswordArgs struct {
	UserAuth string `json:"user_auth"`
	Password string `json:"password"`
}

type AuthLoginWithPasswordResult struct {
	VerificationRequired *AuthLoginWithPasswordResultVerification `json:"verification_required,omitempty"`
	Network              *AuthLoginWithPasswordResultNetwork      `json:"network,omitempty"`
	Error                *AuthLoginWithPasswordResultError        `json:"error,omitempty"`
}

type AuthLoginWithPasswordResultVerification struct {
	UserAuth string `json:"user_auth"`
}

type AuthLoginWithPasswordResultNetwork struct {
	ByJwt       string `json:"by_jwt,omitempty"`
	NetworkName string `json:"name,omitempty"`
}

type AuthLoginWithPasswordResultError struct {
	Message string `json:"message"`
}

// One call is one operation: a request whose answer is lost is retried with
// the call's idempotency key, which starts no second session and mails an
// unverified account no second code.
func (self *BringYourApi) AuthLoginWithPassword(authLoginWithPassword *AuthLoginWithPasswordArgs, callback AuthLoginWithPasswordCallback) {
	go HandleError(func() {
		HttpPostWithRawFunction(
			self.ctx,
			self.idempotentHttpPostRaw(),
			fmt.Sprintf("%s/auth/login-with-password", self.apiUrl),
			authLoginWithPassword,
			self.ByJwt(),
			&AuthLoginWithPasswordResult{},
			callback,
		)
	})
}

type AuthVerifyCallback ApiCallback[*AuthVerifyResult]

type AuthVerifyArgs struct {
	UserAuth   string `json:"user_auth"`
	VerifyCode string `json:"verify_code"`
}

type AuthVerifyResult struct {
	Network *AuthVerifyResultNetwork `json:"network,omitempty"`
	Error   *AuthVerifyResultError   `json:"error,omitempty"`
}

type AuthVerifyResultNetwork struct {
	ByJwt string `json:"by_jwt"`
}

type AuthVerifyResultError struct {
	Message string `json:"message"`
}

func (self *BringYourApi) AuthVerify(authVerify *AuthVerifyArgs, callback AuthVerifyCallback) {
	go HandleError(func() {
		HttpPostWithStrategy(
			self.ctx,
			self.clientStrategy,
			fmt.Sprintf("%s/auth/verify", self.apiUrl),
			authVerify,
			self.ByJwt(),
			&AuthVerifyResult{},
			callback,
		)
	})
}

type AuthPasswordResetCallback ApiCallback[*AuthPasswordResetResult]

type AuthPasswordResetArgs struct {
	UserAuth string `json:"user_auth"`
}

type AuthPasswordResetResult struct {
	UserAuth string `json:"user_auth"`
}

// Why the server sent no code for a password reset or a verification: a rate
// limit, an address it refuses, or a send that failed or timed out.
// AuthPasswordReset and AuthVerifySend return it as their error.
type AuthVerifySendError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// seconds until a new code can be requested; zero when not known
	RetryAfterSeconds int `json:"retry_after_seconds,omitempty"`
}

func (self *AuthVerifySendError) Error() string {
	return self.Message
}

// What AuthPasswordReset sends: the caller's args, asking for a code the
// server did not send as a coded result (`result_errors`). The server keeps
// that result for the request's idempotency key, so a retry after a lost
// answer gets it. Without it the server answers a failed send 502, which it
// does not keep, and a retry under the key sends another code (owner
// decision, 2026-12-11).
type authPasswordResetRequest struct {
	*AuthPasswordResetArgs
	ResultErrors bool `json:"result_errors"`
}

// The answer to authPasswordResetRequest: the result, or the code not sent.
type authPasswordResetAnswer struct {
	AuthPasswordResetResult
	Error *AuthVerifySendError `json:"error,omitempty"`
}

// One call is one operation: a request whose answer is lost is retried with
// the call's idempotency key, which mails no second code and does not void
// the code the first request mailed. A code the server did not send is the
// call's error, an *AuthVerifySendError, which the server keeps for the key
// like any answer (authPasswordResetRequest).
func (self *BringYourApi) AuthPasswordReset(authPasswordReset *AuthPasswordResetArgs, callback AuthPasswordResetCallback) {
	go HandleError(func() {
		HttpPostWithRawFunction(
			self.ctx,
			self.idempotentHttpPostRaw(),
			fmt.Sprintf("%s/auth/password-reset", self.apiUrl),
			&authPasswordResetRequest{
				AuthPasswordResetArgs: authPasswordReset,
				ResultErrors:          true,
			},
			self.ByJwt(),
			&authPasswordResetAnswer{},
			NewApiCallback(func(answer *authPasswordResetAnswer, err error) {
				switch {
				case err != nil:
					callback.Result(nil, err)
				case answer.Error != nil:
					callback.Result(nil, answer.Error)
				default:
					callback.Result(&answer.AuthPasswordResetResult, nil)
				}
			}),
		)
	})
}

type AuthVerifySendCallback ApiCallback[*AuthVerifySendResult]

type AuthVerifySendArgs struct {
	UserAuth string `json:"user_auth"`
}

type AuthVerifySendResult struct {
	UserAuth string `json:"user_auth"`
}

// What AuthVerifySend sends: the caller's args, asking for a code the server
// did not send as a coded result (`result_errors`), as
// authPasswordResetRequest does.
type authVerifySendRequest struct {
	*AuthVerifySendArgs
	ResultErrors bool `json:"result_errors"`
}

// The answer to authVerifySendRequest: the result, or the code not sent.
type authVerifySendAnswer struct {
	AuthVerifySendResult
	Error *AuthVerifySendError `json:"error,omitempty"`
}

// One call is one operation: a request whose answer is lost is retried with
// the call's idempotency key, which mails no second code. A code the server
// did not send is the call's error, an *AuthVerifySendError, which the server
// keeps for the key like any answer (authVerifySendRequest).
func (self *BringYourApi) AuthVerifySend(authVerifySend *AuthVerifySendArgs, callback AuthVerifySendCallback) {
	go HandleError(func() {
		HttpPostWithRawFunction(
			self.ctx,
			self.idempotentHttpPostRaw(),
			fmt.Sprintf("%s/auth/verify-send", self.apiUrl),
			&authVerifySendRequest{
				AuthVerifySendArgs: authVerifySend,
				ResultErrors:       true,
			},
			self.ByJwt(),
			&authVerifySendAnswer{},
			NewApiCallback(func(answer *authVerifySendAnswer, err error) {
				switch {
				case err != nil:
					callback.Result(nil, err)
				case answer.Error != nil:
					callback.Result(nil, answer.Error)
				default:
					callback.Result(&answer.AuthVerifySendResult, nil)
				}
			}),
		)
	})
}

type AuthNetworkClientCallback ApiCallback[*AuthNetworkClientResult]

type AuthNetworkClientArgs struct {
	ClientId       *Id    `json:"client_id,omitempty"`
	SourceClientId *Id    `json:"source_client_id,omitempty"`
	Description    string `json:"description"`
	DeviceSpec     string `json:"device_spec"`
}

type AuthNetworkClientResult struct {
	ByClientJwt string                  `json:"by_client_jwt,omitempty"`
	Error       *AuthNetworkClientError `json:"error,omitempty"`
}

type AuthNetworkClientError struct {
	// can be a hard limit or a rate limit
	ClientLimitExceeded bool `json:"client_limit_exceeded"`
	// the network is at its PLAN's limit for concurrent connected clients, rather
	// than a hard cap. The client should prompt the user to upgrade (or, for an
	// agent, pay inline over x402 -- a request that asks with `X-UR-X402: 1` is
	// answered 402 with payment terms instead). Distinct from
	// ClientLimitExceeded, which no upgrade can lift.
	UpgradeRequired bool   `json:"upgrade_required,omitempty"`
	Message         string `json:"message"`
}

// One call is one operation: a request whose answer is lost is retried with
// the call's idempotency key, which mints no second client.
func (self *BringYourApi) AuthNetworkClient(authNetworkClient *AuthNetworkClientArgs, callback AuthNetworkClientCallback) {
	go HandleError(func() {
		HttpPostWithRawFunction(
			self.ctx,
			self.idempotentHttpPostRaw(),
			fmt.Sprintf("%s/network/auth-client", self.apiUrl),
			authNetworkClient,
			self.ByJwt(),
			&AuthNetworkClientResult{},
			callback,
		)
	})
}

func (self *BringYourApi) AuthNetworkClientSync(authNetworkClient *AuthNetworkClientArgs) (*AuthNetworkClientResult, error) {
	return self.AuthNetworkClientSyncWithCtx(self.ctx, authNetworkClient)
}

// AuthNetworkClientSyncWithCtx is the caller-bounded form used by multi-client
// maintenance. The ordinary API context owns the generator lifetime; this
// narrower context prevents one auth request from parking destination
// enumeration indefinitely.
func (self *BringYourApi) AuthNetworkClientSyncWithCtx(ctx context.Context, authNetworkClient *AuthNetworkClientArgs) (result *AuthNetworkClientResult, err error) {
	ctx, observation := beginAuthRequestObservation(ctx, self.ctx)
	defer func() { observation.finish(result, err) }()
	if authNetworkClient != nil && authNetworkClient.ClientId == nil && authNetworkClient.SourceClientId != nil {
		operation := &verifiedHttpOperation{
			strategy:       self.clientStrategy,
			endpoint:       authNetworkClientHttpEndpoint,
			sourceClientId: *authNetworkClient.SourceClientId,
		}
		ctx = context.WithValue(ctx, authNetworkClientHttpOperationKey{}, operation)
		defer func() {
			operation.finish(err == nil && result != nil && result.Error == nil && result.ByClientJwt != "")
		}()
	}
	// one call is one operation: its key covers the transport's resends and
	// its retries while the outcome is unknown
	return HttpPostWithRawFunction(
		ctx,
		self.idempotentHttpPostRaw(),
		fmt.Sprintf("%s/network/auth-client", self.apiUrl),
		authNetworkClient,
		self.ByJwt(),
		&AuthNetworkClientResult{},
		NewNoopApiCallback[*AuthNetworkClientResult](),
	)
}

type RemoveNetworkClientCallback ApiCallback[*RemoveNetworkClientResult]

type RemoveNetworkClientArgs struct {
	ClientId Id `json:"client_id"`
}

type RemoveNetworkClientResult struct {
	Error *RemoveNetworkClientError `json:"error"`
}

type RemoveNetworkClientError struct {
	Message string `json:"message"`
}

func (self *BringYourApi) RemoveNetworkClient(removeNetworkClient *RemoveNetworkClientArgs, callback RemoveNetworkClientCallback) {
	go HandleError(func() {
		HttpPostWithStrategy(
			self.ctx,
			self.clientStrategy,
			fmt.Sprintf("%s/network/remove-client", self.apiUrl),
			removeNetworkClient,
			self.ByJwt(),
			&RemoveNetworkClientResult{},
			callback,
		)
	})
}

func (self *BringYourApi) RemoveNetworkClientSync(removeNetworkClient *RemoveNetworkClientArgs) (*RemoveNetworkClientResult, error) {
	return HttpPostWithStrategy(
		self.ctx,
		self.clientStrategy,
		fmt.Sprintf("%s/network/remove-client", self.apiUrl),
		removeNetworkClient,
		self.ByJwt(),
		&RemoveNetworkClientResult{},
		NewNoopApiCallback[*RemoveNetworkClientResult](),
	)
}

type ProviderSpec struct {
	LocationId      *Id  `json:"location_id,omitempty"`
	LocationGroupId *Id  `json:"location_group_id,omitempty"`
	ClientId        *Id  `json:"client_id,omitempty"`
	BestAvailable   bool `json:"best_available,omitempty"`
	// TransportHint coerces the transports of a fixed `ClientId` spec, a
	// pinned stay (EXTENDER.md K10). Client-side only: never sent, and not part
	// of the spec fingerprint.
	TransportHint *TransportHint `json:"-"`
}

// LocationCoordinates is a wgs84 point. Zero is a valid coordinate — absence
// is expressed by a nil *LocationCoordinates, never by (0, 0).
type LocationCoordinates struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// ProviderLocation is the location of a provider client as reported by
// find-providers2. Immutable after construction: it is shared by value-copied
// `DestinationStats` and monitor `ProviderEvent`s without locking.
type ProviderLocation struct {
	Country           string               `json:"country,omitempty"`
	CountryCode       string               `json:"country_code,omitempty"`
	Region            string               `json:"region,omitempty"`
	City              string               `json:"city,omitempty"`
	CountryLocationId *Id                  `json:"country_location_id,omitempty"`
	RegionLocationId  *Id                  `json:"region_location_id,omitempty"`
	CityLocationId    *Id                  `json:"city_location_id,omitempty"`
	RegionCoordinates *LocationCoordinates `json:"region_coordinates,omitempty"`
	CityCoordinates   *LocationCoordinates `json:"city_coordinates,omitempty"`
}

type FindProviders2Callback ApiCallback[*FindProviders2Result]

type FindProviders2Args struct {
	Specs               []*ProviderSpec `json:"specs"`
	Count               int             `json:"count"`
	ExcludeClientIds    []Id            `json:"exclude_client_ids"`
	ExcludeDestinations [][]Id          `json:"exclude_destinations,omitempty"`
	RankMode            string          `json:"rank_mode"`
	ForceMinimum        bool            `json:"force_minimum,omitempty"`
	// IpFamily filters providers by proven address family. Empty means
	// v4-capable, which is every provider an older server knows, so an older
	// client keeps today's behavior. See ip_family.go.
	IpFamily IpFamilyFilter `json:"ip_family,omitempty"`
	// Asks only for providers whose latest provide advertised post-quantum
	// encryption sessions (`Provide.post_quantum_encryption`); a provider that
	// never advertised it, as every provider before the field did not, is left
	// out. A client whose window clients require end-to-end encryption asks
	// with `RequireModernProvider` instead and leaves this unset. An older
	// server ignores it.
	PostQuantumEncryption bool `json:"post_quantum_encryption,omitempty"`
	// Keeps only modern providers in every draw, providers named by a
	// `ClientId` spec included, except a named provider in the caller's own
	// network. A provider is modern when the platform's probe measured it
	// negotiating end-to-end post-quantum encryption with resizable transfer
	// windows; no provider is modern by its own declaration. The caller's own
	// devices are answered without the requirement, since the probe cannot
	// reach a device that provides only to its network; the window client
	// still requires the sealed session with it. A client whose window
	// clients require end-to-end encryption sets it. With neither this nor
	// `PostQuantumEncryption` set, the request is the capability-blind
	// discovery of an older client. An older server ignores it.
	RequireModernProvider bool `json:"require_modern_provider,omitempty"`
	// Keeps only providers the platform lists with a post-quantum identity key
	// (`/key/<client_id>` `post_quantum_key`, PQ-IDENTITY.md §3.6), providers
	// named by a `ClientId` spec included, whatever the platform's own strict
	// rule says. Sent beside `RequireModernProvider` by a window generator whose
	// settings force strict post-quantum mode
	// (`ApiMultiClientGeneratorSettings.RequirePostQuantumIdentity`).
	// The platform answers `RequireModernProvider` requests the same way once
	// its strict rule starts (`FindProviders2Result.PostQuantumIdentityStrict`).
	// An older server ignores it, and the window clients still refuse unlisted
	// peers.
	RequirePostQuantumIdentity bool `json:"require_post_quantum_identity,omitempty"`
	// Asks for the requested targets only: the client's opt-out of nearby
	// locations. Unset, as before the field, a city or region target the
	// platform holds no admitted provider for, or whose every provider
	// `ExcludeClientIds` rules out, is answered from its region, then its
	// country, and each provider found there carries its `Match`. An older
	// server widens only the first, and one before the field neither.
	Strict bool `json:"strict,omitempty"`
	// Puts the request in selector mode (server FP2-PROTOCOL.md §5): the
	// server classifies providers by capability instead of excluding them,
	// answers each with its labels and echoes the selectors it applied. nil,
	// as before the field, is legacy mode: exactly the answer an older client
	// gets. An older server ignores it and does not echo it.
	Select *FindProvidersSelect `json:"select,omitempty"`
	// "residential" keeps only providers whose exit address, as the
	// platform's egress probe saw it within the last day, and whose
	// connection address both classify as a consumer access ISP, in every
	// draw, providers named by a `ClientId` spec included. A UR Pro feature:
	// the server answers it for the network of the request's credential, and
	// a caller not on UR Pro, or a request without a credential, gets
	// `FindProviders2Result.Error` with `UpgradeRequired` and no providers.
	// Any other value is a 400. Empty keeps the class-blind answer.
	ExitClass string `json:"exit_class,omitempty"`
	// A mobile carrier's id, as /network/find-provider-carriers lists it for the
	// request's location; opaque to the client. Keeps only discovered
	// providers whose exit the platform's egress probe saw, within the last
	// day, on that carrier's mobile network, in every draw. The carrier must
	// be listed for one of the request's targets (its location and location
	// group specs, or the countries a best-available spec draws from), or no
	// discovered provider matches. A provider named by a `ClientId` spec is
	// answered without the filter: the server never says whether one
	// provider is on a carrier. Not a UR Pro feature. A malformed id is a
	// 400. A server that applied it echoes it in `FindProviders2Result.Carrier`;
	// an older server ignores it. Empty keeps the carrier-blind answer.
	Carrier string `json:"carrier,omitempty"`
	// The destinations of the exits the asking window holds, followed, within
	// one discovery round, by those the round's earlier requests were answered
	// and the remembered exits the round asks for by client id
	// (ip_remote_multi_client_window_destinations.go). The platform answers at
	// most one exit of a party that pays out to one wallet across these and
	// the answer, so colluding exits need as many parties as the window has
	// slots; `ExcludeDestinations` still carries them, for an older server, and
	// no longer counts as the window. Absent, as from an older client, each
	// answer is limited on its own. An older server ignores it.
	WindowDestinations [][]Id `json:"window_destinations,omitempty"`
}

type FindProviders2Result struct {
	Providers []*FindProvidersProvider `json:"providers"`
	// The platform's override of the strict window handover
	// (`MultiClientSettings.StrictWindowHandover`): false turns it off, true
	// leaves it to the host's setting, and absent, as from an older server,
	// overrides nothing. See MultiClientGeneratorWithStrictWindowHandoverOverride.
	WindowStrictHandover *bool `json:"window_strict_handover,omitempty"`
	// The platform holds this answer to strict post-quantum identity
	// (PQ-IDENTITY.md §3.6): it kept only providers it lists with a
	// post-quantum identity key, because the request asked
	// (`RequirePostQuantumIdentity`) or because the platform's own rule for
	// post-quantum requests says strict mode has started. A window client made
	// after such an answer refuses every peer without a post-quantum identity.
	// Absent, as from an older server, it starts nothing.
	PostQuantumIdentityStrict bool `json:"post_quantum_identity_strict,omitempty"`
	// The selectors the server applied, its defaults filled in. Present only
	// in selector mode, so its absence from the answer to a request that
	// carried `Select` marks a server that predates selector mode.
	Select *FindProvidersSelect `json:"select,omitempty"`
	// The request's `Carrier`, echoed by a server that applied it. Its
	// absence from the answer to a request that carried `Carrier` marks a
	// server that predates the filter, whose providers are not filtered.
	Carrier string `json:"carrier,omitempty"`
	// A refused request, answered with HTTP 200 and no providers, as
	// auth-client answers its refusals. Today only `ExitClass` is refused
	// this way. nil otherwise.
	Error *FindProviders2Error `json:"error,omitempty"`
}

// A refused find-providers2 request: the flag a client acts on, and a
// message to show.
type FindProviders2Error struct {
	// the request asked for a UR Pro feature and its caller is not on UR Pro
	UpgradeRequired bool   `json:"upgrade_required,omitempty"`
	Message         string `json:"message"`
}

type FindProvidersProvider struct {
	ClientId                   Id        `json:"client_id"`
	EstimatedBytesPerSecond    ByteCount `json:"estimated_bytes_per_second"`
	HasEstimatedBytesPerSecond bool      `json:"has_estimated_bytes_per_second"`
	Tier                       int       `json:"tier"`
	IntermediaryIds            []Id      `json:"intermediary_ids,omitempty"`
	// NetworkOnly is true when this provider is available through the caller's
	// own network relationship rather than as a public exit.
	NetworkOnly bool `json:"network_only,omitempty"`
	// ReputationFailedNames comes from low-rate external probes. Values are
	// opaque domain/vendor labels; the tunnel does not infer them from TLS.
	ReputationFailedNames string `json:"reputation_failed_names,omitempty"`
	// Location is the provider's location. nil when the server does not know
	// it (or an older server).
	Location *ProviderLocation `json:"location,omitempty"`
	// IpFamily is the provider's proven address-family category. Empty from
	// an older server, which the client treats as v4-only (legacy).
	IpFamily IpFamily `json:"ip_family,omitempty"`
	// Match is the level the provider was found at because the requested
	// city or region had no admitted provider: "region" or "country". Empty
	// for a provider of the requested target itself, a provider named by
	// client id, a `Strict` request, and from an older server.
	Match string `json:"match,omitempty"`
	// The provider's labels on the ip and protocol axes. Selector mode only,
	// on every provider; nil in legacy mode and from an older server.
	Capabilities *ProviderCapabilities `json:"capabilities,omitempty"`
	// 1 for a tcp provider given to a dualproto request that its requested
	// protocol could not fill (server FP2-PROTOCOL.md §6.3); its tier already
	// carries the overflow offset. Selector mode only; 0 otherwise.
	OverflowStep int `json:"overflow_step,omitempty"`
}

func (self *BringYourApi) FindProviders2(findProviders2 *FindProviders2Args, callback FindProviders2Callback) {
	go HandleError(func() {
		HttpPostWithStrategy(
			self.ctx,
			self.clientStrategy,
			fmt.Sprintf("%s/network/find-providers2", self.apiUrl),
			findProviders2,
			self.ByJwt(),
			&FindProviders2Result{},
			callback,
		)
	})
}

func (self *BringYourApi) FindProviders2Sync(findProviders2 *FindProviders2Args) (*FindProviders2Result, error) {
	return self.FindProviders2SyncWithCtx(self.ctx, findProviders2)
}

// FindProviders2SyncWithCtx is the caller-bounded form used by multi-client
// maintenance, so a discovery request cannot own the only enumerator forever.
func (self *BringYourApi) FindProviders2SyncWithCtx(ctx context.Context, findProviders2 *FindProviders2Args) (*FindProviders2Result, error) {
	byJwt := self.ByJwt()
	var operation *verifiedHttpOperation
	if byJwt != "" {
		windowDiscovery, _ := ctx.Value(windowDiscoveryHttpKey{}).(bool)
		operation = &verifiedHttpOperation{strategy: self.clientStrategy, windowDiscovery: windowDiscovery}
		ctx = context.WithValue(ctx, findProvidersHttpOperationKey{}, operation)
	}
	result, err := HttpPostWithStrategy(
		ctx,
		self.clientStrategy,
		fmt.Sprintf("%s/network/find-providers2", self.apiUrl),
		findProviders2,
		byJwt,
		&FindProviders2Result{},
		NewNoopApiCallback[*FindProviders2Result](),
	)
	if operation != nil {
		operation.finish(err == nil && result != nil && result.Providers != nil)
	}
	return result, err
}

type FindProviderCarriersCallback ApiCallback[*FindProviderCarriersResult]

// One location or one location group, or neither for best available: the
// caller's country where best-available discovery draws from it first, and
// the US otherwise.
type FindProviderCarriersArgs struct {
	LocationId      *Id `json:"location_id,omitempty"`
	LocationGroupId *Id `json:"location_group_id,omitempty"`
}

type FindProviderCarriersResult struct {
	// most providers first
	Carriers []*ProviderCarrier `json:"carriers"`
}

// A mobile carrier of a location, aggregate only: the server lists a carrier
// only with at least 5 providers there, and never says which carrier one
// provider is on.
type ProviderCarrier struct {
	// the value of `FindProviders2Args.Carrier`; opaque
	CarrierId string `json:"carrier_id"`
	// the carrier's organization, as GeoLite2 ASN names it
	Name string `json:"name"`
	// the providers on the carrier's mobile network there, at least 5
	ProviderCount int `json:"provider_count"`
}

// FindProviderCarriers lists the mobile carriers a location's providers
// exit through, for `FindProviders2Args.Carrier`. The route is public.
func (self *BringYourApi) FindProviderCarriers(findProviderCarriers *FindProviderCarriersArgs, callback FindProviderCarriersCallback) {
	go HandleError(func() {
		HttpPostWithStrategy(
			self.ctx,
			self.clientStrategy,
			fmt.Sprintf("%s/network/find-provider-carriers", self.apiUrl),
			findProviderCarriers,
			self.ByJwt(),
			&FindProviderCarriersResult{},
			callback,
		)
	})
}

func (self *BringYourApi) FindProviderCarriersSync(findProviderCarriers *FindProviderCarriersArgs) (*FindProviderCarriersResult, error) {
	return HttpPostWithStrategy(
		self.ctx,
		self.clientStrategy,
		fmt.Sprintf("%s/network/find-provider-carriers", self.apiUrl),
		findProviderCarriers,
		self.ByJwt(),
		&FindProviderCarriersResult{},
		NewNoopApiCallback[*FindProviderCarriersResult](),
	)
}

type ClientExitCallback ApiCallback[*ClientExitResult]

// What a device's unique exit is drawn from (UR Pro): one location or one
// location group, or neither for best available, which the server fixes to
// the caller's country where best-available discovery draws from it first,
// and to the US otherwise.
type ClientExitArgs struct {
	LocationId      *Id `json:"location_id,omitempty"`
	LocationGroupId *Id `json:"location_group_id,omitempty"`
	// "residential", or empty for any (see `FindProviders2Args.ExitClass`)
	ExitClass string `json:"exit_class,omitempty"`
	// "auto", the default, moves a failed exit; "manual" holds it until
	// `RotateClientExit`
	Replace string `json:"replace,omitempty"`
}

type ClientExitRotateArgs struct {
}

type ClientExitReleaseArgs struct {
}

type ClientExitResult struct {
	// absent when the device has no unique exit
	Exit  *ClientExit      `json:"exit,omitempty"`
	Error *ClientExitError `json:"error,omitempty"`
}

// A device's unique exit: one provider whose exit IP no other device and no
// unique-exit proxy of the network holds while this device holds it. There
// is deliberately no address: the device sees its IP through the exit.
type ClientExit struct {
	// opaque, stable while the device keeps the exit
	ExitId Id `json:"exit_id"`
	// the provider to connect through: pin the window to this client-id
	// location, and re-pin when it changes
	ProviderClientId Id        `json:"provider_client_id"`
	CountryCode      string    `json:"country_code,omitempty"`
	Region           string    `json:"region,omitempty"`
	City             string    `json:"city,omitempty"`
	ExitSince        time.Time `json:"exit_since"`
	// "assigned", "replacing" or "no_supply"; the device keeps its pin in
	// every state
	State string `json:"state"`
	// why the exit is replacing or without supply: offline, unreachable,
	// verdict, collision, exit_class, cap, manual or no_supply
	StateReason string `json:"state_reason,omitempty"`
	// "auto" or "manual"
	ReplaceMode string `json:"replace_mode"`
	ExitClass   string `json:"exit_class,omitempty"`
	// what the exit is drawn from, best available fixed to its country
	LocationId      *Id `json:"location_id,omitempty"`
	LocationGroupId *Id `json:"location_group_id,omitempty"`
	// how often to read the exit while unique IP is on
	PollSeconds int `json:"poll_seconds"`
}

type ClientExitError struct {
	Message string `json:"message"`
	// the network is not on UR Pro: drop the pin and release the exit
	UpgradeRequired bool `json:"upgrade_required,omitempty"`
	// no unique exit is available where the device asked; a device that
	// held one keeps it
	NoUniqueSupply bool `json:"no_unique_supply,omitempty"`
	// the device set or rotated its exit too often; it keeps its exit
	RateLimited bool `json:"rate_limited,omitempty"`
}

// SetClientExit gives the calling device a unique exit, or returns the one
// it holds for the same location and exit class. Call with the device's own
// client token.
func (self *BringYourApi) SetClientExit(setClientExit *ClientExitArgs, callback ClientExitCallback) {
	go HandleError(func() {
		HttpPostWithStrategy(
			self.ctx,
			self.clientStrategy,
			fmt.Sprintf("%s/network/client-exit", self.apiUrl),
			setClientExit,
			self.ByJwt(),
			&ClientExitResult{},
			callback,
		)
	})
}

func (self *BringYourApi) SetClientExitSync(setClientExit *ClientExitArgs) (*ClientExitResult, error) {
	return HttpPostWithStrategy(
		self.ctx,
		self.clientStrategy,
		fmt.Sprintf("%s/network/client-exit", self.apiUrl),
		setClientExit,
		self.ByJwt(),
		&ClientExitResult{},
		NewNoopApiCallback[*ClientExitResult](),
	)
}

// GetClientExit reads the calling device's unique exit, every
// `ClientExit.PollSeconds` while unique IP is on.
func (self *BringYourApi) GetClientExit(callback ClientExitCallback) {
	go HandleError(func() {
		HttpGetWithStrategy(
			self.ctx,
			self.clientStrategy,
			fmt.Sprintf("%s/network/client-exit", self.apiUrl),
			self.ByJwt(),
			&ClientExitResult{},
			callback,
		)
	})
}

func (self *BringYourApi) GetClientExitSync() (*ClientExitResult, error) {
	return HttpGetWithStrategy(
		self.ctx,
		self.clientStrategy,
		fmt.Sprintf("%s/network/client-exit", self.apiUrl),
		self.ByJwt(),
		&ClientExitResult{},
		NewNoopApiCallback[*ClientExitResult](),
	)
}

// RotateClientExit moves the calling device's unique exit to a new one in
// its location: once a minute and 60 times a day. One call is one operation:
// a request whose answer is lost is retried with the call's idempotency key,
// and is answered with the exit it moved to, spending no second rotation.
func (self *BringYourApi) RotateClientExit(callback ClientExitCallback) {
	go HandleError(func() {
		HttpPostWithRawFunction(
			self.ctx,
			self.idempotentHttpPostRaw(),
			fmt.Sprintf("%s/network/client-exit/rotate", self.apiUrl),
			&ClientExitRotateArgs{},
			self.ByJwt(),
			&ClientExitResult{},
			callback,
		)
	})
}

func (self *BringYourApi) RotateClientExitSync() (*ClientExitResult, error) {
	return HttpPostWithRawFunction(
		self.ctx,
		self.idempotentHttpPostRaw(),
		fmt.Sprintf("%s/network/client-exit/rotate", self.apiUrl),
		&ClientExitRotateArgs{},
		self.ByJwt(),
		&ClientExitResult{},
		NewNoopApiCallback[*ClientExitResult](),
	)
}

// ReleaseClientExit ends the calling device's unique exit (unique IP off).
// Allowed without UR Pro.
func (self *BringYourApi) ReleaseClientExit(callback ClientExitCallback) {
	go HandleError(func() {
		HttpPostWithStrategy(
			self.ctx,
			self.clientStrategy,
			fmt.Sprintf("%s/network/client-exit/release", self.apiUrl),
			&ClientExitReleaseArgs{},
			self.ByJwt(),
			&ClientExitResult{},
			callback,
		)
	})
}

func (self *BringYourApi) ReleaseClientExitSync() (*ClientExitResult, error) {
	return HttpPostWithStrategy(
		self.ctx,
		self.clientStrategy,
		fmt.Sprintf("%s/network/client-exit/release", self.apiUrl),
		&ClientExitReleaseArgs{},
		self.ByJwt(),
		&ClientExitResult{},
		NewNoopApiCallback[*ClientExitResult](),
	)
}

type ConnectControlCallback ApiCallback[*ConnectControlResult]

// Public, spoofable telemetry marker; neither client nor server may use it for
// authentication, authorization, accounting, routing or admission decisions.
const ControlProbeTelemetryHeader = "X-Ur-Control-Probe"

type ConnectControlArgs struct {
	Pack string `json:"pack"`
}

type ConnectControlResult struct {
	Pack  string               `json:"pack"`
	Error *ConnectControlError `json:"error"`
}

type ConnectControlError struct {
	Message string `json:"message"`
}

func (self *BringYourApi) ConnectControl(connectControl *ConnectControlArgs, callback ConnectControlCallback) {
	self.ConnectControlWithCtx(self.ctx, connectControl, callback)
}

// ConnectControlWithCtx sends control with a caller-chosen context, so control
// messages can outlive the api context (e.g. closing pending contracts after
// the client context is closed). Each request is bounded by the client
// strategy's `RequestTimeout` regardless of the context passed.
func (self *BringYourApi) ConnectControlWithCtx(ctx context.Context, connectControl *ConnectControlArgs, callback ConnectControlCallback) {
	self.connectControlWithCtx(ctx, connectControl, callback, false)
}

// This private upgrade is used only by explicitly marked probe OOB owners.
// Generic API calls cannot inherit it from a shared strategy or context.
func (self *BringYourApi) connectControlWithCtx(ctx context.Context, connectControl *ConnectControlArgs, callback ConnectControlCallback, probeClaimed bool) {
	// a request of the operation that covers the api's requests
	ctx = withApiRequestMemory(ctx, self.requestOperation.Load())
	ctx = withPlatformClock(ctx, self.platformClock.Load())
	ctx, endWaiting := self.clientStrategy.countWaitingApiRequest(ctx)
	go HandleError(func() {
		defer endWaiting()
		HttpPostWithRawFunction(
			ctx,
			func(ctx context.Context, requestUrl string, body []byte, byJwt string) ([]byte, error) {
				return httpPostWithStrategyRaw(ctx, self.clientStrategy, requestUrl, body, byJwt, probeClaimed, 0)
			},
			fmt.Sprintf("%s/connect/control", self.apiUrl),
			connectControl,
			self.ByJwt(),
			&ConnectControlResult{},
			callback,
		)
	})
}

type GetClientKeyCallback ApiCallback[*GetClientKeyResult]

type GetClientKeyArgs struct {
	ClientId Id `json:"client_id"`
}

type GetClientKeyResult struct {
	PublicKey []byte `json:"public_key"`
	// The post-quantum identity key the client published beside PublicKey, by
	// its hash; nil when it published none (H6, PQ-IDENTITY.md). An older
	// platform leaves it out.
	PostQuantumKey *GetClientPostQuantumKeyResult `json:"post_quantum_key,omitempty"`
}

// The post-quantum key in a key lookup answer.
type GetClientPostQuantumKeyResult struct {
	// the kind's name, "ml-dsa-87"
	Kind string `json:"kind"`
	// `protocol.ClientPostQuantumKeyHash` of the key, 32 bytes
	Hash []byte `json:"hash"`
}

// GetClientKeyHistoryResult is the response of the unauthenticated
// `/key/<client_id>/history` API: the peer's signed registration chain,
// generation 1 first, or, for a peer on registration v2, from the v2 step
// (ClientKeyHistoryRegistrationV2Query, DESIGNNOTES3 §11).
//
// An empty history is a successful answer meaning "this client has no signed
// evidence" — a legacy client, or an operator that does not run the signed
// path. It is NOT an error, and the distinction is load-bearing: an error is
// an availability signal and must never be read as evidence of substitution.
// See `transfer_key_history_session.go` and DESIGNNOTES3 §5.3.
type GetClientKeyHistoryResult struct {
	History [][]byte `json:"history"`
	// The platform's post-quantum attestation of the history's head (G6,
	// PLATFORM-AUTH.md §11), when the request asked for one
	// (PlatformAuthPolicy.SignatureRequestQuery) and the platform made one.
	// An older platform, or one without a key-history signer in date, leaves
	// it out.
	PostQuantum *ClientKeyHistoryPostQuantum `json:"post_quantum,omitempty"`
}

// GetClientKey fetches a peer client's long-lived public identity key
// from the unauthenticated `/key/<client_id>` API. Used as the
// out-of-band cross-check against the
// `Contract.destination_client_public_key` value the platform
// attaches to contracts — if the two disagree, the platform may be
// substituting keys to mount a MITM attack.
//
// The route is unauthenticated by design; no `byJwt` is sent.
func (self *BringYourApi) GetClientKey(args *GetClientKeyArgs, callback GetClientKeyCallback) {
	go HandleError(func() {
		HttpGetWithStrategy(
			self.ctx,
			self.clientStrategy,
			fmt.Sprintf("%s/key/%s", self.apiUrl, args.ClientId),
			"",
			&GetClientKeyResult{},
			callback,
		)
	})
}

func (self *BringYourApi) GetClientKeySync(args *GetClientKeyArgs) (*GetClientKeyResult, error) {
	return HttpGetWithStrategy(
		self.ctx,
		self.clientStrategy,
		fmt.Sprintf("%s/key/%s", self.apiUrl, args.ClientId),
		"",
		&GetClientKeyResult{},
		NewNoopApiCallback[*GetClientKeyResult](),
	)
}

type AuthCodeLoginCallback ApiCallback[*AuthCodeLoginResult]

type AuthCodeLoginArgs struct {
	// the redemption's id: the server redeems the code once per id, and
	// answers a repeat of the id with the session the first minted. Nil takes
	// the call's idempotency key (authCodeLoginOperation).
	RequestId *Id    `json:"request_id,omitempty"`
	AuthCode  string `json:"auth_code"`
}

type AuthCodeLoginResult struct {
	ByJwt string              `json:"by_jwt,omitempty"`
	Error *AuthCodeLoginError `json:"error,omitempty"`
}

type AuthCodeLoginError struct {
	Message string `json:"message"`
}

// A code redemption's body and transport. One call is one operation, whose
// key is the body's request_id unless the caller set one. The server redeems
// the code once per request_id and answers a repeat of the id with the
// session the first minted (server model/auth_code_session.go), so a request
// whose answer is lost, resent by the transport or retried inside the call,
// is answered with that session, rather than refused as a used code (a
// single-use code) or answered with a second session (a code of several
// uses). A caller that calls again starts a new operation, with a new id.
func (self *BringYourApi) authCodeLoginOperation(authCodeLogin *AuthCodeLoginArgs) (*AuthCodeLoginArgs, HttpPostRawFunction) {
	operation := NewIdempotentOperation(self.idempotentOperationSettings)
	if authCodeLogin != nil && authCodeLogin.RequestId == nil {
		// a key is a UUID (api_idempotency.go), which an id reads
		if requestId, err := ParseId(operation.Key()); err == nil {
			keyed := *authCodeLogin
			keyed.RequestId = &requestId
			authCodeLogin = &keyed
		}
	}
	return authCodeLogin, operation.HttpPostRaw(func(ctx context.Context, requestUrl string, requestBodyBytes []byte, byJwt string) ([]byte, error) {
		return HttpPostWithStrategyRaw(ctx, self.clientStrategy, requestUrl, requestBodyBytes, byJwt)
	})
}

func (self *BringYourApi) AuthCodeLogin(authCodeLogin *AuthCodeLoginArgs, callback AuthCodeLoginCallback) {
	go HandleError(func() {
		authCodeLogin, httpPostRaw := self.authCodeLoginOperation(authCodeLogin)
		HttpPostWithRawFunction(
			self.ctx,
			httpPostRaw,
			fmt.Sprintf("%s/auth/code-login", self.apiUrl),
			authCodeLogin,
			self.ByJwt(),
			&AuthCodeLoginResult{},
			callback,
		)
	})
}

func (self *BringYourApi) AuthCodeLoginSync(authCodeLogin *AuthCodeLoginArgs) (*AuthCodeLoginResult, error) {
	authCodeLogin, httpPostRaw := self.authCodeLoginOperation(authCodeLogin)
	return HttpPostWithRawFunction(
		self.ctx,
		httpPostRaw,
		fmt.Sprintf("%s/auth/code-login", self.apiUrl),
		authCodeLogin,
		self.ByJwt(),
		&AuthCodeLoginResult{},
		NewNoopApiCallback[*AuthCodeLoginResult](),
	)
}
