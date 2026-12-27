package connect

import (
	"bytes"
	"context"
	"errors"
	"hash"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	// "errors"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"

	// "slices"
	// "runtime/debug"
	mathrand "math/rand/v2"

	"maps"

	// "google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

// manage contracts which are embedded into each transfer sequence

// oobErrThrottle rate-limits `[contract]oob err`. During a control-API outage
// every sequence's contract request fails, so this line is emitted once per
// sequence per retry across the whole client. See logThrottle in
// log_throttle.go.
var oobErrThrottle = newLogThrottle(time.Minute)

// shouldLogOobErr reports whether an out-of-band error should be logged and the number of errors suppressed since the previous allowed log.
func shouldLogOobErr() (bool, int64) { return oobErrThrottle.Allow(time.Now()) }

// oobRateLimitThrottle rate-limits `[contract]oob rate limited`. During a
// hosted owner's contract admission storm every refused client logs it, and
// it is throttled apart from oobErrThrottle so a flood of rate limits cannot
// hide the control failures that line reports. See logThrottle in
// log_throttle.go.
var oobRateLimitThrottle = newLogThrottle(time.Minute)

// Reports whether a rate-limited contract request should be logged, and how
// many were suppressed since the previous allowed log.
func shouldLogOobRateLimit() (bool, int64) { return oobRateLimitThrottle.Allow(time.Now()) }

type ContractKey struct {
	Destination       TransferPath
	IntermediaryIds   MultiHopId
	CompanionContract bool
	ForceStream       bool
	// LogicalLane is local queue-generation identity only. It is intentionally
	// absent from CreateContract: every lane requests the same backend contract
	// class, but must not flush a sibling lane's pending queue on idle exit.
	LogicalLane uint32
	// NetworkPeer is contract sizing/retention policy, not routing identity:
	// it is true only when the sender has an authenticated same-network
	// relationship with Destination. Unlike ForceStream, it never classifies a
	// public direct stream as trusted/no-escrow.
	NetworkPeer bool
	// EncryptionRole separates the contract queues of the two per-peer
	// encryption send sequences to the same destination: the client-role
	// sequence (normal application data) and the server-role sequence
	// (EncryptedControl carrier + server replies). Without this, both would
	// share one queue, and one sequence's exit-flush (`FlushContractQueue`
	// on idle) would discard the other's pending contracts — starving the
	// handshake carrier. Zero value is client, so non-encrypted traffic and
	// legacy/pushed contracts key the same as before.
	EncryptionRole sequenceTlsRole
	// EncryptionCompanion separates the contract queues of two same-role send
	// sequences differing only by session identity companion — the two
	// server-role reply carriers that echo a companion vs non-companion
	// initiator both ride the same EncryptionControlUseCompanion contract, so
	// `CompanionContract` alone doesn't separate them. Without this they share a
	// queue and starve each other on exit-flush, as `EncryptionRole` guards for
	// the client/server split. Zero value false, so non-encrypted and
	// legacy/pushed contracts key as before.
	EncryptionCompanion bool
}

func (self ContractKey) Legacy() ContractKey {
	return ContractKey{
		Destination: self.Destination,
	}
}

// The identity of the send sequence that takes contracts from this key. The
// route hint and the contract sizing policy are acquisition metadata, not
// sequence identity (see sendSequenceId), so they drop out.
func (self ContractKey) sendSequenceId() sendSequenceId {
	return sendSequenceId{
		Destination:         self.Destination.DestinationId,
		CompanionContract:   self.CompanionContract,
		ForceStream:         self.ForceStream,
		LogicalLane:         self.LogicalLane,
		EncryptionRole:      self.EncryptionRole,
		EncryptionCompanion: self.EncryptionCompanion,
	}
}

// The outcome of one contract request. It says nothing of the payer's paid
// status: no contract carries it (transfer.proto, StoredContract field 6).
type ContractStatus struct {
	Key   ContractKey
	Error *protocol.ContractError
}

type ContractStatusFunction = func(ContractStatus *ContractStatus)

// Answers whether a destination's client key is the one this client expects of
// it. For a contract both values are the stored contract's; the key is always
// `ed25519.PublicKeySize` bytes. For a session key the fetcher found, they are the
// session's peer and the fetched key.
//
// Runs on a control callback or a send sequence, more than once per contract, with
// no manager lock held, so answer from memory: a slow check stalls that sequence.
// A client-owned callback, so it must not call `Client.CloseAndWait`. A panic
// refuses.
type ContractDestinationCheckFunction = func(destinationId Id, destinationClientPublicKey []byte) bool

type contractStatusCallbackWorker struct {
	ctx      context.Context
	cancel   context.CancelFunc
	callback ContractStatusFunction

	// Status delivery is observability/control feedback, not the Client
	// send/receive/forward backpressure contract. A suspended observer must not
	// eventually fill a channel and park HandleControlFrame. Keep the latest
	// status per contract key in a bounded ordered set instead.
	stateLock  sync.Mutex
	pending    map[ContractKey]*ContractStatus
	order      []ContractKey
	orderHead  int
	orderCount int
	maxCount   int
	closed     bool
	notify     chan struct{}
	done       chan struct{}
}

func newContractStatusCallbackWorker(
	ctx context.Context,
	callback ContractStatusFunction,
	bufferSize int,
	finished ...func(),
) *contractStatusCallbackWorker {
	callbackCtx, cancel := context.WithCancel(ctx)
	worker := &contractStatusCallbackWorker{
		ctx:      callbackCtx,
		cancel:   cancel,
		callback: callback,
		pending:  map[ContractKey]*ContractStatus{},
		order:    make([]ContractKey, max(1, bufferSize)),
		maxCount: max(1, bufferSize),
		notify:   make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
	go func() {
		defer func() {
			close(worker.done)
			if 0 < len(finished) && finished[0] != nil {
				finished[0]()
			}
		}()
		HandleError(worker.run, cancel)
	}()
	return worker
}

func (self *contractStatusCallbackWorker) run() {
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-self.notify:
		}
		for {
			self.stateLock.Lock()
			if self.closed || self.orderCount == 0 {
				self.stateLock.Unlock()
				break
			}
			key := self.order[self.orderHead]
			self.order[self.orderHead] = ContractKey{}
			self.orderHead = (self.orderHead + 1) % self.maxCount
			self.orderCount -= 1
			contractStatus := self.pending[key]
			delete(self.pending, key)
			self.stateLock.Unlock()

			HandleError(func() {
				self.callback(contractStatus)
			})
		}
	}
}

func (self *contractStatusCallbackWorker) Dispatch(contractStatus *ContractStatus) {
	if contractStatus == nil {
		return
	}
	cloned := *contractStatus

	self.stateLock.Lock()
	if self.closed {
		self.stateLock.Unlock()
		return
	}
	key := cloned.Key
	if _, ok := self.pending[key]; !ok {
		if self.maxCount <= self.orderCount {
			evictedKey := self.order[self.orderHead]
			delete(self.pending, evictedKey)
			// Full ring: overwrite the oldest slot with the new tail, then
			// advance head so the following oldest stays at the front.
			self.order[self.orderHead] = key
			self.orderHead = (self.orderHead + 1) % self.maxCount
		} else {
			tail := (self.orderHead + self.orderCount) % self.maxCount
			self.order[tail] = key
			self.orderCount += 1
		}
	}
	self.pending[key] = &cloned
	self.stateLock.Unlock()

	select {
	case <-self.ctx.Done():
	case self.notify <- struct{}{}:
	default:
	}
}

func (self *contractStatusCallbackWorker) Close() {
	self.stateLock.Lock()
	if self.closed {
		self.stateLock.Unlock()
		return
	}
	self.closed = true
	clear(self.pending)
	self.order = nil
	self.stateLock.Unlock()
	self.cancel()
}

// closeAndWait cancels delivery and joins the callback invocation worker.
func (self *contractStatusCallbackWorker) closeAndWait(ctx context.Context) error {
	self.Close()
	return waitForLifecycleDone(ctx, self.done, "contract status callback")
}

type ContractManagerStats struct {
	ContractOpenCount  int64
	ContractCloseCount int64
	// Contract requests refused as a rate limit that started a hold, and the
	// contract keys whose requests a hold dropped, each counted once per hold
	// however often its sequence asked. See
	// ContractManagerSettings.CreateContractRateLimitBackoffMin.
	CreateContractRateLimitHoldCount int64
	CreateContractRateLimitDropCount int64
	// Out-of-balance holds begun, and the contract keys whose requests a hold
	// dropped, each counted once per hold. See
	// ContractManagerSettings.OutOfBalanceHoldMin.
	OutOfBalanceHoldCount int64
	OutOfBalanceDropCount int64
	// Close reports made while the reports' share of the close report ledger
	// was full, each counted past it, and what those still unretired hold
	// (ContractManagerSettings.CloseReportQueueByteCount); the byte count is
	// read when the stats are.
	CloseReportOverShareCount     int64
	CloseReportOverShareByteCount ByteCount
	// Contract requests not sent because the client's unretired reports held
	// ContractManagerSettings.CloseReportHoldByteCount or more.
	CloseReportHoldDropCount int64
	// contract id -> byte count
	ContractOpenByteCounts map[Id]ByteCount
	// contract id -> contract key
	ContractOpenKeys              map[Id]ContractKey
	ContractCloseByteCount        ByteCount
	ReceiveContractCloseByteCount ByteCount
}

func NewContractManagerStats() *ContractManagerStats {
	return &ContractManagerStats{
		ContractOpenCount:                0,
		ContractCloseCount:               0,
		CreateContractRateLimitHoldCount: 0,
		CreateContractRateLimitDropCount: 0,
		OutOfBalanceHoldCount:            0,
		OutOfBalanceDropCount:            0,
		CloseReportOverShareCount:        0,
		CloseReportOverShareByteCount:    0,
		CloseReportHoldDropCount:         0,
		ContractOpenByteCounts:           map[Id]ByteCount{},
		ContractOpenKeys:                 map[Id]ContractKey{},
		ContractCloseByteCount:           0,
		ReceiveContractCloseByteCount:    0,
	}
}

func (self *ContractManagerStats) ContractOpenByteCount() ByteCount {
	netContractOpenByteCount := ByteCount(0)
	for _, contractOpenByteCount := range self.ContractOpenByteCounts {
		netContractOpenByteCount += contractOpenByteCount
	}
	return netContractOpenByteCount
}

// Returns the HMAC tag for a stored contract in the format for the current
// time relative to settings.NetworkEventTimeChangeHmac. Before that time the
// tag is the legacy form, `mac.Sum(storedContractBytes)`: the contract bytes
// followed by HMAC(key, ""), a value of the key alone. At or after it the tag
// is the standard HMAC(key, storedContractBytes).
//
// Both connect and server/connect must use this helper so the cutover is
// consistent across client and server. The legacy tag is built in a new
// array, never in spare capacity behind the caller's bytes.
func SignStoredContract(settings *ContractManagerSettings, provideSecretKey []byte, storedContractBytes []byte) []byte {
	return signStoredContractAt(settings, provideSecretKey, storedContractBytes, time.Now())
}

// Choose the wire format using the signer's explicit policy time.
func signStoredContractAt(settings *ContractManagerSettings, provideSecretKey, storedContractBytes []byte, now time.Time) []byte {
	mac := hmac.New(sha256.New, provideSecretKey)
	if settings != nil && now.Before(settings.NetworkEventTimeChangeHmac) {
		// legacy, preserved for peers that predate the cutover. the full
		// slice expression makes Sum append into a new array.
		return mac.Sum(storedContractBytes[:len(storedContractBytes):len(storedContractBytes)])
	}
	mac.Write(storedContractBytes)
	return mac.Sum(nil)
}

// Validates a stored-contract HMAC tag against the provide secret key. The
// standard form always verifies. The legacy form verifies only before
// settings.NetworkEventTimeChangeHmac, while honest signers still emit it: its
// only key-dependent part is HMAC(key, ""), which does not depend on the
// contract, so one legacy tag lets its holder tag any bytes under that key.
// Nil settings name no cutover, so the legacy form never verifies. Empty
// contract bytes never verify, because their standard tag is that same
// key-only value.
func VerifyStoredContract(settings *ContractManagerSettings, provideSecretKey []byte, storedContractBytes []byte, storedContractHmac []byte) bool {
	return verifyStoredContractAt(settings, provideSecretKey, storedContractBytes, storedContractHmac, time.Now())
}

// Verify the negotiated representation at a specific policy time.
func verifyStoredContractAt(settings *ContractManagerSettings, provideSecretKey, storedContractBytes, storedContractHmac []byte, now time.Time) bool {
	if len(storedContractBytes) == 0 {
		return false
	}
	standardMac := hmac.New(sha256.New, provideSecretKey)
	standardMac.Write(storedContractBytes)
	if hmac.Equal(storedContractHmac, standardMac.Sum(nil)) {
		return true
	}
	if settings == nil || !now.Before(settings.NetworkEventTimeChangeHmac) {
		return false
	}
	legacyMac := hmac.New(sha256.New, provideSecretKey)
	// the full slice expression keeps Sum out of the caller's spare capacity
	return hmac.Equal(
		storedContractHmac,
		legacyMac.Sum(storedContractBytes[:len(storedContractBytes):len(storedContractBytes)]),
	)
}

// Checks stored-contract tags under one provide secret with one keyed MAC,
// reused by every check: VerifyStoredContract's checks, without a MAC keyed, a
// digest or a tag built for each contract. Its owner keeps one per provide
// secret and uses it under its lock; not safe for concurrent use.
type storedContractVerifier struct {
	// a copy, so a key changed in place still names another verifier
	provideSecretKey []byte
	mac              hash.Hash
	// HMAC(key, ""): the legacy tag's only key-dependent part, which follows
	// the contract bytes
	legacyTagSuffix [sha256.Size]byte
	// the standard tag of the contract being checked
	tag [sha256.Size]byte
}

func newStoredContractVerifier(provideSecretKey []byte) *storedContractVerifier {
	verifier := &storedContractVerifier{
		provideSecretKey: bytes.Clone(provideSecretKey),
		mac:              hmac.New(sha256.New, provideSecretKey),
	}
	verifier.mac.Sum(verifier.legacyTagSuffix[:0])
	return verifier
}

// Whether the verifier was keyed with provideSecretKey, compared in constant
// time: both are secrets.
func (self *storedContractVerifier) keyedWith(provideSecretKey []byte) bool {
	return subtle.ConstantTimeCompare(self.provideSecretKey, provideSecretKey) == 1
}

// verifyStoredContractAt with the verifier's key: the same answer for every
// input.
func (self *storedContractVerifier) verifyAt(settings *ContractManagerSettings, storedContractBytes, storedContractHmac []byte, now time.Time) bool {
	if len(storedContractBytes) == 0 {
		return false
	}
	self.mac.Reset()
	self.mac.Write(storedContractBytes)
	if hmac.Equal(storedContractHmac, self.mac.Sum(self.tag[:0])) {
		return true
	}
	if settings == nil || !now.Before(settings.NetworkEventTimeChangeHmac) {
		return false
	}
	// the legacy tag is the contract bytes and then HMAC(key, ""). Both
	// halves are compared in constant time and neither short-circuits the
	// other, as hmac.Equal compares the whole.
	n := len(storedContractBytes)
	if len(storedContractHmac) != n+sha256.Size {
		return false
	}
	contractEqual := subtle.ConstantTimeCompare(storedContractHmac[:n], storedContractBytes)
	suffixEqual := subtle.ConstantTimeCompare(storedContractHmac[n:], self.legacyTagSuffix[:])
	return contractEqual&suffixEqual == 1
}

func DefaultContractManagerSettings() *ContractManagerSettings {
	// a default client's transfer queue depth (DefaultClientSettings)
	return DefaultContractManagerSettingsWithBufferSize(32)
}

func DefaultContractManagerSettingsWithBufferSize(bufferSize int) *ContractManagerSettings {
	return defaultContractManagerSettingsWithMemoryTarget(bufferSize, 0)
}

// The defaults for an owner's memory target. In the low-memory tier
// (memoryTargetLowTierCount) the close reports a client delivers at once take
// their phone bound, since nothing charges their ControlSyncs to a ledger; at
// or above 64 MiB, and with no target, every report is delivered at once.
func defaultContractManagerSettingsWithMemoryTarget(bufferSize int, memoryTargetByteCount ByteCount) *ContractManagerSettings {
	// NETWORK EVENT: at the enable contracts date, all clients will require contracts
	// up to that time, contracts are optional for the sender and match for the receiver
	networkEventTimeEnableContracts, err := time.Parse(time.RFC3339, "2024-05-01T00:00:00Z")
	if err != nil {
		panic(err)
	}
	// NETWORK EVENT: at the change-hmac date, signers cut over from the legacy
	// HMAC format to the standard form. verifiers accept the standard form at
	// all times, so the cutover can be deployed asymmetrically, and the legacy
	// form only before this date (see VerifyStoredContract).
	// Pushed out from the original 2026-07-01: clients on connect < v2026.5.14
	// (2026-05-13) have legacy-only verifiers and cannot verify the standard
	// form, so the original date broke them the moment it passed. Hold the
	// cutover until that older fleet has drained.
	networkEventTimeChangeHmac, err := time.Parse(time.RFC3339, "2026-09-01T00:00:00Z")
	if err != nil {
		panic(err)
	}
	settings := &ContractManagerSettings{
		SequenceBufferSize: bufferSize,
		// The first contract of every sequence used to be kib(16), of which
		// ~80% is usable -- about nine packets. Acquiring a contract blocks
		// the send sequence, so a new destination paid two blocking
		// negotiations before it reached the second contract: one to open,
		// one nine packets later. Web traffic is many short flows to many
		// destinations, and every new destination restarts at sequence 0, so
		// it never outgrows that; a provider log showed ~40 opening
		// acquisitions in 13 minutes across ten destinations at 80ms-2.4s
		// each, which is what a several-second stall on a new domain looks
		// like. mib(1) covers essentially any single web response in the
		// opening contract. It is a larger pre-settlement exposure to an
		// unproven peer -- a deliberate tradeoff of escrow risk for the
		// first-connection stall, bounded by the unchanged mib(128) ceiling.
		InitialContractTransferByteCount:            mib(1),
		InitialNetworkPeerContractTransferByteCount: mib(1),
		StandardContractTransferByteCount:           mib(128),
		ContractTransferByteSeqScale:                4,

		NetworkEventTimeEnableContracts: networkEventTimeEnableContracts,
		NetworkEventTimeChangeHmac:      networkEventTimeChangeHmac,

		ProvidePingTimeout: 0,

		OriginContractLinger: 300 * time.Second,

		ContractQueueExpireTimeout: 120 * time.Second,
		// the age cutoff passes every 60s; with it disabled, a signed
		// deadline is applied at most a minute late
		ContractQueueExpireInterval: 60 * time.Second,

		ContractStatsEpoch: 1 * time.Second,

		// a refused client waits 3.75-6.25s, then 7.5-12.5s for each further
		// refusal in a row, so a refused sequence asks about 4 times in its
		// 30s budget instead of about 8, never in step with the other refused
		// clients, and no hold reaches a window's 15s unhealthy bound
		CreateContractRateLimitBackoffMin: 5 * time.Second,
		CreateContractRateLimitBackoffMax: 10 * time.Second,
		CreateContractRateLimitJitter:     0.5,

		// the first answers cover a registration still committing; after them a
		// refused destination is asked about 12 times an hour, where each passive
		// p2p generation alone asked 8 times every 15 to 20 s
		CompanionRefusalHoldAfter:       5,
		CompanionRefusalHoldMin:         30 * time.Second,
		CompanionRefusalHoldMax:         5 * time.Minute,
		CompanionRefusalMaxDestinations: 1024,

		// a payer out of balance is asked again once, 3.75-6.25 s after the
		// answer, then at steps of about 10, 20 and 40 s and once a minute
		// after, where each need asked every 1 to 5 s; a restored balance is
		// found within one step
		OutOfBalanceHoldMin: 5 * time.Second,
		OutOfBalanceHoldMax: 60 * time.Second,

		// a need's deadline, as a sequence's contract wait
		// (SendBufferSettings.CreateContractTimeout, 30 s); the platform's
		// record of a created contract (1 minute from its write) outlasts it
		// and the last request's 15 s budget. An entry, held only while its
		// request is in flight or unanswered, is about 350 bytes, about
		// 350 KiB at the bound
		CreateContractRequestIdTimeout:  30 * time.Second,
		CreateContractRequestIdMaxCount: 1024,

		// Waits of 0.5-1, 1-2, 2-4 and 4-8 s spread five attempts over 7.5-15 s
		// when each failure answers at once, which rides out a deploy's 502/503
		// edge or a short api overload. A black-holed route spends each attempt's
		// full RequestTimeout (15 s by default), so it still gets about one more
		// attempt within 30 s, as after a network handover. Retries of failures
		// that answer at once end well inside the 30 s that owners already give a
		// closing client's join (the SN25 validator's tunnel retirement cancels
		// its transport past that). A retired window client keeps its identity,
		// and its device's close join waits, for at most 30 s or one
		// RequestTimeout if that is longer, where the one attempt before held
		// them for up to one RequestTimeout.
		CloseReportRetry: OobRetrySettings{
			MaxAttemptCount: 5,
			Timeout:         30 * time.Second,
			RetryTimeout:    1 * time.Second,
			RetryMaxTimeout: 8 * time.Second,
		},
		// what a host delivers at once; a phone's target takes fewer below.
		// The platform acknowledges a report within a round trip once it
		// answers, so 64 drain hundreds a second.
		CloseReportSyncMaxCount: 64,
		// what one delivering report allocates and retains, with room: its
		// ControlSync and context, the retry worker and the manager worker
		// that waits for it with their stacks, the frame with its pool
		// buffer and cleanup share, and the control send sequence's copy
		CloseReportSyncByteCount: 16 * 1024,
		// what one report retains from its close until it retires, with room:
		// what its frame is built from (closeReportDelivery), its share of
		// the contract's pending entry and its slot in the queue
		CloseReportByteCount: 256,
		// a host's reports: 8192 at 256 bytes; a phone's target takes less
		// below
		CloseReportQueueByteCount: 2 * 1024 * 1024,
		// twice the reports' share
		CloseReportHoldByteCount: 4 * 1024 * 1024,

		// a contract lives at most an hour at the platform, so an older record
		// answers a request for a contract the expiry sweep has already closed;
		// one id and time an entry, about 64 KiB at the bound
		CloseRequestCheckpointRecordCount:   1024,
		CloseRequestCheckpointRecordTimeout: 60 * time.Minute,
		// the platform's largest CloseSequences lists 1024 contracts
		ContractsNoRecordMaxCount: 1024,
		// a full control queue drains in well under a second; the answer
		// changes nothing at the platform, so a longer wait only holds the
		// close worker
		ContractsNoRecordSendTimeout: 1 * time.Second,

		ProtocolVersion: DefaultProtocolVersion,

		// TODO remove
		LegacyCreateContract: false,
		// TODO remove
		TrackUsedContracts: false,
	}
	// An outage or network change that outlasts the sequences' timeouts
	// closes every open and queued contract of every client at once: on an
	// iOS device about 100-300 reports, and 2048 unanswered ones retained
	// 34-36 MB (16.7-17.6 KiB each) in their ControlSyncs before they were
	// bounded. In the low-memory tier eight deliver at once, 128 KiB of the
	// ledger, and the rest wait behind them as what their frames are built
	// from; eight drain hundreds in seconds once the platform answers. Toward
	// 64 MiB the bound grows linearly to the host's. Every target, and no
	// target, has a bound.
	settings.CloseReportSyncMaxCount = memoryTargetLowTierCount(
		memoryTargetByteCount,
		settings.CloseReportSyncMaxCount,
		8,
	)
	// a thirty-second of the target, at least 512 KiB: at the iOS device's
	// 28 MiB, 896 KiB holds 3584 reports, or 1880 of contracts the manager
	// opened (which keep their key), six to thirty times the 100-300 an iOS
	// device closes at once
	settings.CloseReportQueueByteCount = MemoryTargetScaledByteCount(
		memoryTargetByteCount,
		settings.CloseReportQueueByteCount,
		512*1024,
	)
	// twice the share: 1.75 MiB, 7168 reports, at the iOS device's 28 MiB
	settings.CloseReportHoldByteCount = 2 * settings.CloseReportQueueByteCount
	return settings
}

func DefaultContractManagerSettingsNoNetworkEvents() *ContractManagerSettings {
	settings := DefaultContractManagerSettings()
	settings.NetworkEventTimeEnableContracts = time.Time{}
	settings.NetworkEventTimeChangeHmac = time.Time{}
	return settings
}

type ContractManagerSettings struct {
	SequenceBufferSize int

	// Optional exact client-key-history policy domain digest. Zero leaves reports
	// unsigned. The manager copies it once; retries never adopt another domain.
	CloseReportDomainHash [32]byte
	// Optional independently configured request/cut transport and durable outbox.
	OriginalWorkCapture *OriginalWorkCaptureSettings
	// Optional individual pre-send request and returned reservation custody.
	OriginalContractCapture *OriginalContractCaptureSettings

	// this should be enough to do a single ping
	InitialContractTransferByteCount ByteCount
	// InitialNetworkPeerContractTransferByteCount covers a bounded interactive
	// burst to a stable same-network peer. Network contracts are no-escrow and
	// otherwise exhaust 16 KiB during the first page, blocking the ordered
	// sequence on a control-plane round trip. Public/friends streams retain the
	// small initial contract because ForceStream is a routing choice, not a
	// trusted relationship, and their contracts may reserve escrow.
	InitialNetworkPeerContractTransferByteCount ByteCount
	StandardContractTransferByteCount           ByteCount
	// scale up the contract size over this many contracts
	ContractTransferByteSeqScale uint64

	// enable contracts on the network
	// this can be removed after wide adoption
	NetworkEventTimeEnableContracts time.Time

	// cut over the stored-contract HMAC signing format. before this time,
	// SignStoredContract emits the legacy form (mac.Sum(bytes)); at or after,
	// it emits the standard form (mac.Write(bytes); mac.Sum(nil)). verifiers
	// accept the standard form at all times and the legacy form only before
	// this time: a legacy tag ends in HMAC(key, ""), which forges a tag for any
	// contract under the same key. zero means the legacy form never verifies.
	NetworkEventTimeChangeHmac time.Time

	// an active ping to the control fast-tracks any timeouts
	ProvidePingTimeout time.Duration

	// server-side companion policy: allow a return (companion) contract to be
	// created for up to this long after the origin contract in the opposite
	// direction was closed, so reply traffic can resume after the request side
	// goes idle.
	OriginContractLinger time.Duration

	// expire queued contracts that no sequence has taken within this window.
	// Bounds `destinationContracts` growth from orphans (e.g. a
	// `CreateContractResult` that lands after the owning sequence exit-flushed
	// its queue, for a destination that is never used again), and prevents
	// handing out a stale contract the platform may have already force-closed
	// server-side — keep this below the platform's unused-contract force-close
	// window (5 minutes). The age counts the host's sleep, as the platform's
	// window does. <= 0 disables enqueue-age expiry; signed absolute deadlines
	// always apply.
	ContractQueueExpireTimeout time.Duration
	// The longest wait between passes of the expiry worker while contracts are
	// queued; enqueue-age expiry shortens it to ContractQueueExpireTimeout/2. A
	// queued contract closes within one pass of its age cutoff or its signed
	// deadline, and the worker parks while nothing is queued. Non-positive
	// leaves only the age-expiry cadence; with that disabled too, a signed
	// deadline applies when a sequence polls the queue, and shutdown closes
	// the rest.
	ContractQueueExpireInterval time.Duration

	// the epoch for emitting open contract usage events to
	// `AddContractStatsCallback` listeners
	ContractStatsEpoch time.Duration

	// After a contract request is refused as a rate limit (a 429, see
	// controlRateLimited), this client sends no contract request for a hold
	// drawn uniformly from [d*(1-jitter/2), d*(1+jitter/2)) with jitter
	// CreateContractRateLimitJitter, where d starts at
	// CreateContractRateLimitBackoffMin and doubles per consecutive rate limit
	// up to CreateContractRateLimitBackoffMax. The mean hold is d. A refusal
	// that arrives while a hold runs does not step the backoff: nothing is sent
	// during a hold, so it answers a request sent before the hold began, and
	// requests refused together hold one step. A completed request ends the
	// streak but not a hold already running, and so does quiet: a refusal more
	// than CreateContractRateLimitBackoffMax after the last hold ended starts
	// again from the min. The hold covers the opening prewarm, successor
	// prefetch and every sequence's retry, all of which go through
	// CreateContract; the sequences keep waiting for contracts meanwhile. A
	// rate limit does not feed the process-wide degraded-backend gate. The
	// default min is the sequences' longest retry interval, and the default
	// max keeps the longest hold drawn, max*(1+jitter/2), under a window's
	// StatsWindowMaxUnhealthyDuration (15 s): a window client held longer is
	// judged unhealthy and replaced by a fresh mint, the loop the hold exists
	// to stop. Nonpositive min disables the hold, and the rate limit is then
	// retried on the sequences' own schedule.
	CreateContractRateLimitBackoffMin time.Duration
	CreateContractRateLimitBackoffMax time.Duration
	// Nonpositive holds exactly d; above 1 is 1.
	CreateContractRateLimitJitter float64
	// Nil draws the rate-limit hold jitter from math/rand. Returns a value in
	// [0, n).
	createContractRateLimitRandomForTest func(n int64) int64

	// A companion contract answered no permission is one whose destination
	// registered no stream provide key, and it stays so for as long as the pair
	// lives: a provider built before the 2026-07 consolidation registers only its
	// public and network modes. A client's own traffic does not ride that lane to
	// an exit, but passive p2p signals, network quality hints and subprotocol
	// replies open it, and each new sequence asked about 8 times in its budget.
	//
	// After CompanionRefusalHoldAfter such answers in a row for a destination,
	// the client sends no companion contract request to that destination for a
	// hold of d, drawn with CreateContractRateLimitJitter, where d starts at
	// CompanionRefusalHoldMin and doubles per further answer up to
	// CompanionRefusalHoldMax. The first answers stay free: a same-network peer
	// can answer no permission while its provide registration commits, and five
	// cover the first 12 s of a sequence's retries. An answer arriving during a
	// hold was sent before it and steps nothing. A contract for the destination's
	// companion lane ends the streak, and so does a quiet spell longer than
	// CompanionRefusalHoldMax after a hold ended. Sequences wait out their
	// budget as before; only the requests stop. A non-positive
	// CompanionRefusalHoldMin disables the hold.
	CompanionRefusalHoldAfter int
	CompanionRefusalHoldMin   time.Duration
	CompanionRefusalHoldMax   time.Duration
	// How many refused destinations a client remembers. At the bound the one
	// whose hold ended first is dropped, which at worst costs it the free answers
	// again. A provider client can be asked to reach many destinations.
	CompanionRefusalMaxDestinations int
	// Test hook for the hold's jitter draw. Nil uses math/rand.
	companionRefusalRandomForTest func(n int64) int64

	// The requests a client pays for are its non-companion requests: the
	// platform escrows public, network and friends-and-family contracts from
	// the source's network. One of them answered InsufficientBalance says the
	// client's payer has nothing left, and every other one gets the same answer
	// until the balance changes. Each need's contract wait still asked every 1
	// to 5 s for its 30 s budget, about eight requests a need, each a control
	// request the platform answers after its client state query and a balance
	// proof.
	//
	// After that answer the client holds the requests it pays for for a hold
	// of d, drawn with CreateContractRateLimitJitter, where d starts at
	// OutOfBalanceHoldMin and doubles with each further such answer up to
	// OutOfBalanceHoldMax. When the hold ends, the next request it pays for
	// goes alone, as the probe, and the rest wait for its answer: another
	// InsufficientBalance holds the next step; a contract ends the hold; any
	// other outcome ends it too, since it says nothing about the balance. A
	// contract granted to any request the client pays for ends the hold at
	// once. An answer to a request sent before the running hold began steps
	// nothing. Companion requests are neither held nor hold: another network
	// can pay for them. See transfer_contract_balance_hold.go.
	//
	// Nothing disconnects and no status changes: sequences wait out their
	// budget and fail as they did with the answers, and the out-of-balance
	// status the client reported stands until a contract or the probe's next
	// answer. A restored balance is found at the next probe, within a step,
	// rather than at a need's next retry. A non-positive OutOfBalanceHoldMin
	// holds nothing.
	OutOfBalanceHoldMin time.Duration
	OutOfBalanceHoldMax time.Duration
	// Test hook for the hold's jitter draw. Nil uses math/rand.
	outOfBalanceRandomForTest func(n int64) int64

	// Every contract request carries a request id (CreateContract.request_id)
	// that a platform which dedupes it answers a repeat of with the contract
	// the first copy created. An id belongs to one operation: a contract need
	// (the same key, sequence index and size) from its first request until it
	// gets an answer or reaches its deadline. The transport's resends of a
	// request repeat its bytes, so they always share it, and a retry of the
	// need after a request that got no answer, such as a lost response, an
	// outcome-unknown error or an answer that the id is still being created,
	// reuses it, so a contract the first request did create is delivered
	// instead of a second one being escrowed.
	//
	// The operation ends, and its id with it, when the platform answers with a
	// contract or an error (including such an answer the out-of-band control
	// discarded), when the need's owner ends it at its deadline (a send
	// sequence's contract wait, SendBufferSettings.CreateContractTimeout, ends
	// it when the wait ends without a contract: endCreateContractNeed), or this
	// long after the id's first send, for an owner that never ends it. The
	// failed operation's outcome stays unknown, and a later request for the
	// same need is a new operation with a new id; nothing sends the old id
	// again. Its second effect is a second contract, escrowed and expiring on
	// its own, as a request without an id makes.
	//
	// So this is a need's deadline: no longer than the owners' own
	// (CreateContractTimeout), and within the platform's record of a created
	// contract (controller.ContractCreateRequestSettings.RecordTimeout, 1
	// minute from the record's write), which a retry sent before the deadline
	// must still find after its own request budget. An id is never shared by
	// two requests in flight. Non-positive sends no request id, as a release
	// before request ids did.
	CreateContractRequestIdTimeout time.Duration
	// How many contract needs keep a request id for a retry. At the bound the
	// id kept longest is dropped first, which at worst lets that need's retry
	// create a second contract, as before request ids. Non-positive keeps none:
	// every request gets a new id, which still covers the transport's resends.
	CreateContractRequestIdMaxCount int

	// Bounds the retries of a close report's out-of-band cleanup, the one
	// request that carries a checkpoint or final report once its native
	// delivery has lost the client lifecycle: every report made after the
	// client closed, and every earlier one still unacknowledged then. The
	// request is retried after no answer (a network error or a timeout), a 408,
	// a 429 or a 5xx, and never after any other answer: a 401 from a retired
	// identity or a rejected unknown contract ends it. Retrying is safe because
	// each report carries its identity (ReportId), so the platform applies an
	// exact repeat once. The first attempt is the request sent before, with its
	// RequestTimeout; the retries run inside the same admitted request, so the
	// client control's join, and the identity retirement of a window client
	// behind it, wait for them within this bound. A control without
	// SendControlWithRetry, the zero value and a MaxAttemptCount at or below 1
	// send once, as before; server-side contract expiry remains the backstop
	// when every attempt fails.
	CloseReportRetry OobRetrySettings
	// The most close reports a client delivers at once, each through a
	// ControlSync of its own: a retry worker, a manager worker that waits
	// for it, and the report's frame, each charged CloseReportSyncByteCount
	// to the client's close report ledger while it delivers. Past it a
	// report waits as what its frame is built from (closeReportDelivery),
	// its counts, identity and signed original, with no frame, no message
	// pool buffer and no goroutine, and reports are admitted in the order
	// they were made as an earlier one's delivery is acknowledged or ends.
	// None is dropped: every report still queued when the client closes
	// goes to the closed-client cleanup (CloseReportRetry), as an
	// unacknowledged one does. Derived from the memory target
	// (defaultContractManagerSettingsWithMemoryTarget): 8 on a phone, 64 at
	// and above 64 MiB and with no target. Non-positive takes the default's.
	CloseReportSyncMaxCount int
	// What the close report ledger charges a report while a ControlSync
	// delivers it. Non-positive takes the default's.
	CloseReportSyncByteCount ByteCount
	// What the close report ledger charges a report from its close until it
	// retires (acknowledged, or handed to the closed-client cleanup and
	// finished there), and beside it what the report holds past its counts:
	// its contract's key when this manager opened the contract, and its
	// signed original (closeReportDelivery.chargeByteCount). Non-positive
	// takes the default's.
	CloseReportByteCount ByteCount
	// The bytes of the close report ledger that reports hold from their
	// close until they retire, beside the CloseReportSyncMaxCount ControlSyncs
	// that deliver them. The ledger is the client's own. A report made while
	// these bytes are full is counted past them, in the same ledger
	// (TransferMemoryBudget.Count), and its close goes on at once: a close
	// never waits for its report (owner 2026-12-21, "Never wait": a report is
	// small work, about 256 bytes, never a large operation, and must not hold
	// up traffic). None is dropped: a report made after the client's close
	// goes to the closed-client cleanup, as a queued one does. What reports
	// past the share hold shows in ContractManagerStats
	// (CloseReportOverShareCount, CloseReportOverShareByteCount).
	// CloseReportHoldByteCount bounds them. Derived from the memory target
	// (defaultContractManagerSettingsWithMemoryTarget): a thirty-second of
	// it, at least 512 KiB, and 2 MiB at and above 64 MiB and with no target.
	// Non-positive takes the default's.
	CloseReportQueueByteCount ByteCount
	// The bytes the client's unretired reports may hold in all, in their share
	// and past it, before the manager sends no more contract requests of its
	// own. At and above it a request is refused as during a rate limit hold
	// (CreateContractRateLimitBackoffMin), and the need's contract wait asks
	// again on its own schedule; requests go out again once acknowledgements
	// bring the reports back under it. A contract request is the large
	// operation here: each contract it gets will close with a report. A close
	// still never waits, and nothing that retires a report waits on a
	// contract: reports go out on the control's sequences, which hold none.
	//
	// So while the platform acknowledges none of a client's reports, they
	// grow to this bound and past it only by the reports of contracts the
	// client already holds or is given: the final of each open and queued
	// send contract (a sequence holds its current contract and its announced
	// successor, and its queue what was granted before the bound was
	// reached), a zero final for each contract the platform asks the client
	// to close, and for each contract a peer sends on, its final and a
	// checkpoint each time a receive sequence ends while its sender may
	// resume it. A peer's contracts are that peer's requests, held at its own
	// bound, and are granted only while the platform answers it. When the
	// platform cannot be reached at all no contract is granted, so the
	// reports stop at what the client held, on an iOS device the 100-300 an
	// outage closes. Derived from the memory target
	// (defaultContractManagerSettingsWithMemoryTarget): twice
	// CloseReportQueueByteCount, 1.75 MiB (7168 reports of 256 bytes) at the
	// iOS device's 28 MiB, 4 MiB at and above 64 MiB and with no target.
	// Non-positive takes twice the reports' share.
	CloseReportHoldByteCount ByteCount

	// How many contracts the manager remembers as checkpointed once every
	// report of theirs succeeded and none was a final. The platform's close
	// request (CloseSequences) for a remembered contract that nothing holds
	// any more is answered with a final of (0, 0), which the platform turns
	// into a final with the checkpoint's count. Past the bound the oldest is
	// forgotten and answered as a contract with no record, which the platform
	// leaves to its expiry sweep; the sweep finalizes the checkpoint with the
	// same count. Non-positive remembers none.
	CloseRequestCheckpointRecordCount int
	// How long a remembered checkpoint answers a close request, from its
	// report's success. Non-positive remembers none.
	CloseRequestCheckpointRecordTimeout time.Duration
	// The most contract ids in one ContractsNoRecord, the answer to a close
	// request for contracts the client holds no record of. More ids go in
	// further frames. Non-positive sends one id a frame.
	ContractsNoRecordMaxCount int
	// How long the close worker waits to enqueue one ContractsNoRecord on the
	// control sequence. A refused answer is dropped: the platform treats a
	// client that never answers the same way. Non-positive does not wait.
	ContractsNoRecordSendTimeout time.Duration

	ProtocolVersion int

	// TODO remove
	LegacyCreateContract bool
	// TODO remove
	TrackUsedContracts bool
}

func (self *ContractManagerSettings) ContractsEnabled() bool {
	return self.NetworkEventTimeEnableContracts.Before(time.Now())
}

// One destination's no-permission streak on its companion lane.
type companionRefusal struct {
	// consecutive answers outside a hold
	refusalCount int
	// holds begun in this streak
	holdCount int
	// the end of the running or last hold, zero before any
	holdEnd time.Time
}

type ContractManager struct {
	ctx    context.Context
	cancel context.CancelFunc
	client *Client

	settings              *ContractManagerSettings
	closeReportDomainHash [32]byte
	closeInventory        originalCloseInventoryOwner
	wholeWorkInventory    originalWorkInventoryOwner
	originalWorkCapture   *OriginalWorkCaptureSettings
	contractCreation      originalContractCreationOwner

	mutex             sync.Mutex
	closed            bool
	workers           *lifecycleAdmission
	closeControlSyncs map[*ControlSync]bool
	// Protected by mutex. Close reports waiting for one of
	// CloseReportSyncMaxCount ControlSyncs, oldest first. Each holds what its
	// frame is built from and no frame; a delivering report's worker admits
	// the oldest as its own ControlSync ends, and hands every one to the
	// closed-client cleanup once the manager has closed. Non-empty only while
	// a ControlSync is registered.
	queuedCloseReports []*closeReportDelivery
	// The client's close report ledger, its own: CloseReportQueueByteCount
	// for what reports hold from their close until they retire, and a
	// CloseReportSyncByteCount for each of the CloseReportSyncMaxCount
	// ControlSyncs. Charged and released under mutex, so a report's charge
	// is admitted only when it leaves room for every ControlSync not yet
	// registered, and a ControlSync's always fits.
	closeReportLedger *TransferMemoryBudget
	// the settings the ledger is sized from, resolved at construction
	closeReportSyncMaxCount  int
	closeReportSyncByteCount ByteCount
	closeReportByteCount     ByteCount
	closeReportHoldByteCount ByteCount
	// Protected by mutex. What unretired reports hold in the ledger, in their
	// share and past it, and whether that has reached closeReportHoldByteCount,
	// which holds the manager's contract requests.
	closeReportsByteCount ByteCount
	closeReportHeld       bool
	// Report ownership outlives sequence indexes until delivery is acknowledged.
	pendingCloseReportKVs map[Id]*contractCloseReports
	// Protected by mutex. Contracts whose reported checkpoints succeeded, for
	// the platform's close requests after their reports retire.
	checkpointRecords contractCheckpointRecords
	// Protected by mutex. Consecutive contract requests refused as a rate
	// limit. See CreateContractRateLimitBackoffMin.
	createContractRateLimitCount int
	// Protected by mutex. Keys whose last contract request was refused as a
	// rate limit and not asked for since, so a send sequence that marked such a
	// successor requested asks for it again; only kept while a hold is
	// configured. A key leaves when it is asked for again or its queue is
	// flushed at its sequence's exit, and a refusal that arrives after the
	// flush adds none.
	createContractRateLimitedKeys map[ContractKey]bool
	// How many contract requests were refused as a rate limit. A sequence
	// holding a successor marked requested reads it once per write, and reads
	// the keys only when it has moved.
	createContractRateLimitRefusals atomic.Uint64
	// How many contracts have been queued for any key. A send sequence that
	// found its queue empty when its successor was due to be announced reads
	// it once per write, and looks at its queue again only when it has moved.
	queuedContractGeneration atomic.Uint64
	// Protected by mutex. How many holds have begun. A request records it when
	// admitted, under the lock that starts a hold, so a refusal of a request
	// admitted before the latest hold began is told apart in lock order. A
	// clock read cannot do it: a refusal reads its clock before it takes the
	// lock, so a request admitted in between looked sent after the hold began.
	createContractRateLimitHoldGeneration uint64
	// Protected by mutex. Keys whose requests the running hold has dropped,
	// so CreateContractRateLimitDropCount counts each once per hold, however
	// often its sequence asks. Reset when a hold starts.
	createContractRateLimitDroppedKeys map[ContractKey]bool
	// The end of the running or last rate-limit hold, nil before any. Written
	// under mutex with the count; read without it by the checks a send
	// sequence and a window make on every write and race
	// (createContractRateLimitHeld).
	createContractRateLimitHoldUntil atomic.Pointer[time.Time]

	// Protected by mutex. The no-permission streak of each destination refused
	// on its companion lane. See CompanionRefusalHoldMin.
	companionRefusals map[Id]*companionRefusal
	// Protected by mutex. The hold of the requests this client pays for after
	// an out-of-balance answer. See OutOfBalanceHoldMin.
	outOfBalance outOfBalanceHold
	// The end of the running out-of-balance hold's step, nil or zero when none
	// runs. Written under mutex; read without it by a send sequence's
	// successor check on every write (outOfBalanceHeld).
	outOfBalanceHoldUntil atomic.Pointer[time.Time]
	// Protected by mutex. The request id of each contract need whose request is
	// in flight, or got no answer, kept outside the queue generations, which a
	// need outlives between its retries. See CreateContractRequestIdTimeout.
	createContractRequestIds map[contractCreateRequest]*createContractRequestId

	// What each non-companion contract request carries, nil for nothing. The
	// bytes behind the pointer never change, so a swap cannot tear a request.
	windowDelegation atomic.Pointer[[]byte]
	// Every contract answers to this before use; nil for no check.
	destinationCheck atomic.Pointer[ContractDestinationCheckFunction]

	// `provideSecretKeys` retains all keys until app restart (typically system restart)
	// this makes it faster for clients to reconnect with existing contracts
	// otherwise the client will have to time out the send sequence and flush its pending contracts
	provideSecretKeys map[protocol.ProvideMode][]byte
	// Protected by mutex. The verifier of each provide mode's secret, keyed on
	// the mode's first contract and again after its key changes; at most one
	// per provide mode.
	provideVerifiers map[protocol.ProvideMode]*storedContractVerifier
	provideModes     map[protocol.ProvideMode]bool
	// provide paused overrides the set provide modes
	providePaused  bool
	provideMonitor *Monitor
	// Moves under mutex at each change to what Verify can accept: the provide
	// modes, the provide keys, the pause. A receive sequence whose contract was
	// refused only because this client did not provide its mode then may hear
	// it again once this has moved (`ReceiveBuffer.rejectReceiveSequenceRetransmitWithLock`).
	provideConfigurationVersion atomic.Uint64

	destinationContracts map[ContractKey]*contractQueue
	// Protected by mutex. Contract-free clients need no expiry worker; once
	// a contract is queued, the worker remains owned through its final flush.
	contractExpiryStarted bool
	// Raised under mutex by each queued contract; wakes a parked expiry
	// worker (see expireQueuedContracts).
	contractExpiryWake chan struct{}

	receiveNoContractClientIds map[Id]bool
	sendNoContractClientIds    map[Id]bool

	contractStatusCallbacks *CallbackList[*contractStatusCallbackWorker]
	// Multi-client windows install one nonblocking dispatcher per client and
	// coalesce all of those clients into the window's single callback worker.
	// Keeping this internal prevents a general caller from putting blocking work
	// back on HandleControlFrame.
	contractStatusDispatchCallbacks *CallbackList[ContractStatusFunction]

	localStats *ContractManagerStats

	// open contract usage, updated by the owning sequences and
	// emitted per epoch (see transfer_contract_stats.go)
	contractStatsLock      sync.Mutex
	contractStatsEntries   map[contractStatsKey]*contractStatsEntry
	contractStatsCallbacks *CallbackList[ContractStatsFunction]
	contractStatsStarted   bool
	// per-contract event sequence numbers, assigned under `contractStatsLock`
	// at snapshot time (see `emitContractStats`)
	contractStatsSequences map[Id]uint64
	// set by any change an emit would report (a registered, moved or closed
	// contract) and taken by the epoch worker; the wake lets a parked worker
	// resume (see `runContractStats`)
	contractStatsChanged atomic.Bool
	contractStatsWake    chan struct{}

	controlSyncProvide    *ControlSync
	controlSyncProvideOob *ControlSyncOob

	// Tests pause the drain/detach boundary and observe a competing opener.
	// Nil keeps production queue lifecycle unchanged.
	testingBeforeOpenContractQueueLock func(ContractKey)
	// Tests admit another request here, after a refusal has read its clock and
	// before it takes the manager lock. Nil in production.
	testingBeforeCreateContractRateLimitedLock func()
	// Nil test barrier pauses an owned background worker after its cleanup and
	// before joined completion.
	beforeWorkerDoneForTest func(string)
	// Nil test barrier pauses a provide ping after frame ownership is created.
	beforeProvidePingSendForTest func(*protocol.Frame)
	// Nil test barriers expose callback admission and manager join entry.
	beforeCallbackAdmissionLockForTest func()
	beforeCloseWaitForTest             func()
	// Observes each wake of the contract stats epoch worker.
	contractStatsWakeForTest func()
	// Observes each pass of the queued contract expiry worker.
	contractExpiryWakeForTest func()
	// Nil in production; exposes completed original creation before route selection.
	beforeOriginalCloseFrameForTest func(*protocol.CloseContract)
	// Nil test barriers expose shutdown before retry admission and first send.
	beforeCloseControlAdmissionForTest func(*protocol.Frame)
	beforeCloseControlSendForTest      func(*protocol.Frame)
	// Nil test barrier at the atomic queue-to-open ownership handoff.
	afterPollContractForTest func()
	// Nil in production; exposes each no-record answer before its control send.
	beforeContractsNoRecordSendForTest func(*protocol.ContractsNoRecord)
}

func NewContractManagerWithDefaults(ctx context.Context, client *Client) *ContractManager {
	return NewContractManager(ctx, client, DefaultContractManagerSettings())
}

func NewContractManager(
	ctx context.Context,
	client *Client,
	settings *ContractManagerSettings,
) *ContractManager {
	managerCtx, cancel := context.WithCancel(ctx)
	// at a minimum
	// - messages to/from the platform (ControlId) do not need a contract
	//   this is because the platform is needed to create contracts
	// - messages to self do not need a contract
	receiveNoContractClientIds := map[Id]bool{
		ControlId:         true,
		client.ClientId(): true,
	}
	sendNoContractClientIds := map[Id]bool{
		ControlId:         true,
		client.ClientId(): true,
	}

	contractManager := &ContractManager{
		ctx:                             managerCtx,
		cancel:                          cancel,
		client:                          client,
		settings:                        settings,
		closeReportDomainHash:           settings.CloseReportDomainHash,
		wholeWorkInventory:              originalWorkInventoryOwner{generation: NewId()},
		provideSecretKeys:               map[protocol.ProvideMode][]byte{},
		provideVerifiers:                map[protocol.ProvideMode]*storedContractVerifier{},
		provideModes:                    map[protocol.ProvideMode]bool{},
		providePaused:                   false,
		provideMonitor:                  NewMonitor(),
		destinationContracts:            map[ContractKey]*contractQueue{},
		contractExpiryWake:              make(chan struct{}, 1),
		receiveNoContractClientIds:      receiveNoContractClientIds,
		sendNoContractClientIds:         sendNoContractClientIds,
		contractStatusCallbacks:         NewCallbackList[*contractStatusCallbackWorker](),
		contractStatusDispatchCallbacks: NewCallbackList[ContractStatusFunction](),
		localStats:                      NewContractManagerStats(),
		contractStatsEntries:            map[contractStatsKey]*contractStatsEntry{},
		contractStatsCallbacks:          NewCallbackList[ContractStatsFunction](),
		contractStatsSequences:          map[Id]uint64{},
		contractStatsWake:               make(chan struct{}, 1),
		controlSyncProvide:              NewControlSync(managerCtx, client, "provide"),
		controlSyncProvideOob:           NewControlSyncOob(managerCtx, client, "provide-oob"),
		workers:                         newLifecycleAdmission(),
		closeControlSyncs:               map[*ControlSync]bool{},
	}
	func() {
		syncMaxCount := settings.CloseReportSyncMaxCount
		syncByteCount := settings.CloseReportSyncByteCount
		byteCount := settings.CloseReportByteCount
		queueByteCount := settings.CloseReportQueueByteCount
		if syncMaxCount <= 0 || syncByteCount <= 0 || byteCount <= 0 || queueByteCount <= 0 {
			// a non-positive setting takes the default's
			defaults := DefaultContractManagerSettings()
			if syncMaxCount <= 0 {
				syncMaxCount = defaults.CloseReportSyncMaxCount
			}
			if syncByteCount <= 0 {
				syncByteCount = defaults.CloseReportSyncByteCount
			}
			if byteCount <= 0 {
				byteCount = defaults.CloseReportByteCount
			}
			if queueByteCount <= 0 {
				queueByteCount = defaults.CloseReportQueueByteCount
			}
		}
		contractManager.closeReportSyncMaxCount = syncMaxCount
		contractManager.closeReportSyncByteCount = syncByteCount
		contractManager.closeReportByteCount = byteCount
		contractManager.closeReportHoldByteCount = settings.CloseReportHoldByteCount
		if contractManager.closeReportHoldByteCount <= 0 {
			contractManager.closeReportHoldByteCount = 2 * queueByteCount
		}
		contractManager.closeReportLedger = NewTransferMemoryBudget(
			queueByteCount + ByteCount(syncMaxCount)*syncByteCount,
		)
	}()

	if client.ClientId() != ControlId {
		contractManager.startWorker("provide ping", contractManager.providePing)
	}

	if directory, err := originalContractCreationDirectory(settings); err != nil {
		client.log.Errorf("[contract]original request custody configuration unavailable: %v", err)
	} else {
		contractManager.contractCreation.directory = directory
		if settings.OriginalContractCapture != nil {
			contractManager.contractCreation.scope = OriginalContractStoreScope{DomainHash: contractManager.closeReportDomainHash, ClientId: [16]byte(client.ClientId()), PublicKey: settings.OriginalContractCapture.PublicKey, SourceGeneration: settings.OriginalContractCapture.SourceGeneration}
		}
	}
	if settings.OriginalWorkCapture != nil {
		capture := *settings.OriginalWorkCapture
		contractManager.originalWorkCapture = &capture
		contractManager.startWorker("original work capture", contractManager.runOriginalWorkCapture)
	}

	return contractManager
}

// startWorker admits one manager-owned background loop before launch.
func (self *ContractManager) startWorker(name string, run func()) bool {
	if !self.workers.start() {
		return false
	}
	go func() {
		defer self.workers.finish()
		HandleError(run, self.client.Cancel)
		if self.beforeWorkerDoneForTest != nil {
			self.beforeWorkerDoneForTest(name)
		}
	}()
	return true
}

// Close prevents later manager work, cancels control retries, and requests
// callback and background-worker teardown without waiting.
func (self *ContractManager) Close() {
	self.mutex.Lock()
	if self.closed {
		self.mutex.Unlock()
		return
	}
	self.closed = true
	closeControlSyncs := make(
		[]*ControlSync,
		0,
		len(self.closeControlSyncs),
	)
	for controlSync := range self.closeControlSyncs {
		closeControlSyncs = append(closeControlSyncs, controlSync)
	}
	self.mutex.Unlock()

	self.cancel()
	self.workers.close()
	self.controlSyncProvide.Close()
	self.controlSyncProvideOob.Close()
	for _, controlSync := range closeControlSyncs {
		controlSync.Close()
	}
	for _, worker := range self.contractStatusCallbacks.Get() {
		worker.Close()
	}
}

// closeAndWait joins manager background/callback work and every registered
// control retry generation, or returns when ctx expires.
func (self *ContractManager) closeAndWait(ctx context.Context) error {
	self.Close()
	if self.beforeCloseWaitForTest != nil {
		self.beforeCloseWaitForTest()
	}
	var result error
	if err := waitForLifecycleDone(
		ctx,
		self.workers.Done(),
		"contract manager workers",
	); err != nil {
		result = errors.Join(result, err)
	}
	if err := self.controlSyncProvide.closeAndWait(ctx); err != nil {
		result = errors.Join(result, err)
	}
	if err := self.controlSyncProvideOob.closeAndWait(ctx); err != nil {
		result = errors.Join(result, err)
	}

	self.mutex.Lock()
	closeControlSyncs := make(
		[]*ControlSync,
		0,
		len(self.closeControlSyncs),
	)
	for controlSync := range self.closeControlSyncs {
		closeControlSyncs = append(closeControlSyncs, controlSync)
	}
	self.mutex.Unlock()
	for _, controlSync := range closeControlSyncs {
		if err := controlSync.closeAndWait(ctx); err != nil {
			result = errors.Join(result, err)
		}
	}
	if result == nil {
		// External cleanup callbacks keep their own report state after handoff.
		// No admitted sequence can add reports after the client's joined exit.
		self.mutex.Lock()
		self.pendingCloseReportKVs = nil
		self.checkpointRecords = contractCheckpointRecords{}
		self.mutex.Unlock()
	}
	return result
}

// expireQueuedContracts periodically closes queued contracts that no sequence
// took within `ContractQueueExpireTimeout` and removes the emptied queues.
// This bounds `destinationContracts` against orphans — e.g. a
// `CreateContractResult` that lands after the owning sequence exit-flushed its
// queue (`FlushContractQueue` force-remove) re-creates the queue entry, and if
// that destination is never used again (provider rotation) the entry would
// otherwise be retained forever.
//
// It arms one timer for its life. A pass that leaves `destinationContracts`
// empty parks the worker until `addContractToQueue` queues a contract, and
// passes resume an interval after that wake, so an idle manager costs no
// wakeups and a contract queued after the park still closes within its age
// cutoff or signed deadline plus one interval.
func (self *ContractManager) expireQueuedContracts() {
	timeout := self.settings.ContractQueueExpireTimeout
	// Absolute deadlines still retire idle reservations when enqueue-age
	// expiry is disabled. Poll independently enforces the exact deadline.
	interval := self.settings.ContractQueueExpireInterval
	if 0 < timeout && (interval <= 0 || timeout/2 < interval) {
		interval = max(time.Nanosecond, timeout/2)
	}

	// the contract manager is closing: close all still-queued (pending)
	// contracts so their escrow is released promptly. `closeContracts`
	// routes shutdown closes over the out-of-band api on a Background
	// context, since the client context (and the in-band transport) is
	// already closed.
	finalFlush := func() {
		pending := []*protocol.Contract{}
		func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()

			for contractKey, contractQueue := range self.destinationContracts {
				pending = append(pending, contractQueue.Flush(false)...)
				if contractQueue.IsDone() {
					delete(self.destinationContracts, contractKey)
				}
			}
		}()
		if 0 < len(pending) {
			if self.client.log.V(1).Enabled() {
				self.client.log.Infof("[contract]closing %d pending contracts on close\n", len(pending))
			}
			self.closeContracts(pending)
		}
	}

	// nil, never ready, when there are no periodic passes
	var passDue <-chan time.Time
	var passTimer *time.Timer
	if 0 < interval {
		passTimer = time.NewTimer(interval)
		defer passTimer.Stop()
		passDue = passTimer.C
	}
	// Whether nothing is queued. The wake a queued contract raised is taken
	// under the same lock, so only a contract queued after this check, which
	// raises it again, can end the park.
	parked := func() bool {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if len(self.destinationContracts) != 0 {
			return false
		}
		select {
		case <-self.contractExpiryWake:
		default:
		}
		return true
	}

	for {
		select {
		case <-self.ctx.Done():
			finalFlush()
			return
		case <-self.client.Done():
			// the manager ctx is the client's parent ctx; the client closing
			// is the shutdown signal
			finalFlush()
			return
		case <-passDue:
		}
		if self.contractExpiryWakeForTest != nil {
			self.contractExpiryWakeForTest()
		}

		var minEnqueueTime time.Time
		if 0 < timeout {
			minEnqueueTime = time.Now().Add(-timeout)
		}
		expired := self.expireQueuedContractsBefore(minEnqueueTime)
		if 0 < len(expired) {
			if self.client.log.V(1).Enabled() {
				self.client.log.Infof("[contract]expired %d queued contracts\n", len(expired))
			}
			// close outside the manager mutex: CloseContract re-takes it
			self.closeContracts(expired)
		}

		if parked() {
			select {
			case <-self.ctx.Done():
				finalFlush()
				return
			case <-self.client.Done():
				finalFlush()
				return
			case <-self.contractExpiryWake:
			}
		}
		passTimer.Reset(interval)
	}
}

// expireQueuedContractsBefore removes orphaned pending contracts while
// retaining the prefetched successor of every live send contract. A send
// sequence can use one small contract slowly for longer than the orphan expiry
// window; expiring its already-created successor turns the eventual boundary
// into a synchronous control-plane pause. The open contract is the ownership
// lease: sequence teardown removes it synchronously and force-flushes the
// successor queue, so skipping that queue does not make orphan retention
// unbounded.
func (self *ContractManager) expireQueuedContractsBefore(
	minEnqueueTime time.Time,
) []*protocol.Contract {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	expired := []*protocol.Contract{}
	for contractKey, contractQueue := range self.destinationContracts {
		if self.isNetworkPeerContract(contractKey) &&
			self.hasOpenContractForKeyWithLock(contractKey) {
			// Keep the newest successor even when it outlives the orphan
			// timeout, but do not retain every delayed/retried create result.
			// One unexpired stale successor makes rollover immediate;
			// retaining all of them would make a slow live sequence an
			// unbounded memory/escrow sink.
			expired = append(
				expired,
				contractQueue.ExpireBeforeKeepingNewest(minEnqueueTime)...,
			)
			continue
		}
		expired = append(expired, contractQueue.Expire(minEnqueueTime)...)
		if contractQueue.IsDone() {
			delete(self.destinationContracts, contractKey)
		}
	}
	return expired
}

func (self *ContractManager) providePing() {
	if self.settings.ProvidePingTimeout == 0 {
		return
	}

	// Wait for the client to finish wiring before our first send. This
	// goroutine is started from `NewContractManager`, which runs inside
	// `NewClientWithTag` before `initBuffers` constructs `sendBuffer`.
	// Without this gate the ping path can race the buffer wiring.
	select {
	case <-self.client.ReadyNotify():
	case <-self.ctx.Done():
		return
	}

	// used for logging states only
	logWait := false

	waitForProvide := func() bool {
		for {
			notify := self.provideMonitor.NotifyChannel()
			var provide bool
			func() {
				self.mutex.Lock()
				defer self.mutex.Unlock()

				if self.providePaused {
					provide = false
				} else {
					provide = self.provideModes[protocol.ProvideMode_Public] || self.provideModes[protocol.ProvideMode_PublicStream]
				}
			}()
			if provide {
				if logWait {
					logWait = false
					self.client.log.Infof("[contract]provide ping continue\n")
				}
				return true
			}
			if !logWait {
				logWait = true
				self.client.log.Infof("[contract]provide ping wait\n")
			}
			select {
			case <-self.ctx.Done():
				return false
			case <-notify:
			}
		}
	}

	lastPingTime := time.Time{}
	for {
		if !waitForProvide() {
			return
		}

		// uniform timeout with mean `ProvidePingTimeout`
		timeout := time.Duration(mathrand.Int64N(int64(2*self.settings.ProvidePingTimeout))) - time.Now().Sub(lastPingTime)
		if 0 < timeout {
			select {
			case <-self.ctx.Done():
				return
			case <-WakeupAfter(timeout, self.settings.ProvidePingTimeout):
			}
		} else {
			select {
			case <-self.ctx.Done():
				return
			default:
			}
		}

		ack := make(chan error)
		providePing := &protocol.ProvidePing{}
		frame, err := ToFrame(providePing, self.settings.ProtocolVersion)
		if err != nil {
			self.client.log.Infof("[contract]could not create provide ping frame = %s", err)
			return
		}
		if self.beforeProvidePingSendForTest != nil {
			self.beforeProvidePingSendForTest(frame)
		}
		if !self.client.SendControl(frame, func(err error) {
			select {
			case ack <- err:
			case <-self.ctx.Done():
			}
		}) {
			// SendControl transfers MessageBytes only on success. Shutdown keeps
			// ownership with this worker, so release it before the joined exit.
			MessagePoolReturn(frame.MessageBytes)
			return
		}
		// wait for the ack before sending another ping
		select {
		case err := <-ack:
			if err != nil {
				self.client.log.Infof("[contract]provide ping err = %s\n", err)
			}
		case <-self.ctx.Done():
			return
		}
		lastPingTime = time.Now()
	}
}

func (self *ContractManager) StandardContractTransferByteCount() ByteCount {
	return self.settings.StandardContractTransferByteCount
}

func (self *ContractManager) AddContractStatusCallback(contractStatusCallback ContractStatusFunction) func() {
	if self.beforeCallbackAdmissionLockForTest != nil {
		self.beforeCallbackAdmissionLockForTest()
	}
	self.mutex.Lock()
	if self.closed || !self.workers.start() {
		self.mutex.Unlock()
		return func() {}
	}
	worker := newContractStatusCallbackWorker(
		self.ctx,
		contractStatusCallback,
		self.settings.SequenceBufferSize,
		self.workers.finish,
	)
	callbackId := self.contractStatusCallbacks.Add(worker)
	self.mutex.Unlock()
	return func() {
		self.contractStatusCallbacks.Remove(callbackId)
		worker.Close()
	}
}

// addContractStatusDispatchCallback registers an internal callback whose only
// permitted work is a bounded, nonblocking Dispatch into a parent-owned
// worker. RemoteUserNatMultiClient uses it to avoid allocating a goroutine and
// SequenceBufferSize-sized ring for every exit when one coalescer per window is
// sufficient. RemoteUserNatProvider's callback also takes its own state lock and
// its NAT's retirement lock, one after the other, and waits for nothing else, so
// a caller must hold neither. Public callbacks continue through
// AddContractStatusCallback and retain independent failure containment.
func (self *ContractManager) addContractStatusDispatchCallback(
	contractStatusCallback ContractStatusFunction,
) func() {
	if contractStatusCallback == nil {
		return func() {}
	}
	self.mutex.Lock()
	if self.closed {
		self.mutex.Unlock()
		return func() {}
	}
	callbackId := self.contractStatusDispatchCallbacks.Add(contractStatusCallback)
	self.mutex.Unlock()
	return func() {
		self.contractStatusDispatchCallbacks.Remove(callbackId)
	}
}

// ContractStatusFunction
func (self *ContractManager) contractStatus(contractStatus *ContractStatus) {
	for _, dispatch := range self.contractStatusDispatchCallbacks.Get() {
		dispatch(contractStatus)
	}
	for _, contractStatusCallback := range self.contractStatusCallbacks.Get() {
		contractStatusCallback.Dispatch(contractStatus)
	}
}

/*
// ReceiveFunction
func (self *ContractManager) Receive(source TransferPath, frames []*protocol.Frame, peer Peer) {
	if source.IsControlSource() {
		for _, frame := range frames {
			self.handleControlFrame(nil, frame)
		}
	}
}
*/

func (self *ContractManager) HandleControlFrame(contractKey ContractKey, frame *protocol.Frame) error {
	return self.handleControlFrameForQueue(contractKey, nil, frame)
}

// Handles one contract result for either the current key or the exact queue
// generation that issued the request. A captured generation prevents a late
// response from reopening a route hint that its send sequence already retired.
func (self *ContractManager) handleControlFrameForQueue(
	contractKey ContractKey,
	ownedQueue *contractQueue,
	frame *protocol.Frame,
) error {
	switch frame.MessageType {
	case protocol.MessageType_TransferCreateContractResult:
		contracts, contractErrors := self.parseControlFrame(frame)
		if contractKey.CompanionContract {
			if 0 < len(contracts) {
				self.clearCompanionContractRefused(contractKey.Destination.DestinationId)
			}
			for _, contractError := range contractErrors {
				if contractError == protocol.ContractError_NoPermission {
					self.noteCompanionContractRefused(contractKey.Destination.DestinationId, time.Now())
				}
			}
		}
		for _, contract := range contracts {
			c := func() error {
				var contractStatus *ContractStatus
				defer func() {
					if contractStatus != nil {
						self.contractStatus(contractStatus)
					}
				}()
				var err error
				if ownedQueue == nil {
					err = self.addContract(contractKey, contract)
				} else {
					err = self.addContractToQueue(contractKey, ownedQueue, contract)
				}
				if errors.Is(err, errContractQueueDrained) {
					// The owning send sequence promoted or closed while this OOB
					// request was in flight. Retire the returned platform contract
					// without publishing it under a replacement queue generation.
					self.closeContracts([]*protocol.Contract{contract})
					return nil
				}
				if errors.Is(err, errContractDestinationRefused) {
					self.refuseContractDestination(contractKey, contract)
					return err
				}
				if err != nil {
					// contract rejected
					contractError := protocol.ContractError_Trust
					contractStatus = &ContractStatus{
						Key:   contractKey,
						Error: &contractError,
					}
					return err
				}
				storedContract := &protocol.StoredContract{}
				err = ProtoUnmarshal(contract.StoredContractBytes, storedContract)
				if err != nil {
					contractError := protocol.ContractError_Invalid
					contractStatus = &ContractStatus{
						Key:   contractKey,
						Error: &contractError,
					}
					return err
				}
				contractStatus = &ContractStatus{
					Key: contractKey,
				}
				return nil
			}
			if self.client.log.V(2).Enabled() {
				TraceWithReturn(
					"[contract]add",
					c,
				)
			} else {
				c()
			}
		}
		for _, contractError := range contractErrors {
			if self.client.log.V(1).Enabled() {
				self.client.log.Infof("[contract]error = %s\n", contractError)
			}
			c := func() {
				contractStatus := &ContractStatus{
					Key:   contractKey,
					Error: &contractError,
				}

				self.contractStatus(contractStatus)
			}
			if self.client.log.V(2).Enabled() {
				Trace(
					fmt.Sprintf("[contract]error = %s", contractError),
					c,
				)
			} else {
				c()
			}
		}
	}
	return nil
}

// frames are verified before calling to be from source ControlId
func (self *ContractManager) parseControlFrame(frame *protocol.Frame) (
	contracts []*protocol.Contract,
	contractErrors []protocol.ContractError,
) {
	addResult := func(v *protocol.CreateContractResult) {
		if contractError := v.Error; contractError != nil {
			contractErrors = append(contractErrors, *contractError)
		} else if contract := v.Contract; contract != nil {
			storedContract := &protocol.StoredContract{}
			err := ProtoUnmarshal(contract.StoredContractBytes, storedContract)
			if err != nil {
				return
			}

			contracts = append(contracts, contract)
		}
	}

	switch frame.MessageType {
	case protocol.MessageType_TransferCreateContractResult:
		b := make([]byte, len(frame.MessageBytes))
		copy(b, frame.MessageBytes)
		r := &protocol.CreateContractResult{}
		err := ProtoUnmarshal(b, r)
		if err == nil {
			addResult(r)
		}
	}
	return
}

func (self *ContractManager) GetProvideSecretKeys() map[protocol.ProvideMode][]byte {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	return maps.Clone(self.provideSecretKeys)
}

func (self *ContractManager) LoadProvideSecretKeys(provideSecretKeys map[protocol.ProvideMode][]byte) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	for provideMode, provideSecretKey := range provideSecretKeys {
		self.provideSecretKeys[provideMode] = provideSecretKey
	}
	self.provideConfigurationVersion.Add(1)
}

func (self *ContractManager) InitProvideSecretKeys() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	for i, _ := range protocol.ProvideMode_name {
		provideMode := protocol.ProvideMode(i)
		// Service is a relationship a client takes on by name. Its key comes from
		// `applyProvideModes` then, so a client that never provides it holds none
		// and the keys its owner saves stay as they were.
		if provideMode == protocol.ProvideMode_Service {
			continue
		}
		provideSecretKey, ok := self.provideSecretKeys[provideMode]
		if !ok {
			// generate a new key
			provideSecretKey = make([]byte, 32)
			_, err := rand.Read(provideSecretKey)
			if err != nil {
				panic(err)
			}
			self.provideSecretKeys[provideMode] = provideSecretKey
		}
	}
	self.provideConfigurationVersion.Add(1)
}

func (self *ContractManager) SetProvidePaused(providePaused bool) bool {
	changed := false
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		if self.providePaused != providePaused {
			self.providePaused = providePaused
			self.provideConfigurationVersion.Add(1)
			self.provideMonitor.NotifyAll()
			changed = true
		}
	}()
	if changed {
		self.reconcileInboundProviderStreams()
		if provideFrame, err := self.provideFrame(); err == nil && provideFrame != nil {
			self.controlSyncProvide.Send(
				provideFrame,
				nil,
				nil,
			)
		}
		return true
	}
	return false
}

// inboundProviderStreamPolicy converts provide registration into the policy
// applicable to endpoint StreamOpen state. Stream is return-traffic
// registration, not permission to originate a provider stream. Pause keeps
// only same-network provider streams, matching provideFrame and Verify.
func inboundProviderStreamPolicy(
	provideModes map[protocol.ProvideMode]bool,
	providePaused bool,
) (allowAny bool, allowNetwork bool) {
	allowNetwork = provideModes[protocol.ProvideMode_Network]
	if !providePaused {
		allowAny =
			provideModes[protocol.ProvideMode_FriendsAndFamily] ||
				provideModes[protocol.ProvideMode_Public] ||
				provideModes[protocol.ProvideMode_PublicStream]
	}
	return
}

func (self *ContractManager) inboundProviderStreamPolicy() (allowAny bool, allowNetwork bool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	allowAny, allowNetwork = inboundProviderStreamPolicy(self.provideModes, self.providePaused)
	if self.client != nil && self.client.settings != nil && self.client.settings.ProviderStreamNetworkOnly {
		allowAny = false
	}
	return
}

func (self *ContractManager) reconcileInboundProviderStreams() {
	if self.client.streamManager == nil || self.client.peerManager == nil {
		return
	}
	allowAny, allowNetwork := self.inboundProviderStreamPolicy()
	self.client.streamManager.reconcileInboundProviderStreams(allowAny, allowNetwork)
}

func (self *ContractManager) IsProvidePaused() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	return self.providePaused
}

// provideFrame builds the provide that registers the current provide keys, and
// advertises whether this client serves post-quantum encryption sessions
// (`EncryptionSessionManager.ServesPostQuantumEncryption`). Provider discovery
// narrows a post-quantum client to modern providers, and the declaration is
// what makes a provider holding only a Network key modern; a request that sets
// `post_quantum_encryption` filters on it directly.
func (self *ContractManager) provideFrame() (*protocol.Frame, error) {
	// read before taking the manager lock: the session manager has its own
	postQuantumEncryption := false
	if encryptionSessionManager := self.client.EncryptionSessionManager(); encryptionSessionManager != nil {
		postQuantumEncryption = encryptionSessionManager.ServesPostQuantumEncryption()
	}

	self.mutex.Lock()
	defer self.mutex.Unlock()

	var provide *protocol.Provide
	if self.providePaused {
		// pause stops providing to public/ff only.
		// keep ProvideMode_Stream to allow return traffic and
		// ProvideMode_Network so network peers never fall back to stream, if set
		provideKeys := []*protocol.ProvideKey{}
		for provideMode, allow := range self.provideModes {
			if allow && (provideMode == protocol.ProvideMode_Stream || provideMode == protocol.ProvideMode_Network) {
				provideSecretKey, ok := self.provideSecretKeys[provideMode]
				if ok {
					provideKeys = append(provideKeys, &protocol.ProvideKey{
						Mode:             provideMode,
						ProvideSecretKey: provideSecretKey,
					})
				} else {
					self.client.log.Infof("[contract]missing provide key for %d. Will omit.\n", provideMode)
				}
			}
		}

		provide = &protocol.Provide{
			Keys:                  provideKeys,
			PostQuantumEncryption: postQuantumEncryption,
		}
	} else {
		provideKeys := []*protocol.ProvideKey{}
		for provideMode, allow := range self.provideModes {
			if allow {
				provideSecretKey, ok := self.provideSecretKeys[provideMode]
				if ok {
					provideKeys = append(provideKeys, &protocol.ProvideKey{
						Mode:             provideMode,
						ProvideSecretKey: provideSecretKey,
					})
				} else {
					self.client.log.Infof("[contract]missing provide key for %d. Will omit.\n", provideMode)
				}
			}
		}

		provide = &protocol.Provide{
			Keys:                  provideKeys,
			PostQuantumEncryption: postQuantumEncryption,
		}
	}
	provideFrame, err := ToFrame(provide, self.settings.ProtocolVersion)
	if err != nil {
		self.client.log.Infof("[contract]could not create provide frame = %s", err)
		return nil, err
	}
	return provideFrame, nil
}

func (self *ContractManager) SetProvideModesWithReturnTraffic(provideModes map[protocol.ProvideMode]bool) {
	self.SetProvideModesWithReturnTrafficWithAckCallback(provideModes, func(err error) {})
}

// clients must enable `ProvideMode_Stream` to allow return traffic
func (self *ContractManager) SetProvideModesWithReturnTrafficWithAckCallback(provideModes map[protocol.ProvideMode]bool, ackCallback func(err error)) {
	updatedProvideModes := map[protocol.ProvideMode]bool{}
	maps.Copy(updatedProvideModes, provideModes)
	updatedProvideModes[protocol.ProvideMode_Stream] = true
	self.SetProvideModesWithAckCallback(updatedProvideModes, ackCallback)
}

func (self *ContractManager) SetProvideModes(provideModes map[protocol.ProvideMode]bool) {
	self.SetProvideModesWithAckCallback(provideModes, func(err error) {})
}

// applyProvideModes generates any missing provide secret keys and updates the
// active provide modes. The provide frame must be (re)sent afterward to register
// the change with the platform.
func (self *ContractManager) applyProvideModes(provideModes map[protocol.ProvideMode]bool) {
	self.mutex.Lock()

	// keep all keys (see note on `provideSecretKeys`)
	for provideMode, allow := range provideModes {
		if allow {
			provideSecretKey, ok := self.provideSecretKeys[provideMode]
			if !ok {
				// generate a new key
				provideSecretKey = make([]byte, 32)
				_, err := rand.Read(provideSecretKey)
				if err != nil {
					panic(err)
				}
				self.provideSecretKeys[provideMode] = provideSecretKey
			}
		}
	}

	self.provideModes = maps.Clone(provideModes)
	self.provideConfigurationVersion.Add(1)
	self.provideMonitor.NotifyAll()
	self.mutex.Unlock()

	// Reconcile after publishing the new local policy and outside the manager
	// lock: stream cancellation can fan into route/transport teardown.
	self.reconcileInboundProviderStreams()
}

func (self *ContractManager) SetProvideModesWithAckCallback(provideModes map[protocol.ProvideMode]bool, ackCallback func(err error)) {
	self.applyProvideModes(provideModes)
	if provideFrame, err := self.provideFrame(); err != nil {
		ackCallback(err)
	} else if provideFrame != nil {
		self.controlSyncProvide.Send(
			provideFrame,
			nil,
			ackCallback,
		)
	} else {
		ackCallback(nil)
	}
}

// SetProvideModesWithReturnTrafficWithOobAckCallback is like
// SetProvideModesWithReturnTrafficWithAckCallback, but registers the provide via
// the out-of-band control, so the ack means the platform has committed the
// provide secret (the in-band control ack only means the message was delivered).
// Use this when a caller must wait for the secret to be registered before using
// the client — e.g. the return path of a multi-client client, whose companion
// (Stream) contracts are verified against this secret.
func (self *ContractManager) SetProvideModesWithReturnTrafficWithOobAckCallback(provideModes map[protocol.ProvideMode]bool, ackCallback func(err error)) {
	updatedProvideModes := map[protocol.ProvideMode]bool{}
	maps.Copy(updatedProvideModes, provideModes)
	updatedProvideModes[protocol.ProvideMode_Stream] = true
	self.SetProvideModesWithOobAckCallback(updatedProvideModes, ackCallback)
}

func (self *ContractManager) SetProvideModesWithOobAckCallback(provideModes map[protocol.ProvideMode]bool, ackCallback func(err error)) {
	self.applyProvideModes(provideModes)
	if provideFrame, err := self.provideFrame(); err != nil {
		ackCallback(err)
	} else if provideFrame != nil {
		self.controlSyncProvideOob.Send(
			provideFrame,
			ackCallback,
		)
	} else {
		ackCallback(nil)
	}
}

func (self *ContractManager) GetProvideModes() map[protocol.ProvideMode]bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	return maps.Clone(self.provideModes)
}

// The provider's check of a contract it receives, on the receive sequence's
// goroutine: the tag under the provide mode's secret (VerifyStoredContract),
// checked with the mode's keyed MAC, so a check allocates nothing.
func (self *ContractManager) Verify(storedContractHmac []byte, storedContractBytes []byte, provideMode protocol.ProvideMode) bool {
	verified, _, _ := self.verifyProvided(storedContractHmac, storedContractBytes, provideMode)
	return verified
}

// Verify, and whether this client provides the contract's mode now, with the
// provide configuration version that answer holds for. A contract refused
// because the mode is paused, not provided or has no key is refused for this
// client's configuration, not for its own bytes: a client restarted in place
// provides its modes a moment after it can receive, and a contract for one of
// them that reaches it first verifies once it does.
func (self *ContractManager) verifyProvided(
	storedContractHmac []byte,
	storedContractBytes []byte,
	provideMode protocol.ProvideMode,
) (verified bool, provided bool, provideConfigurationVersion uint64) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	provideConfigurationVersion = self.provideConfigurationVersion.Load()

	// when paused, only allow ProvideMode_Stream for return traffic and
	// ProvideMode_Network for network peers (pause stops public/ff only)
	if self.providePaused && provideMode != protocol.ProvideMode_Stream && provideMode != protocol.ProvideMode_Network {
		return false, false, provideConfigurationVersion
	}

	if !self.provideModes[provideMode] {
		return false, false, provideConfigurationVersion
	}

	provideSecretKey, ok := self.provideSecretKeys[provideMode]
	if !ok {
		// provide mode is not enabled
		return false, false, provideConfigurationVersion
	}

	// VerifyStoredContract, with the provide mode's keyed MAC
	verifier := self.provideVerifiers[provideMode]
	if verifier == nil || !verifier.keyedWith(provideSecretKey) {
		verifier = newStoredContractVerifier(provideSecretKey)
		self.provideVerifiers[provideMode] = verifier
	}
	verified = verifier.verifyAt(self.settings, storedContractBytes, storedContractHmac, time.Now())
	if verified {
		self.admitOriginalWork(storedContractBytes)
	}
	return verified, true, provideConfigurationVersion
}

func (self *ContractManager) GetProvideSecretKey(provideMode protocol.ProvideMode) ([]byte, bool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if !self.provideModes[provideMode] {
		return nil, false
	}

	provideSecretKey, ok := self.provideSecretKeys[provideMode]
	return provideSecretKey, ok
}

func (self *ContractManager) RequireProvideSecretKey(provideMode protocol.ProvideMode) []byte {
	secretKey, ok := self.GetProvideSecretKey(provideMode)
	if !ok {
		panic(fmt.Errorf("Missing provide secret for %s", provideMode))
	}
	return secretKey
}

func (self *ContractManager) AddNoContractPeer(clientId Id) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.sendNoContractClientIds[clientId] = true
	self.receiveNoContractClientIds[clientId] = true
}

func (self *ContractManager) SendNoContract(destinationId Id) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if allow, ok := self.sendNoContractClientIds[destinationId]; ok {
		return allow
	}

	if !self.settings.ContractsEnabled() {
		return true
	}

	return false
}

func (self *ContractManager) ReceiveNoContract(sourceId Id) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if allow, ok := self.receiveNoContractClientIds[sourceId]; ok {
		return allow
	}

	if !self.settings.ContractsEnabled() {
		return true
	}

	return false
}

func (self *ContractManager) TakeContract(
	ctx context.Context,
	contractKey ContractKey,
	timeout time.Duration,
) *protocol.Contract {
	contractQueue := self.openContractQueue(contractKey)
	defer self.closeContractQueue(contractKey, contractQueue)

	enterTime := time.Now()
	// One timer for the call's deadline, armed at its first wait. A queue
	// notification that brings no contract leaves it armed.
	var timeoutTimer *time.Timer
	defer func() {
		if timeoutTimer != nil {
			timeoutTimer.Stop()
		}
	}()
	for {
		notify := contractQueue.updateMonitor.NotifyChannel()
		var minEnqueueTime time.Time
		if 0 < self.settings.ContractQueueExpireTimeout &&
			!(self.isNetworkPeerContract(contractKey) &&
				self.hasOpenContractForKey(contractKey)) {
			minEnqueueTime = time.Now().Add(-self.settings.ContractQueueExpireTimeout)
		}
		var contract *protocol.Contract
		var storedContract *protocol.StoredContract
		var expired []*protocol.Contract
		func() {
			// Queue removal and open ownership are one manager-to-queue lock
			// boundary, shared with the platform's close lookup.
			self.mutex.Lock()
			defer self.mutex.Unlock()
			contract, expired = contractQueue.Poll(minEnqueueTime)
			if self.afterPollContractForTest != nil {
				self.afterPollContractForTest()
			}
			if contract != nil {
				parsed := &protocol.StoredContract{}
				if err := ProtoUnmarshal(contract.StoredContractBytes, parsed); err == nil {
					storedContract = parsed
					if contractId, err := IdFromBytes(parsed.ContractId); err == nil {
						self.localStats.ContractOpenCount += 1
						self.localStats.ContractOpenByteCounts[contractId] = ByteCount(parsed.TransferByteCount)
						self.localStats.ContractOpenKeys[contractId] = contractKey
					}
				}
			}
		}()
		if 0 < len(expired) {
			// stale queued contracts may already be force-closed server-side;
			// close them rather than handing them to a sequence
			self.closeContracts(expired)
		}

		if contract == nil && contractQueue.Drained() {
			// the queue was force-removed (e.g., the owning send sequence closed).
			// notifications now go to a fresh queue at this key; bail out instead
			// of waiting forever on this orphan's monitor.
			return nil
		}

		if contract != nil {
			if self.contractDestinationAllowed(contractKey, storedContract) {
				return contract
			}
			// Queued before the check was installed, or before the destination's
			// expected key moved. The next queued contract answers for itself,
			// and each pass here spends one.
			self.refuseContractDestination(contractKey, contract)
			continue
		}

		if timeout < 0 {
			select {
			case <-self.ctx.Done():
				return nil
			case <-ctx.Done():
				return nil
			case <-notify:
			}
		} else if timeout == 0 {
			return nil
		} else {
			remainingTimeout := enterTime.Add(timeout).Sub(time.Now())
			if remainingTimeout <= 0 {
				return nil
			}
			if timeoutTimer == nil {
				timeoutTimer = time.NewTimer(remainingTimeout)
			}
			select {
			case <-self.ctx.Done():
				return nil
			case <-ctx.Done():
				return nil
			case <-notify:
			case <-timeoutTimer.C:
				return nil
			}
		}
	}
}

// Whether the queue for this key holds a contract that a take would hand out
// now: enqueued within the expiry window and before its signed deadline. A
// sequence whose successor is already queued has nothing to request. Read-only:
// it neither creates a queue nor expires anything.
func (self *ContractManager) hasQueuedContract(contractKey ContractKey) bool {
	if self.settings.LegacyCreateContract {
		contractKey = contractKey.Legacy()
	}
	var minEnqueueTime time.Time
	if 0 < self.settings.ContractQueueExpireTimeout {
		minEnqueueTime = time.Now().Add(-self.settings.ContractQueueExpireTimeout)
	}
	contractQueue := func() *contractQueue {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		return self.destinationContracts[contractKey]
	}()
	return contractQueue != nil && contractQueue.hasContract(minEnqueueTime)
}

func (self *ContractManager) hasOpenContractForKey(contractKey ContractKey) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.hasOpenContractForKeyWithLock(contractKey)
}

func (self *ContractManager) hasOpenContractForKeyWithLock(contractKey ContractKey) bool {
	if self.settings.LegacyCreateContract {
		contractKey = contractKey.Legacy()
	}
	for _, openContractKey := range self.localStats.ContractOpenKeys {
		if self.settings.LegacyCreateContract {
			openContractKey = openContractKey.Legacy()
		}
		if openContractKey == contractKey {
			return true
		}
	}
	return false
}

func (self *ContractManager) addContract(contractKey ContractKey, contract *protocol.Contract) error {
	contractQueue := self.openContractQueue(contractKey)
	defer self.closeContractQueue(contractKey, contractQueue)
	return self.addContractToQueue(contractKey, contractQueue, contract)
}

// Validates and adds a result only to the queue generation that owns the
// corresponding request. The queue itself linearizes add against drain.
func (self *ContractManager) addContractToQueue(
	contractKey ContractKey,
	contractQueue *contractQueue,
	contract *protocol.Contract,
) error {
	storedContract := &protocol.StoredContract{}
	err := ProtoUnmarshal(contract.StoredContractBytes, storedContract)
	if err != nil {
		return err
	}

	sourceId, err := IdFromBytes(storedContract.SourceId)
	if err != nil {
		return fmt.Errorf("Contract source id malformed: %w", err)
	}
	if sourceId != self.client.ClientId() {
		return fmt.Errorf("Contract source must be this client: %s<>%s", sourceId, self.client.ClientId())
	}
	self.admitOriginalWork(contract.StoredContractBytes)

	if !self.contractDestinationAllowed(contractKey, storedContract) {
		return errContractDestinationRefused
	}

	if self.client.log.V(1).Enabled() {
		self.client.log.Infof("[contract]add %s %s\n", self.client.ClientId(), contractKey.Destination)
	}

	// Linearize result publication with Close. Once shutdown's final flush
	// starts, a returned reservation must use the existing retired-result close
	// path, never repopulate a queue that no worker will consume or flush again.
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.closed || self.ctx.Err() != nil || self.client.IsDone() {
		return errContractQueueDrained
	}
	if err := contractQueue.Add(contract, storedContract); err != nil {
		return err
	}
	self.queuedContractGeneration.Add(1)
	if !self.contractExpiryStarted {
		// This admission shares Close's lock, so a successfully queued result
		// always has a joined final-flush owner, even when expiry is disabled.
		self.contractExpiryStarted = self.startWorker("contract expiry", self.expireQueuedContracts)
	}
	// a parked expiry worker resumes its passes
	select {
	case self.contractExpiryWake <- struct{}{}:
	default:
	}
	return nil
}

// Sets the signed bytes that each later non-companion contract request carries,
// which the platform seals unchanged into that contract. They are copied, and
// empty means none. A contract already issued, queued or requested keeps what it
// was requested with, so a re-sign reaches the next contract and no live one. A
// companion request carries none: the platform gives it its forward contract's
// seals. Safe for concurrent use.
func (self *ContractManager) SetWindowDelegation(delegation []byte) {
	if len(delegation) == 0 {
		self.windowDelegation.Store(nil)
		return
	}
	cloned := bytes.Clone(delegation)
	self.windowDelegation.Store(&cloned)
}

// Installs a check that every contract answers to before it is used: as a
// `CreateContract` result reaches a queue, and again as a sequence takes it, so
// one queued before this call or before the destination's expected key moved is
// caught too. A session key the fetcher finds answers to it as well, so no key
// reaches a session unchecked. A refused contract is closed unused, spends
// nothing, and reports `ContractError_Trust` on `AddContractStatusCallback`.
//
// None is set by default, and nil clears it. Install it before the client
// sends: a contract a sequence already holds is not asked again. Safe for
// concurrent use.
func (self *ContractManager) SetContractDestinationCheck(check ContractDestinationCheckFunction) {
	if check == nil {
		self.destinationCheck.Store(nil)
		return
	}
	self.destinationCheck.Store(&check)
}

// Whether a contract for `contractKey` may be used. A sequence could fall back to
// the outer `Contract` copy of the key, which nothing signs, so this reads only
// the stored contract, and a key that is not there refuses. Nil means the stored
// bytes did not parse.
func (self *ContractManager) contractDestinationAllowed(contractKey ContractKey, storedContract *protocol.StoredContract) bool {
	if self.destinationCheck.Load() == nil {
		return true
	}
	if storedContract == nil {
		return false
	}
	destinationId, err := IdFromBytes(storedContract.DestinationId)
	if err != nil || destinationId != contractKey.Destination.DestinationId {
		return false
	}
	return self.destinationKeyAllowed(destinationId, storedContract.DestinationClientPublicKey)
}

// Retires a contract the check refused: it closes with nothing spent, and the
// status tells whoever watches this destination.
func (self *ContractManager) refuseContractDestination(contractKey ContractKey, contract *protocol.Contract) {
	self.client.log.Infof("[contract]refused destination %s\n", contractKey.Destination)
	self.closeContracts([]*protocol.Contract{contract})
	contractError := protocol.ContractError_Trust
	self.contractStatus(&ContractStatus{
		Key:   contractKey,
		Error: &contractError,
	})
}

// Whether `destinationClientPublicKey` is a key this client accepts for
// `destinationId`, which any key is with no check set.
func (self *ContractManager) destinationKeyAllowed(destinationId Id, destinationClientPublicKey []byte) bool {
	check := self.destinationCheck.Load()
	if check == nil {
		return true
	}
	if len(destinationClientPublicKey) != ed25519.PublicKeySize {
		return false
	}
	allowed := false
	HandleError(func() {
		allowed = (*check)(destinationId, destinationClientPublicKey)
	})
	return allowed
}

// Coalesces an identical pending request within its exact queue generation.
// Completion releases admission; this is not remote exactly-once semantics.
// Dropped while a rate limit holds this client's requests (see
// CreateContractRateLimitBackoffMin); the caller asks again on its own schedule.
func (self *ContractManager) CreateContract(contractKey ContractKey, contractSeqIndex uint64, minByteCount ByteCount) {
	self.createContract(contractKey, contractSeqIndex, minByteCount)
}

// CreateContract, reporting whether a request for the contract is in flight
// afterwards: this one, or an identical pending one it joined. False when
// nothing was sent: the manager is closed, a rate-limit hold, a companion
// refusal hold or an out-of-balance hold is running, the queue generation is
// drained, the frame could not be built, or the destination is this client
// itself. A caller
// that marks the contract requested must not do so on false, or a request a
// hold dropped is never made.
//
// A client never asks for a contract to itself. Its sends to itself stay in
// the client (the loopback in `enqueueSendPack`), so such a contract carries
// nothing, and the platform refuses it as Invalid (a self-pair names one
// client as both parties, and no close of that client can settle it). A
// sequence toward this client's own id reaches here only around the
// loopback: the encrypted control carrier of a peer session packs straight
// into the send buffer (`SendBuffer.SendEncryptedControl`).
func (self *ContractManager) createContract(contractKey ContractKey, contractSeqIndex uint64, minByteCount ByteCount) bool {
	if destinationId := contractKey.Destination.DestinationId; destinationId != (Id{}) && destinationId == self.client.ClientId() {
		if self.client.log.V(1).Enabled() {
			self.client.log.Infof("[contract]no contract to self %s\n", contractKey.Destination.DestinationId)
		}
		return false
	}
	// The external OOB owns transport and frame buffers; this manager owns its
	// callback until it has consumed or closed every returned reservation. The
	// generator joins the Client before closing OOB admission, so retaining this
	// owner also retains permission for the callback's bounded shutdown close.
	// how many holds had begun when the request was admitted, read under the
	// lock that starts a hold, so a refusal can tell a request admitted before
	// the latest hold from one admitted after it
	var sentHoldGeneration uint64
	// a request the client pays for, as the out-of-balance hold admitted it
	paidByClient := outOfBalancePaidByClient(contractKey) && 0 < self.settings.OutOfBalanceHoldMin
	var balanceAdmission outOfBalanceAdmission
	admitted := func() bool {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.closed {
			return false
		}
		now := time.Now()
		if contractKey.CompanionContract && self.companionContractHeldWithLock(contractKey.Destination.DestinationId, now) {
			return false
		}
		if self.closeReportHeld {
			// the reports this client cannot retire hold its new contracts
			// (ContractManagerSettings.CloseReportHoldByteCount)
			self.localStats.CloseReportHoldDropCount += 1
			return false
		}
		if self.createContractRateLimitHeld(now) {
			if !self.createContractRateLimitDroppedKeys[contractKey] {
				if self.createContractRateLimitDroppedKeys == nil {
					self.createContractRateLimitDroppedKeys = map[ContractKey]bool{}
				}
				self.createContractRateLimitDroppedKeys[contractKey] = true
				self.localStats.CreateContractRateLimitDropCount += 1
			}
			return false
		}
		if paidByClient {
			var ok bool
			if balanceAdmission, ok = self.admitOutOfBalanceWithLock(contractKey, now); !ok {
				return false
			}
		}
		if !self.workers.start() {
			self.withdrawOutOfBalanceProbeWithLock(balanceAdmission)
			return false
		}
		// asked for again: no longer a refused key
		delete(self.createContractRateLimitedKeys, contractKey)
		sentHoldGeneration = self.createContractRateLimitHoldGeneration
		return true
	}()
	if !admitted {
		return false
	}

	// Retain ownership through the asynchronous callback. A route promotion can
	// force-remove and drain this exact generation while the request is in
	// flight; the callback then rejects and closes its stale result instead of
	// reopening the old key.
	contractQueue := self.openContractQueue(contractKey)
	request := contractCreateRequest{
		key:               contractKey,
		seqIndex:          contractSeqIndex,
		transferByteCount: self.contractByteCount(contractKey, contractSeqIndex, minByteCount),
	}
	if begun, pending := contractQueue.beginCreate(request); !begun {
		// joined one in flight, whose answer the hold reads as admitted
		self.withdrawOutOfBalanceProbe(balanceAdmission)
		self.closeContractQueue(contractKey, contractQueue)
		self.workers.finish()
		return pending
	}
	finish := func() {
		defer self.workers.finish()
		contractQueue.finishCreate(request)
		self.closeContractQueue(contractKey, contractQueue)
	}
	// The earliest send whose answer this request can get: a request that
	// repeats an id is answered with what the id's first copy created, so its
	// contracts were made after that first send. Bounds the platform clock
	// samples of the answer (platform_clock.go).
	var requestIdFirstSendTime time.Time
	// The request id for this request (see CreateContractRequestIdTimeout): the
	// id of the need's last request when that one got no answer, within the
	// timeout of the id's first send, and no request with it is in flight;
	// otherwise a new id. A new id replaces the need's old one, so an old
	// request still in flight, from a queue generation a route promotion
	// retired, finishes without touching it. False when request ids are off.
	requestId, identified := func() (Id, bool) {
		timeout := self.settings.CreateContractRequestIdTimeout
		if timeout <= 0 {
			return Id{}, false
		}
		now := time.Now()
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if entry, ok := self.createContractRequestIds[request]; ok && entry.reusable(now, timeout) {
			entry.inFlight = true
			requestIdFirstSendTime = entry.createTime
			return entry.requestId, true
		}
		requestId := NewId()
		maxCount := self.settings.CreateContractRequestIdMaxCount
		if maxCount <= 0 {
			return requestId, true
		}
		if self.createContractRequestIds == nil {
			self.createContractRequestIds = map[contractCreateRequest]*createContractRequestId{}
		}
		delete(self.createContractRequestIds, request)
		for maxCount <= len(self.createContractRequestIds) {
			// the id kept longest, which an expired one is
			var oldestRequest contractCreateRequest
			var oldest *createContractRequestId
			for candidateRequest, candidate := range self.createContractRequestIds {
				if oldest == nil || candidate.createTime.Before(oldest.createTime) {
					oldestRequest, oldest = candidateRequest, candidate
				}
			}
			delete(self.createContractRequestIds, oldestRequest)
		}
		self.createContractRequestIds[request] = &createContractRequestId{
			requestId:  requestId,
			createTime: now,
			inFlight:   true,
		}
		return requestId, true
	}()

	streamVersion := uint32(DefaultStreamVersion)
	senderRole := contractKey.EncryptionRole.toProtobuf()

	createContract := &protocol.CreateContract{
		DestinationId:     contractKey.Destination.DestinationId.Bytes(),
		IntermediaryIds:   contractKey.IntermediaryIds.Bytes(),
		TransferByteCount: uint64(request.transferByteCount),
		Companion:         contractKey.CompanionContract,
		ForceStream:       &contractKey.ForceStream,
		StreamVersion:     &streamVersion,
		SenderRole:        &senderRole,
	}
	if !contractKey.CompanionContract {
		if delegation := self.windowDelegation.Load(); delegation != nil {
			createContract.WindowDelegation = *delegation
		}
	}
	if identified {
		createContract.RequestId = requestId.Bytes()
	}
	if self.settings.TrackUsedContracts {
		createContract.UsedContractIds = contractQueue.UsedContractIdBytes()
	}
	frame, err := ToFrame(createContract, self.settings.ProtocolVersion)
	if err != nil {
		if identified {
			// Never sent: the id keeps its standing. A kept id, which an
			// earlier unanswered request may have created a contract under,
			// stays kept for the need's next request.
			self.finishCreateContractRequestId(request, requestId, false)
		}
		self.withdrawOutOfBalanceProbe(balanceAdmission)
		finish()
		self.client.log.Infof("[contract]could not create contract frame = %s", err)
		return false
	}

	if self.client.log.V(1).Enabled() {
		self.client.log.Infof("[contract]create %s %s\n", self.client.ClientId(), contractKey.Destination)
	}

	self.beginOriginalWorkCreate()
	originalRequest := self.captureOriginalContractRequest(frame)
	sendTime := time.Now()
	if !requestIdFirstSendTime.IsZero() && requestIdFirstSendTime.Before(sendTime) {
		sendTime = requestIdFirstSendTime
	}
	self.client.ClientOob().SendControl(
		[]*protocol.Frame{frame},
		func(resultFrames []*protocol.Frame, err error) {
			defer finish()
			if paidByClient {
				// read before finish admits the need's next request, which then
				// finds the hold this answer starts, steps or ends
				defer func() {
					self.noteOutOfBalanceAnswer(balanceAdmission, createContractBalanceAnswer(resultFrames, err), time.Now())
				}()
			}
			if identified {
				// Answered by a result with a contract or an error, or by one
				// the out-of-band control discarded after closing its
				// contracts. A result with neither, or an error without a
				// result, is no answer yet. Runs before finish admits the
				// need's next request, which then finds the id kept or retired.
				answered := errors.Is(err, errOobResultDiscarded) || (err == nil && createContractResultAnswered(resultFrames))
				defer self.finishCreateContractRequestId(request, requestId, answered)
			}
			defer self.finishOriginalWorkCreate(resultFrames, err)
			self.captureOriginalContractAdmission(originalRequest, resultFrames, err)
			if err == nil {
				// measured before the contracts are queued, so the first
				// contract a skewed device takes is judged on platform time
				self.client.PlatformClock().observeContractIds(createContractResultContractIds(resultFrames), sendTime, time.Now())
				// the OOB round-trip completed: the backend is reachable
				noteBackendSuccess()
				self.noteCreateContractCompleted()
				for _, resultFrame := range resultFrames {
					self.handleControlFrameForQueue(contractKey, contractQueue, resultFrame)
				}
			} else {
				select {
				case <-self.client.Done():
					// no need to log warnings when the client closes
				default:
					if controlRateLimited(err) {
						// The platform answered and asked this client to slow
						// down, which says nothing about whether it can
						// authorize contracts. Counted as a backend failure,
						// three refusals anywhere in a hosted process held
						// every sequence in it, and the next success anywhere
						// released them all within a second, into the same
						// bound. Hold only this client instead.
						hold := self.noteCreateContractRateLimited(contractKey, contractQueue, sentHoldGeneration, time.Now())
						if ok, suppressed := shouldLogOobRateLimit(); ok {
							self.client.log.Infof("[contract]oob rate limited, hold %s = %s%s\n", hold, err, suppressedSuffix(suppressed))
						} else if v := self.client.log.V(1); v.Enabled() {
							v.Infof("[contract]oob rate limited, hold %s = %s\n", hold, err)
						}
						return
					}
					noteBackendFailure()
					// an exhausted request's own message names no cause: the
					// line names the causes its attempts retained
					// (httpRequestErrorWithCauses)
					if ok, suppressed := shouldLogOobErr(); ok {
						if suppressed > 0 {
							self.client.log.Infof("[contract]oob err = %s (%d suppressed)\n", httpRequestErrorWithCauses(err), suppressed)
						} else {
							self.client.log.Infof("[contract]oob err = %s\n", httpRequestErrorWithCauses(err))
						}
					} else if v := self.client.log.V(1); v.Enabled() {
						v.Infof("[contract]oob err = %s\n", httpRequestErrorWithCauses(err))
					}
				}
			}
		},
	)
	return true
}

// Records a no-permission answer to a companion contract request for
// `destinationId` at `now`. Returns the hold it started, 0 when it started none.
// See CompanionRefusalHoldMin.
func (self *ContractManager) noteCompanionContractRefused(destinationId Id, now time.Time) time.Duration {
	if self.settings.CompanionRefusalHoldMin <= 0 {
		return 0
	}
	hold, started := func() (time.Duration, bool) {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		refusal, found := self.companionRefusals[destinationId]
		if found {
			if now.Before(refusal.holdEnd) {
				return 0, false
			}
			streakTimeout := max(self.settings.CompanionRefusalHoldMin, self.settings.CompanionRefusalHoldMax)
			if !refusal.holdEnd.IsZero() && streakTimeout < now.Sub(refusal.holdEnd) {
				*refusal = companionRefusal{}
			}
		} else {
			if self.companionRefusals == nil {
				self.companionRefusals = map[Id]*companionRefusal{}
			}
			if limit := self.settings.CompanionRefusalMaxDestinations; 0 < limit && limit <= len(self.companionRefusals) {
				var oldestId Id
				var oldest *companionRefusal
				for candidateId, candidate := range self.companionRefusals {
					if oldest == nil || candidate.holdEnd.Before(oldest.holdEnd) {
						oldestId, oldest = candidateId, candidate
					}
				}
				delete(self.companionRefusals, oldestId)
			}
			refusal = &companionRefusal{}
			self.companionRefusals[destinationId] = refusal
		}
		refusal.refusalCount += 1
		if refusal.refusalCount < self.settings.CompanionRefusalHoldAfter {
			return 0, false
		}
		refusal.holdCount += 1
		hold := jitterContractRetryWait(
			createContractRateLimitBackoff(
				refusal.holdCount,
				self.settings.CompanionRefusalHoldMin,
				self.settings.CompanionRefusalHoldMax,
			),
			self.settings.CreateContractRateLimitJitter,
			self.settings.companionRefusalRandomForTest,
		)
		refusal.holdEnd = now.Add(hold)
		return hold, true
	}()
	if started {
		// explains the send sequence exits around it, at most once per hold
		self.client.log.Infof("[contract]companion refused no permission %s, hold %s\n", destinationId, hold)
	}
	return hold
}

// A contract for the destination's companion lane ends its streak.
func (self *ContractManager) clearCompanionContractRefused(destinationId Id) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	delete(self.companionRefusals, destinationId)
}

// Whether a companion refusal hold for `destinationId` is running at `now`.
func (self *ContractManager) companionContractHeld(destinationId Id, now time.Time) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.companionContractHeldWithLock(destinationId, now)
}

func (self *ContractManager) companionContractHeldWithLock(destinationId Id, now time.Time) bool {
	refusal, found := self.companionRefusals[destinationId]
	return found && now.Before(refusal.holdEnd)
}

// Records a contract request for `contractKey`, made through `contractQueue`
// and admitted when `sentHoldGeneration` holds had begun, refused as a rate
// limit at `now`, and holds this client's requests for the next step of the
// backoff. A refusal of a request admitted before the latest hold began is
// ignored, whenever it arrives: nothing is admitted during a hold, so that
// request was in flight when the hold started and belongs to the round the
// hold already answers. Counting it would step the backoff once per request
// in flight instead of once per refusal, and a slow refusal arriving after
// the hold ended would start a longer one. A refusal more than the longest
// step after the last hold ended starts the backoff over: the platform has
// had room since, and an old streak says nothing about this one. Returns the
// hold this refusal started, 0 when it started none.
func (self *ContractManager) noteCreateContractRateLimited(
	contractKey ContractKey,
	contractQueue *contractQueue,
	sentHoldGeneration uint64,
	now time.Time,
) time.Duration {
	if self.testingBeforeCreateContractRateLimitedLock != nil {
		self.testingBeforeCreateContractRateLimitedLock()
	}
	self.mutex.Lock()
	defer self.mutex.Unlock()
	// Refused, whether or not the refusal steps the backoff, so a sequence
	// that marked this request made asks for it again once the hold allows.
	// Only while a hold is configured: the hold is what paces that ask, and
	// without one the sequence asked on every write, each answered with
	// another 429. With none, a refused successor waits for its contract to
	// run out, as it did before the hold. Not once the queue is drained: its
	// sequence has flushed it on exit and will not ask again, and nothing
	// would clear the key. A flush drains under this lock, so it either came
	// first or deletes the key after.
	if 0 < self.settings.CreateContractRateLimitBackoffMin && !contractQueue.Drained() {
		if self.createContractRateLimitedKeys == nil {
			self.createContractRateLimitedKeys = map[ContractKey]bool{}
		}
		self.createContractRateLimitedKeys[contractKey] = true
		self.createContractRateLimitRefusals.Add(1)
	}
	holdEnd := self.createContractRateLimitHoldEnd()
	if now.Before(holdEnd) {
		return 0
	}
	if sentHoldGeneration != self.createContractRateLimitHoldGeneration {
		return 0
	}
	streakTimeout := max(
		self.settings.CreateContractRateLimitBackoffMin,
		self.settings.CreateContractRateLimitBackoffMax,
	)
	if !holdEnd.IsZero() && streakTimeout < now.Sub(holdEnd) {
		self.createContractRateLimitCount = 0
	}
	self.createContractRateLimitCount += 1
	hold := jitterContractRetryWait(
		createContractRateLimitBackoff(
			self.createContractRateLimitCount,
			self.settings.CreateContractRateLimitBackoffMin,
			self.settings.CreateContractRateLimitBackoffMax,
		),
		self.settings.CreateContractRateLimitJitter,
		self.settings.createContractRateLimitRandomForTest,
	)
	if hold <= 0 {
		// disabled: the sequences retry on their own schedule
		return 0
	}
	holdUntil := now.Add(hold)
	self.createContractRateLimitHoldGeneration += 1
	self.createContractRateLimitHoldUntil.Store(&holdUntil)
	self.createContractRateLimitDroppedKeys = nil
	self.localStats.CreateContractRateLimitHoldCount += 1
	return hold
}

// How many contract requests were refused as a rate limit. Lock-free.
func (self *ContractManager) createContractRateLimitRefusalCount() uint64 {
	return self.createContractRateLimitRefusals.Load()
}

// Whether the last contract request for `contractKey` was refused as a rate
// limit, and the key not asked for since.
func (self *ContractManager) createContractRateLimitedKey(contractKey ContractKey) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.createContractRateLimitedKeys[contractKey]
}

// The end of the running or last rate-limit hold; zero before any.
func (self *ContractManager) createContractRateLimitHoldEnd() time.Time {
	if holdUntil := self.createContractRateLimitHoldUntil.Load(); holdUntil != nil {
		return *holdUntil
	}
	return time.Time{}
}

// Whether a rate-limit hold is running at `now`. Lock-free, so a send
// sequence and a window can ask on every write and race: a refusal racing this
// read can start a hold it misses, and CreateContract's admission, under the
// mutex, still drops what that lets through.
func (self *ContractManager) createContractRateLimitHeld(now time.Time) bool {
	return now.Before(self.createContractRateLimitHoldEnd())
}

// A completed request ends the rate-limit streak, so the next refusal holds
// for the minimum again. A hold already running is kept: the request that
// completed was admitted before the refusal, and is no evidence that the bound
// has room now.
func (self *ContractManager) noteCreateContractCompleted() {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.createContractRateLimitCount = 0
}

func (self *ContractManager) contractByteCount(
	contractKey ContractKey,
	contractSeqIndex uint64,
	minByteCount ByteCount,
) ByteCount {
	initialContractTransferByteCount := max(
		ByteCount(0),
		self.settings.InitialContractTransferByteCount,
	)
	if self.isNetworkPeerContract(contractKey) {
		initialContractTransferByteCount = max(
			initialContractTransferByteCount,
			self.settings.InitialNetworkPeerContractTransferByteCount,
		)
	}
	standardContractTransferByteCount := self.settings.StandardContractTransferByteCount
	if standardContractTransferByteCount <= 0 {
		standardContractTransferByteCount = initialContractTransferByteCount
	} else {
		initialContractTransferByteCount = min(
			initialContractTransferByteCount,
			standardContractTransferByteCount,
		)
	}
	targetByteCount := func() ByteCount {
		if self.settings.ContractTransferByteSeqScale <= contractSeqIndex {
			return standardContractTransferByteCount
		} else {
			// lerp between initial and standard
			return initialContractTransferByteCount + ByteCount(
				(contractSeqIndex*uint64(standardContractTransferByteCount-initialContractTransferByteCount))/self.settings.ContractTransferByteSeqScale,
			)
		}
	}()
	return max(targetByteCount, minByteCount, ByteCount(0))
}

func (self *ContractManager) isNetworkPeerContract(contractKey ContractKey) bool {
	if contractKey.NetworkPeer {
		return true
	}
	destinationId := contractKey.Destination.DestinationId
	if destinationId == (Id{}) {
		return false
	}
	return self.client != nil &&
		self.client.peerManager != nil &&
		self.client.peerManager.isConnectedNetworkPeer(destinationId)
}

func (self *ContractManager) CheckpointContract(
	contractId Id,
	ackedByteCount ByteCount,
	unackedByteCount ByteCount,
) {
	self.CloseContractWithCheckpoint(contractId, ackedByteCount, unackedByteCount, true)
}

func (self *ContractManager) CloseContract(
	contractId Id,
	ackedByteCount ByteCount,
	unackedByteCount ByteCount,
) {
	self.CloseContractWithCheckpoint(contractId, ackedByteCount, unackedByteCount, false)
}

func (self *ContractManager) CloseContractWithCheckpoint(
	contractId Id,
	ackedByteCount ByteCount,
	unackedByteCount ByteCount,
	checkpoint bool,
) {
	self.closeContractWithPendingReport(contractId, ackedByteCount, unackedByteCount, checkpoint, self.newContractCloseReport(contractId, checkpoint))
}

// Builds and hands off a report whose accounting ownership is already published.
func (self *ContractManager) closeContractWithPendingReport(
	contractId Id,
	ackedByteCount ByteCount,
	unackedByteCount ByteCount,
	checkpoint bool,
	pending *contractCloseReports,
) {
	// the sequence stops updating the contract at close/checkpoint,
	// so this is final for the stats entry either way
	self.closeContractStats(contractId)

	var contractKey *ContractKey

	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		if _, ok := self.localStats.ContractOpenByteCounts[contractId]; ok {
			// opened via the contract manager
			openKey := self.localStats.ContractOpenKeys[contractId]
			contractKey = &openKey
			self.localStats.ContractCloseCount += 1
			delete(self.localStats.ContractOpenByteCounts, contractId)
			delete(self.localStats.ContractOpenKeys, contractId)
			self.localStats.ContractCloseByteCount += ackedByteCount
		} else {
			self.localStats.ReceiveContractCloseByteCount += ackedByteCount
		}
	}()

	// Delivered through a ControlSync of its own (deliverCloseReport).
	// One identity belongs to this logical incremental report. ControlSync
	// retransfers and the closed-client OOB path keep the serialized frame;
	// another equal-byte checkpoint is a different operation with a new ID.
	// Deploy only after every backend route supports close-report identities.
	delivery := &closeReportDelivery{
		contractId:       contractId,
		reportId:         NewId(),
		ackedByteCount:   uint64(ackedByteCount),
		unackedByteCount: uint64(unackedByteCount),
		checkpoint:       checkpoint,
		contractKey:      contractKey,
		pending:          pending,
	}
	if self.closeReportDomainHash != ([32]byte{}) || self.beforeOriginalCloseFrameForTest != nil {
		report := delivery.newMessage()
		if self.closeReportDomainHash != ([32]byte{}) {
			// signed now, in the order the reports are made: the inventory
			// chain advances once per report, and its frame carries the result
			original, inventory, signErr := self.signOriginalCloseInventory(report)
			if signErr != nil {
				self.retainOriginalWorkClose(report)
				// Optional evidence failure cannot erase the original close obligation.
				// The empty envelope remains visibly unauthenticated to its consumer.
				self.client.log.Errorf("[contract]original close evidence unavailable: %v", signErr)
			} else {
				report.OriginalReport = original
				report.OriginalInventory = inventory
				delivery.original = &closeReportOriginal{
					report:    original,
					inventory: inventory,
				}
			}
		}
		if self.beforeOriginalCloseFrameForTest != nil {
			self.beforeOriginalCloseFrameForTest(report)
		}
	}

	if !self.chargeCloseReport(delivery) || self.ctx.Err() != nil || self.client.IsDone() {
		self.sendCloseReportCleanup(delivery, nil)
		return
	}
	self.deliverCloseReport(delivery)
}

// Charges the report to the close report ledger, at once: in the reports'
// share when its charge fits there and leaves room for every ControlSync not
// yet registered, otherwise counted past the share, in the same ledger. Never
// waits (ContractManagerSettings.CloseReportQueueByteCount). False, with
// nothing charged, when the manager is closed: the report then goes to the
// closed-client cleanup, as a report made after the close does.
func (self *ContractManager) chargeCloseReport(delivery *closeReportDelivery) bool {
	byteCount := delivery.chargeByteCount(self.closeReportByteCount)
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.closed {
		return false
	}
	if self.tryReserveCloseReportWithLock(byteCount) {
		delivery.chargedByteCount = byteCount
	} else {
		self.closeReportLedger.Count(byteCount)
		delivery.countedByteCount = byteCount
		self.localStats.CloseReportOverShareCount += 1
	}
	self.closeReportsByteCount += byteCount
	self.updateCloseReportHoldWithLock()
	return true
}

// Reserves a report's charge when it leaves room for every ControlSync not
// yet registered, while the caller holds mutex.
func (self *ContractManager) tryReserveCloseReportWithLock(byteCount ByteCount) bool {
	freeSyncCount := max(0, self.closeReportSyncMaxCount-len(self.closeControlSyncs))
	return self.closeReportLedger.tryReserveLeaving(byteCount, ByteCount(freeSyncCount)*self.closeReportSyncByteCount)
}

// Takes a retiring report's charge back out of the ledger, while the caller
// holds mutex.
func (self *ContractManager) releaseCloseReportChargeWithLock(delivery *closeReportDelivery) {
	if 0 < delivery.chargedByteCount {
		self.closeReportLedger.Release(delivery.chargedByteCount)
	}
	if 0 < delivery.countedByteCount {
		self.closeReportLedger.Uncount(delivery.countedByteCount)
	}
	self.closeReportsByteCount -= delivery.chargedByteCount + delivery.countedByteCount
	delivery.chargedByteCount = 0
	delivery.countedByteCount = 0
	self.updateCloseReportHoldWithLock()
}

// Holds the manager's contract requests while unretired reports hold
// closeReportHoldByteCount or more, and lets them go once they fall under it,
// while the caller holds mutex.
func (self *ContractManager) updateCloseReportHoldWithLock() {
	held := self.closeReportHoldByteCount <= self.closeReportsByteCount
	if held == self.closeReportHeld {
		return
	}
	self.closeReportHeld = held
	if held {
		self.client.log.Errorf("[contract]close reports the platform has not acknowledged hold %d bytes, at least %d: no new contract requests until they retire\n", self.closeReportsByteCount, self.closeReportHoldByteCount)
	} else {
		self.client.log.Infof("[contract]close reports hold %d bytes, under %d: contract requests resume\n", self.closeReportsByteCount, self.closeReportHoldByteCount)
	}
}

// The close report ledger's cumulative charged bytes, in the reports' share
// and past it, and the bytes it holds in all.
func (self *ContractManager) closeReportLedgerByteCounts() (chargedByteCount ByteCount, heldByteCount ByteCount) {
	reservedByteCount, _ := self.closeReportLedger.Counts()
	countedByteCount, _ := self.closeReportLedger.CountedCounts()
	return reservedByteCount + countedByteCount, self.closeReportLedger.HeldByteCount()
}

// One close report on its way to the platform, from its close until it
// retires: what its frame is built from, and the ownership its delivery
// completes. The frame is built only when the report goes out, by the
// ControlSync that delivers it (startCloseReportSyncWithLock) or by the
// closed-client cleanup (sendCloseReportCleanup), and every retransfer and
// the cleanup of an unacknowledged report send that frame unchanged. A report
// waiting for a ControlSync (ContractManagerSettings.CloseReportSyncMaxCount)
// is this and nothing else: no frame, no message pool buffer, no goroutine.
// Every report carries its identity (reportId), which makes its exact bytes
// safe to deliver more than once and lets its cleanup retry.
type closeReportDelivery struct {
	contractId       Id
	reportId         Id
	ackedByteCount   uint64
	unackedByteCount uint64
	checkpoint       bool
	// the signed original and its inventory (closeReportDomainHash), made at
	// the close; nil when the report is unsigned
	original *closeReportOriginal
	// set when the contract was opened through this manager: an
	// acknowledgement retires it from its queue's used set
	contractKey *ContractKey
	// the contract's counted report ownership, retired exactly once
	pending   *contractCloseReports
	completed atomic.Bool
	// Protected by the manager's mutex. What the close report ledger holds
	// for the report until it retires, in the reports' share or counted past
	// it; both zero for a report it never charged.
	chargedByteCount ByteCount
	countedByteCount ByteCount
}

// What the close report ledger charges the report from its close until it
// retires: byteCount (ContractManagerSettings.CloseReportByteCount), and
// what the report holds beyond it, its contract key and its signed original.
func (self *closeReportDelivery) chargeByteCount(byteCount ByteCount) ByteCount {
	if self.contractKey != nil {
		byteCount += ByteCount(unsafe.Sizeof(*self.contractKey))
	}
	if self.original != nil {
		byteCount += ByteCount(unsafe.Sizeof(*self.original)) +
			ByteCount(cap(self.original.report)+cap(self.original.inventory))
	}
	return byteCount
}

// The signed original of a close report and the inventory that chains it.
type closeReportOriginal struct {
	report    []byte
	inventory []byte
}

// The report's message. Its bytes are the same each time it is built.
func (self *closeReportDelivery) newMessage() *protocol.CloseContract {
	report := &protocol.CloseContract{
		ContractId:       self.contractId.Bytes(),
		AckedByteCount:   self.ackedByteCount,
		UnackedByteCount: self.unackedByteCount,
		Checkpoint:       self.checkpoint,
		ReportId:         self.reportId.Bytes(),
	}
	if self.original != nil {
		report.OriginalReport = self.original.report
		report.OriginalInventory = self.original.inventory
	}
	return report
}

func (self *closeReportDelivery) newFrame(protocolVersion int) (*protocol.Frame, error) {
	return ToFrame(self.newMessage(), protocolVersion)
}

// Retires the report's counted ownership and its charge, once.
func (self *ContractManager) completeCloseReportDelivery(delivery *closeReportDelivery, succeeded bool) {
	if delivery.completed.CompareAndSwap(false, true) {
		func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			self.releaseCloseReportChargeWithLock(delivery)
		}()
		self.completeContractCloseReport(delivery.pending, succeeded)
	}
}

// Hands a report to a ControlSync of its own, or queues it behind the reports
// already delivering when CloseReportSyncMaxCount of them are. Reports are
// admitted in the order they were made: a report never overtakes a queued
// one. A queued report is admitted when a delivering report's ControlSync
// ends (deliverCloseReportSync), and every queued report goes to the
// closed-client cleanup when the manager closes.
func (self *ContractManager) deliverCloseReport(delivery *closeReportDelivery) {
	if self.beforeCloseControlAdmissionForTest != nil {
		// the frame its ControlSync or its cleanup will build
		if frame, err := delivery.newFrame(self.settings.ProtocolVersion); err == nil {
			self.beforeCloseControlAdmissionForTest(frame)
			MessagePoolReturn(frame.MessageBytes)
		}
	}
	self.mutex.Lock()
	if self.closed {
		self.mutex.Unlock()
		self.sendCloseReportCleanup(delivery, nil)
		return
	}
	if 0 < len(self.queuedCloseReports) || self.closeReportSyncMaxCount <= len(self.closeControlSyncs) {
		// At least one delivering report's worker admits it, or hands it to the
		// cleanup at close: a report is queued only behind a registered
		// ControlSync or behind reports that are.
		self.queuedCloseReports = append(self.queuedCloseReports, delivery)
		self.mutex.Unlock()
		return
	}
	send, err := self.startCloseReportSyncWithLock(delivery)
	self.mutex.Unlock()
	if err != nil {
		self.client.log.Infof("[contract]could not create close contract frame = %s\n", err)
		self.completeCloseReportDelivery(delivery, false)
		return
	}
	if send == nil {
		self.sendCloseReportCleanup(delivery, nil)
		return
	}
	send()
}

// Builds the report's frame, registers a ControlSync for it and admits the
// manager worker that waits for it, while the caller holds mutex. Returns the
// report's first send, which the caller makes after it releases mutex, or nil
// when the manager admits no more workers and the caller must hand the report
// to the cleanup. An error is the frame's: the report cannot be sent, and the
// caller retires it as failed. The worker admits the next queued report when
// the ControlSync ends.
//
// Reliable delivery via a per-report `ControlSync`. The previous
// implementation called `ClientOob().SendControl(...)` once and dropped the
// result on the floor: a single transient transport failure would leave the
// contract `open=true` on the server, its escrow permanently deducted from
// the network balance with no way for the client to ever signal completion.
// `ControlSync` retries the send until the platform acks (or the client's
// context is canceled). One `ControlSync` per report: each report is
// independent and must not be superseded by another's `Send` (which is what
// would happen on a shared `ControlSync`: its `syncCount` would abandon the
// older report as "replaced"). Its supervisor goroutine exits on success or
// when the manager closes it.
func (self *ContractManager) startCloseReportSyncWithLock(delivery *closeReportDelivery) (func(), error) {
	frame, err := delivery.newFrame(self.settings.ProtocolVersion)
	if err != nil {
		return nil, err
	}
	closeControlSync := NewControlSync(self.ctx, self.client, fmt.Sprintf("close-contract-%s", delivery.contractId))
	// Keep exact bytes until native acknowledgment or a single joined cleanup
	// handoff. Close may cancel the sync before Send admits its first worker.
	cleanupFrame := &protocol.Frame{
		MessageType:  frame.MessageType,
		MessageBytes: MessagePoolShareReadOnly(frame.MessageBytes),
	}
	var closeAcknowledged atomic.Bool
	// fits: every report's charge left room for the ControlSyncs not yet
	// registered, and this one is among them
	self.closeReportLedger.Reserve(self.closeReportSyncByteCount)
	self.closeControlSyncs[closeControlSync] = true
	if !self.startWorker("contract close sync", func() {
		<-closeControlSync.workers.Done()
		var nextSend func()
		var failed []*closeReportDelivery
		var abandoned []*closeReportDelivery
		func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			delete(self.closeControlSyncs, closeControlSync)
			// the slot and its charge go together, so the next queued report
			// takes both
			self.closeReportLedger.Release(self.closeReportSyncByteCount)
			if len(self.queuedCloseReports) == 0 {
				return
			}
			if !self.closed && self.ctx.Err() == nil && !self.client.IsDone() {
				// this report's place goes to the oldest queued one, so a
				// report made meanwhile queues behind it
				for 0 < len(self.queuedCloseReports) {
					next := self.queuedCloseReports[0]
					self.queuedCloseReports[0] = nil
					self.queuedCloseReports = self.queuedCloseReports[1:]
					if len(self.queuedCloseReports) == 0 {
						self.queuedCloseReports = nil
					}
					send, err := self.startCloseReportSyncWithLock(next)
					if err != nil {
						failed = append(failed, next)
						continue
					}
					if send != nil {
						nextSend = send
						return
					}
					abandoned = append(abandoned, next)
					break
				}
			}
			// Native delivery has lost its lifecycle: every queued report
			// takes the closed-client cleanup, as a report made now does.
			abandoned = append(abandoned, self.queuedCloseReports...)
			self.queuedCloseReports = nil
		}()
		if closeAcknowledged.Load() {
			MessagePoolReturn(cleanupFrame.MessageBytes)
			// Retire counted ownership after the retry worker releases its frame.
			self.completeCloseReportDelivery(delivery, true)
		} else {
			self.sendCloseReportCleanup(delivery, cleanupFrame)
		}
		for _, failedDelivery := range failed {
			self.client.log.Infof("[contract]could not create close contract frame for %s\n", failedDelivery.contractId)
			self.completeCloseReportDelivery(failedDelivery, false)
		}
		if nextSend != nil {
			nextSend()
		}
		for _, abandonedDelivery := range abandoned {
			self.sendCloseReportCleanup(abandonedDelivery, nil)
		}
	}) {
		delete(self.closeControlSyncs, closeControlSync)
		self.closeReportLedger.Release(self.closeReportSyncByteCount)
		closeControlSync.Close()
		MessagePoolReturn(cleanupFrame.MessageBytes)
		MessagePoolReturn(frame.MessageBytes)
		return nil, nil
	}
	return func() {
		if self.beforeCloseControlSendForTest != nil {
			self.beforeCloseControlSendForTest(frame)
		}
		closeControlSync.Send(frame, nil, func(sendErr error) {
			defer closeControlSync.Close()
			if sendErr == nil {
				closeAcknowledged.Store(true)
			}
			if sendErr == nil && delivery.contractKey != nil {
				contractQueue := self.openContractQueue(*delivery.contractKey)
				contractQueue.RemoveUsedContract(delivery.contractId)
				self.closeContractQueue(*delivery.contractKey, contractQueue)
			}
		})
	}, nil
}

// Takes the report's frame for one cleanup request after native delivery
// loses its lifecycle: a report made after the client closed, one still
// unacknowledged then, and one still queued then. An unacknowledged report
// passes the frame its ControlSync sent; the others pass nil, and the cleanup
// builds the frame from the report. The external OOB owner takes custody on
// return and retries a transient failure within CloseReportRetry; server
// expiry remains the backstop if every attempt fails.
func (self *ContractManager) sendCloseReportCleanup(delivery *closeReportDelivery, cleanupFrame *protocol.Frame) {
	contractId := delivery.contractId
	if cleanupFrame == nil {
		frame, err := delivery.newFrame(self.settings.ProtocolVersion)
		if err != nil {
			self.client.log.Infof("[contract]could not create close contract frame = %s\n", err)
			self.completeCloseReportDelivery(delivery, false)
			return
		}
		cleanupFrame = frame
	}
	var stateLock sync.Mutex
	cleanupReturned, cleanupCompleted, cleanupSucceeded := false, false, false
	finishCleanup := func() {
		stateLock.Lock()
		ready, succeeded := cleanupReturned && cleanupCompleted, cleanupSucceeded
		stateLock.Unlock()
		if ready {
			self.completeCloseReportDelivery(delivery, succeeded)
		}
	}
	sendCallback := func(resultFrames []*protocol.Frame, sendErr error) {
		defer finishCleanup()
		stateLock.Lock()
		cleanupCompleted, cleanupSucceeded = true, sendErr == nil
		stateLock.Unlock()
		if sendErr == nil {
			if self.client.log.V(1).Enabled() {
				self.client.log.Infof("[contract]closed %s after client close\n", contractId)
			}
		} else {
			self.client.log.Infof("[contract]could not close %s after client close = %s\n", contractId, sendErr)
		}
	}
	frames := []*protocol.Frame{cleanupFrame}
	// every report carries its identity, so its cleanup may retry
	if retryOob, ok := self.client.ClientOob().(OutOfBandControlWithRetry); ok {
		retry := self.settings.CloseReportRetry
		retryOob.SendControlWithRetry(context.Background(), frames, &retry, sendCallback)
	} else if clientOob, ok := self.client.ClientOob().(OutOfBandControlWithCtx); ok {
		clientOob.SendControlWithCtx(context.Background(), frames, sendCallback)
	} else {
		self.client.ClientOob().SendControl(frames, sendCallback)
	}
	stateLock.Lock()
	cleanupReturned = true
	stateLock.Unlock()
	finishCleanup()
}

func (self *ContractManager) LocalStats() *ContractManagerStats {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	return &ContractManagerStats{
		ContractOpenCount:                self.localStats.ContractOpenCount,
		ContractCloseCount:               self.localStats.ContractCloseCount,
		CreateContractRateLimitHoldCount: self.localStats.CreateContractRateLimitHoldCount,
		CreateContractRateLimitDropCount: self.localStats.CreateContractRateLimitDropCount,
		OutOfBalanceHoldCount:            self.localStats.OutOfBalanceHoldCount,
		OutOfBalanceDropCount:            self.localStats.OutOfBalanceDropCount,
		CloseReportOverShareCount:        self.localStats.CloseReportOverShareCount,
		CloseReportOverShareByteCount:    self.closeReportLedger.CountedByteCount(),
		CloseReportHoldDropCount:         self.localStats.CloseReportHoldDropCount,
		ContractOpenByteCounts:           maps.Clone(self.localStats.ContractOpenByteCounts),
		ContractOpenKeys:                 maps.Clone(self.localStats.ContractOpenKeys),
		// ContractOpenDestinationIds: maps.Clone(self.localStats.ContractOpenDestinationIds),
		ContractCloseByteCount:        self.localStats.ContractCloseByteCount,
		ReceiveContractCloseByteCount: self.localStats.ReceiveContractCloseByteCount,
	}
}

func (self *ContractManager) ResetLocalStats() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	// Open-contract maps are operational ownership state as well as stats:
	// they let CloseContract associate the close with its queue and keep a
	// live sequence's prefetched successor out of orphan expiry. Reset the
	// counters while preserving those live entries.
	openByteCounts := self.localStats.ContractOpenByteCounts
	openKeys := self.localStats.ContractOpenKeys
	self.localStats = NewContractManagerStats()
	self.localStats.ContractOpenByteCounts = openByteCounts
	self.localStats.ContractOpenKeys = openKeys
}

func (self *ContractManager) Flush(resetUsedContractIds bool) []Id {
	// close queued contracts
	contracts := func() []*protocol.Contract {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		if self.client.log.V(1).Enabled() {
			self.client.log.Infof("[contract]flush %s %v\n", self.client.ClientId(), slices.Collect(maps.Keys(self.destinationContracts)))
		}

		contracts := []*protocol.Contract{}
		for contractKey, contractQueue := range self.destinationContracts {
			for _, contract := range contractQueue.Flush(resetUsedContractIds) {
				contracts = append(contracts, contract)
			}
			if contractQueue.IsDone() {
				delete(self.destinationContracts, contractKey)
			}
		}
		return contracts
	}()

	return self.closeContracts(contracts)
}

func (self *ContractManager) FlushContractQueue(contractKey ContractKey, resetUsedContractIds bool) []Id {
	// the key as requests carry it, before any legacy mapping
	requestKey := contractKey
	if self.settings.LegacyCreateContract {
		contractKey = contractKey.Legacy()
	}

	var contractQueue *contractQueue
	var contracts []*protocol.Contract
	func() {
		// Keep the manager-to-queue lock order used by every queue lifecycle
		// operation. Holding the manager lock through drain and map deletion
		// makes retirement one boundary: a concurrent opener either owns this
		// generation before the drain or creates a fresh one after deletion.
		self.mutex.Lock()
		defer self.mutex.Unlock()

		// the flushing sequence will not ask for this key again
		delete(self.createContractRateLimitedKeys, requestKey)

		contractQueue = self.destinationContracts[contractKey]
		if contractQueue == nil {
			return
		}
		contractQueue.mutex.Lock()
		contracts = contractQueue.flushAndDrainWithLock(resetUsedContractIds)
		contractQueue.mutex.Unlock()
		if self.destinationContracts[contractKey] == contractQueue {
			delete(self.destinationContracts, contractKey)
		}
	}()
	if contractQueue != nil {
		contractQueue.updateMonitor.NotifyAll()
	}

	return self.closeContracts(contracts)
}

// Flushes every contract queue to one destination, for a client removed
// through the api (CloseSequences): no sequence will take these contracts, so
// each reports a final of (0, 0).
func (self *ContractManager) flushDestinationContractQueues(destinationId Id) []Id {
	contractKeys := []ContractKey{}
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		for contractKey := range self.destinationContracts {
			if contractKey.Destination.DestinationId == destinationId {
				contractKeys = append(contractKeys, contractKey)
			}
		}
	}()

	contractIds := []Id{}
	for _, contractKey := range contractKeys {
		contractIds = append(contractIds, self.FlushContractQueue(contractKey, true)...)
	}
	return contractIds
}

// Finds listed contracts on the send side, for the platform's close request
// (CloseSequences). A contract that a send sequence has taken and not closed
// returns in openKeys with the key it was taken from. A contract still queued
// leaves its queue, so no sequence can take it, and returns in queuedKeys; the
// caller reports its final. Queue polling records open ownership under this
// same manager lock, so a contract never disappears between those states.
func (self *ContractManager) takeSendContracts(contractIds []Id) (
	openKeys map[Id]ContractKey,
	queuedKeys map[Id]ContractKey,
) {
	openKeys = map[Id]ContractKey{}
	queuedKeys = map[Id]ContractKey{}

	self.mutex.Lock()
	defer self.mutex.Unlock()

	queuedContractIds := map[Id]bool{}
	for _, contractId := range contractIds {
		if contractKey, ok := self.localStats.ContractOpenKeys[contractId]; ok {
			openKeys[contractId] = contractKey
		} else {
			queuedContractIds[contractId] = true
		}
	}
	if len(queuedContractIds) == 0 {
		return
	}
	// the manager-to-queue lock order of every queue lifecycle operation
	for contractKey, contractQueue := range self.destinationContracts {
		for _, contractId := range contractQueue.remove(queuedContractIds) {
			queuedKeys[contractId] = contractKey
		}
	}
	return
}

func (self *ContractManager) closeContracts(contracts []*protocol.Contract) []Id {
	contractIds := []Id{}
	for _, contract := range contracts {
		storedContract := &protocol.StoredContract{}
		if err := ProtoUnmarshal(contract.StoredContractBytes, storedContract); err == nil {
			if contractId, err := IdFromBytes(storedContract.ContractId); err == nil {
				contractIds = append(contractIds, contractId)
				self.CloseContract(contractId, ByteCount(0), ByteCount(0))
			}
		}
	}
	return contractIds
}

func (self *ContractManager) openContractQueue(contractKey ContractKey) *contractQueue {
	if self.settings.LegacyCreateContract {
		contractKey = contractKey.Legacy()
	}
	if self.testingBeforeOpenContractQueueLock != nil {
		self.testingBeforeOpenContractQueueLock(contractKey)
	}

	self.mutex.Lock()
	defer self.mutex.Unlock()

	contractQueue, ok := self.destinationContracts[contractKey]
	if !ok {
		contractQueue = newContractQueue(self.client.log, self.settings.TrackUsedContracts)
		contractQueue.platformClock = self.client.PlatformClock()
		self.destinationContracts[contractKey] = contractQueue
	}
	contractQueue.Open()

	return contractQueue
}

func (self *ContractManager) closeContractQueue(contractKey ContractKey, contractQueue *contractQueue) {
	self.closeContractQueueWithForceRemove(contractKey, contractQueue, false)
}

func (self *ContractManager) closeContractQueueWithForceRemove(
	contractKey ContractKey,
	ownedQueue *contractQueue,
	forceRemove bool,
) {
	if self.settings.LegacyCreateContract {
		contractKey = contractKey.Legacy()
	}
	if ownedQueue == nil {
		return
	}

	var toDrain *contractQueue
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		// Close exactly the queue generation returned by openContractQueue.
		// A force-flush may have removed it and installed a replacement at the
		// same key while this caller was blocked in OOB/control work. Looking
		// up by key here would decrement and potentially delete that replacement.
		ownedQueue.Close()
		if self.destinationContracts[contractKey] != ownedQueue {
			if forceRemove {
				toDrain = ownedQueue
			}
			return
		}
		if forceRemove {
			// remove from the map so future addContract creates a fresh queue.
			// existing waiters on the old monitor would never wake up
			// otherwise; drain wakes them so they can bail.
			delete(self.destinationContracts, contractKey)
			toDrain = ownedQueue
		} else if ownedQueue.IsDone() {
			delete(self.destinationContracts, contractKey)
		}
	}()
	if toDrain != nil {
		toDrain.Drain()
	}
}

// a contract waiting in the queue, stamped so unconsumed contracts can be
// expired (see `ContractQueueExpireTimeout`)
type queuedContract struct {
	contract                *protocol.Contract
	enqueueTime             time.Time
	expirationTimeUnixMilli *int64
}

// Whether the contract was queued before the enqueue-age cutoff by either of
// the host's clocks. The platform's window for an unused contract runs on while
// the host sleeps, and the monotonic clock does not.
func (self *queuedContract) enqueuedBefore(minEnqueueTime time.Time) bool {
	return hostPast(minEnqueueTime, self.enqueueTime)
}

// The original key also fences legacy queues that intentionally collapse
// routing keys. Successor indices and larger reservations are not retries.
type contractCreateRequest struct {
	key               ContractKey
	seqIndex          uint64
	transferByteCount ByteCount
}

// The request id of one contract need. See CreateContractRequestIdTimeout.
type createContractRequestId struct {
	requestId Id
	// the id's first send
	createTime time.Time
	// a request that carries the id has not returned
	inFlight bool
}

// Whether the need's next request at now may carry the id again. The timeout
// counts the host's sleep, as the platform's record of the id does.
func (self *createContractRequestId) reusable(now time.Time, timeout time.Duration) bool {
	return !self.inFlight && hostElapsed(self.createTime, now) < timeout
}

// Ends the request of `request` that carried `requestId`. An answer retires
// the id; a request that got none, or was never sent, leaves it to the need's
// next request.
func (self *ContractManager) finishCreateContractRequestId(request contractCreateRequest, requestId Id, answered bool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	entry, ok := self.createContractRequestIds[request]
	if !ok || entry.requestId != requestId {
		return
	}
	if answered {
		delete(self.createContractRequestIds, request)
	} else {
		entry.inFlight = false
	}
}

// Ends the operation of the contract need at `contractKey` and
// `contractSeqIndex`, of any size, whose owner stopped waiting for it without
// a contract: its deadline passed, or the owner closed. Its request id is
// dropped, so the need's next request is a new operation with a new id, and a
// request that still carries the old id finishes without keeping it. See
// CreateContractRequestIdTimeout.
func (self *ContractManager) endCreateContractNeed(contractKey ContractKey, contractSeqIndex uint64) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	for request := range self.createContractRequestIds {
		if request.key == contractKey && request.seqIndex == contractSeqIndex {
			delete(self.createContractRequestIds, request)
		}
	}
}

// The ids of the contracts in create-contract result frames: the platform's
// times of their creation (platform_clock.go). A contract whose stored bytes
// do not decode has none.
func createContractResultContractIds(resultFrames []*protocol.Frame) []Id {
	var contractIds []Id
	for _, frame := range resultFrames {
		if frame.GetMessageType() != protocol.MessageType_TransferCreateContractResult {
			continue
		}
		result := &protocol.CreateContractResult{}
		if ProtoUnmarshal(frame.MessageBytes, result) != nil || result.Contract == nil {
			continue
		}
		storedContract := &protocol.StoredContract{}
		if ProtoUnmarshal(result.Contract.StoredContractBytes, storedContract) != nil {
			continue
		}
		if contractId, err := IdFromBytes(storedContract.ContractId); err == nil {
			contractIds = append(contractIds, contractId)
		}
	}
	return contractIds
}

// Whether result frames answer a contract request: a result that carries a
// contract or an error. A result with neither answers a request whose id an
// earlier copy is still creating, which is no answer yet.
func createContractResultAnswered(resultFrames []*protocol.Frame) bool {
	for _, frame := range resultFrames {
		if frame.GetMessageType() != protocol.MessageType_TransferCreateContractResult {
			continue
		}
		result := &protocol.CreateContractResult{}
		if ProtoUnmarshal(frame.MessageBytes, result) == nil && (result.Contract != nil || result.Error != nil) {
			return true
		}
	}
	return false
}

type contractQueue struct {
	updateMonitor *Monitor
	log           Logger
	// the clock the queued contracts' signed deadlines are judged on: the
	// client's (platform_clock.go). Nil is the device clock.
	platformClock *PlatformClock

	mutex     sync.Mutex
	openCount int
	contracts map[Id]*queuedContract
	drained   bool
	// Only externally owned in-flight callbacks retain entries. No process
	// budget, completed-request cache, or retry timer is introduced here.
	pendingCreates map[contractCreateRequest]bool

	// remember all added contract ids
	trackUsedContracts bool
	usedContractIds    map[Id]bool

	// Tests pause after this queue lock is owned so manager-lock atomicity can
	// be proved at the drain boundary. Nil keeps production flushes unchanged.
	testingBeforeFlushWithLock func()
}

var errContractQueueDrained = errors.New("contract queue drained")

var errContractDestinationRefused = errors.New("contract destination refused")

// Linearizes nonblocking admission under this queue generation's lock. A
// drained generation begins nothing. Neither does an identical request already
// in flight, which `pending` reports: that request stands for this one.
func (self *contractQueue) beginCreate(request contractCreateRequest) (begun bool, pending bool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.drained {
		return false, false
	}
	if self.pendingCreates[request] {
		return false, true
	}
	if self.pendingCreates == nil {
		self.pendingCreates = map[contractCreateRequest]bool{}
	}
	self.pendingCreates[request] = true
	return true, false
}

// Releases only this generation after its response processing has completed.
// Queue waiters retain their existing bounded retry and contract notifications.
func (self *contractQueue) finishCreate(request contractCreateRequest) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	delete(self.pendingCreates, request)
}

func newContractQueue(log Logger, trackUsedContracts bool) *contractQueue {
	return &contractQueue{
		updateMonitor:      NewMonitor(),
		log:                loggerOrDefault(log),
		openCount:          0,
		contracts:          map[Id]*queuedContract{},
		trackUsedContracts: trackUsedContracts,
		usedContractIds:    map[Id]bool{},
	}
}

func (self *contractQueue) Open() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.openCount += 1
}

func (self *contractQueue) Close() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.openCount -= 1
}

// Poll returns one queued contract, never one enqueued before
// `minEnqueueTime` — stale entries are removed and returned as `expired` for
// the caller to close (the platform force-closes unused contracts, so a stale
// queued contract may already be settled server-side). A zero `minEnqueueTime`
// disables enqueue-age expiry; signed absolute deadlines always apply.
func (self *contractQueue) Poll(minEnqueueTime time.Time) (*protocol.Contract, []*protocol.Contract) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	expired := self.expireWithLock(minEnqueueTime)

	// choose arbitrarily
	for contractId, queuedContract := range self.contracts {
		delete(self.contracts, contractId)
		return queuedContract.contract, expired
	}
	return nil, expired
}

// Whether Poll at `minEnqueueTime` would return a contract, without removing
// or expiring any.
func (self *contractQueue) hasContract(minEnqueueTime time.Time) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	currentTimeUnixMilli := self.platformClock.Now().UnixMilli()
	for _, queuedContract := range self.contracts {
		if queuedContract.enqueuedBefore(minEnqueueTime) ||
			(queuedContract.expirationTimeUnixMilli != nil && *queuedContract.expirationTimeUnixMilli <= currentTimeUnixMilli) {
			continue
		}
		return true
	}
	return false
}

// Removes contracts past their signed deadline or enqueue-age cutoff.
func (self *contractQueue) Expire(minEnqueueTime time.Time) []*protocol.Contract {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	return self.expireWithLock(minEnqueueTime)
}

// ExpireBeforeKeepingNewest expires stale entries while retaining at most one
// stale successor whose signed deadline is still valid. If a non-stale
// successor exists, every stale entry can be removed; otherwise the newest
// unexpired stale entry is the bounded rollover reserve.
func (self *contractQueue) ExpireBeforeKeepingNewest(
	minEnqueueTime time.Time,
) []*protocol.Contract {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if len(self.contracts) == 0 {
		return nil
	}
	currentTimeUnixMilli := self.platformClock.Now().UnixMilli()
	expired := []*protocol.Contract{}
	var newestId Id
	var newest *queuedContract
	for contractId, queued := range self.contracts {
		if queued.expirationTimeUnixMilli != nil && *queued.expirationTimeUnixMilli <= currentTimeUnixMilli {
			expired = append(expired, queued.contract)
			delete(self.contracts, contractId)
			continue
		}
		if newest == nil || newest.enqueueTime.Before(queued.enqueueTime) {
			newestId = contractId
			newest = queued
		}
	}

	for contractId, queued := range self.contracts {
		if queued.enqueuedBefore(minEnqueueTime) &&
			(contractId != newestId || !newest.enqueuedBefore(minEnqueueTime)) {
			expired = append(expired, queued.contract)
			delete(self.contracts, contractId)
		}
	}
	return expired
}

// The enqueue age is the device's own time, its sleep counted (enqueuedBefore);
// the signed deadline is the platform's, judged on its clock (platform_clock.go).
func (self *contractQueue) expireWithLock(minEnqueueTime time.Time) []*protocol.Contract {
	var expired []*protocol.Contract
	currentTimeUnixMilli := self.platformClock.Now().UnixMilli()
	for contractId, queuedContract := range self.contracts {
		if queuedContract.enqueuedBefore(minEnqueueTime) ||
			(queuedContract.expirationTimeUnixMilli != nil && *queuedContract.expirationTimeUnixMilli <= currentTimeUnixMilli) {
			expired = append(expired, queuedContract.contract)
			delete(self.contracts, contractId)
		}
	}
	return expired
}

func (self *contractQueue) Add(contract *protocol.Contract, storedContract *protocol.StoredContract) error {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.drained {
		return errContractQueueDrained
	}

	contractId, err := IdFromBytes(storedContract.ContractId)
	if err != nil {
		return err
	}

	// update contract if present
	if _, ok := self.contracts[contractId]; ok {
		if self.log.V(2).Enabled() {
			self.log.Infof("[contract]add update existing %s\n", contractId)
		}
		self.contracts[contractId] = &queuedContract{
			contract:                contract,
			enqueueTime:             time.Now(),
			expirationTimeUnixMilli: storedContract.ExpirationTimeUnixMilli,
		}
		self.updateMonitor.NotifyAll()
	} else if !self.trackUsedContracts || !self.usedContractIds[contractId] {
		if self.log.V(2).Enabled() {
			self.log.Infof("[contract]add %s\n", contractId)
		}
		if self.trackUsedContracts {
			self.usedContractIds[contractId] = true
		}
		self.contracts[contractId] = &queuedContract{
			contract:                contract,
			enqueueTime:             time.Now(),
			expirationTimeUnixMilli: storedContract.ExpirationTimeUnixMilli,
		}
		self.updateMonitor.NotifyAll()
	} else {
		if self.log.V(2).Enabled() {
			self.log.Infof("[contract]add already used %s\n", contractId)
		}
		// drop this contract. it has already been used locally
	}
	return nil
}

// Removes the listed contracts that are still queued and returns their ids.
func (self *contractQueue) remove(contractIds map[Id]bool) []Id {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	removedContractIds := []Id{}
	for contractId := range self.contracts {
		if contractIds[contractId] {
			delete(self.contracts, contractId)
			removedContractIds = append(removedContractIds, contractId)
		}
	}
	return removedContractIds
}

func (self *contractQueue) RemoveUsedContract(contractId Id) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	delete(self.usedContractIds, contractId)
}

func (self *contractQueue) Flush(removeUsedContractIds bool) []*protocol.Contract {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.testingBeforeFlushWithLock != nil {
		self.testingBeforeFlushWithLock()
	}

	contracts := []*protocol.Contract{}
	for _, queuedContract := range self.contracts {
		contracts = append(contracts, queuedContract.contract)
	}
	self.contracts = map[Id]*queuedContract{}
	if removeUsedContractIds {
		self.usedContractIds = map[Id]bool{}
	}

	return contracts
}

// flushAndDrainWithLock retires a generation and returns every result that won
// its race with retirement. The manager holds its own lock and this queue's
// lock so no opener can observe the drained generation in the map.
func (self *contractQueue) flushAndDrainWithLock(removeUsedContractIds bool) []*protocol.Contract {
	if self.testingBeforeFlushWithLock != nil {
		self.testingBeforeFlushWithLock()
	}
	contracts := []*protocol.Contract{}
	for _, queuedContract := range self.contracts {
		contracts = append(contracts, queuedContract.contract)
	}
	self.contracts = map[Id]*queuedContract{}
	if removeUsedContractIds {
		self.usedContractIds = map[Id]bool{}
	}
	self.drained = true
	return contracts
}

// Drain marks the queue as no longer accepting new contracts and wakes any
// waiters so they can exit cleanly. Used when the queue is being force-removed
// from the manager while waiters still hold references.
func (self *contractQueue) Drain() {
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		self.drained = true
	}()
	self.updateMonitor.NotifyAll()
}

func (self *contractQueue) Drained() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.drained
}

func (self *contractQueue) IsDone() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if 0 < self.openCount {
		return false
	}

	return 0 == len(self.contracts) && 0 == len(self.usedContractIds)
}

func (self *contractQueue) UsedContractIdBytes() [][]byte {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	usedContractIdBytes := [][]byte{}
	for contractId, _ := range self.usedContractIds {
		usedContractIdBytes = append(usedContractIdBytes, contractId.Bytes())
	}
	return usedContractIdBytes
}
