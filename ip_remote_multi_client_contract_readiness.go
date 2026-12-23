// Contract acquisition is local control work, not evidence of a silent provider.
// These owner-scoped witnesses survive send-sequence and candidate retirement;
// any attempted provider write permanently disables the no-contact proof.
package connect

import (
	"sync/atomic"
	"time"
)

// Window-owned pending waits and monotonic outcomes, safe for concurrent readers.
// It is deliberately conservative across retries: an old contact is not erased.
type providerEvaluationState struct {
	localContractFailure     atomic.Bool
	providerContact          atomic.Bool
	pendingContractWaiters   atomic.Int32
	pendingLocalWrites       atomic.Int32
	localWriteFailed         atomic.Bool
	applicationWriteAdmitted atomic.Bool
}

// One candidate owns this witness before its Client is constructed. Only actual
// contract waits and bounded writes to the selected destination may update it.
// All fields are safe for concurrent send sequences and evaluation callbacks.
type providerEvaluationAttempt struct {
	owner             *providerEvaluationState
	destinationId     Id
	observeLocalWrite bool
	contractWaiters   atomic.Int32
	contractFailed    atomic.Bool
	providerContact   atomic.Bool
	// when the candidate last dropped a message of its provider because the
	// device had no memory to open it, in unix nanos, zero for none
	// (Client.noteReceiveDecodeRefused)
	receiveRefusedNanos atomic.Int64
}

// Nil is the ordinary non-multi-client path and adds no ownership or observer.
func (self *providerEvaluationAttempt) beginContractWait(destinationId Id) {
	if self != nil && self.destinationId == destinationId {
		self.owner.pendingContractWaiters.Add(1)
		self.contractWaiters.Add(1)
	}
}

// Publish a natural acquisition failure before releasing its waiting witness.
// Owner cancellation alone must never become a local-control failure.
func (self *providerEvaluationAttempt) endContractWait(destinationId Id, failed bool) {
	if self != nil && self.destinationId == destinationId {
		if failed {
			self.contractFailed.Store(true)
			self.owner.localContractFailure.Store(true)
		}
		self.contractWaiters.Add(-1)
		self.owner.pendingContractWaiters.Add(-1)
	}
}

// Call only at the actual bounded writer, including contract and crypto heads.
// Even an unsuccessful attempt prevents claiming that the provider was untested.
func (self *providerEvaluationAttempt) noteProviderWrite(destinationId Id) {
	if self != nil && self.destinationId == destinationId && !self.providerContact.Load() {
		self.owner.providerContact.Store(true)
		self.providerContact.Store(true)
	}
}

// Notes a message of the provider that the device had no memory to open.
func (self *providerEvaluationAttempt) noteReceiveRefused(sourceId Id) {
	if self != nil && self.destinationId == sourceId {
		self.receiveRefusedNanos.Store(time.Now().UnixNano())
	}
}

// When the device last had no memory to open a message of the provider, zero
// for never.
func (self *providerEvaluationAttempt) receiveRefusedAt() time.Time {
	if self == nil {
		return time.Time{}
	}
	refusedNanos := self.receiveRefusedNanos.Load()
	if refusedNanos == 0 {
		return time.Time{}
	}
	return time.Unix(0, refusedNanos)
}

// Snapshot before cancellation can release an in-progress acquisition wait.
func (self *providerEvaluationAttempt) localContractUnavailable() bool {
	return self != nil && !self.providerContact.Load() &&
		(self.contractWaiters.Load() > 0 || self.contractFailed.Load())
}

// A caller has already established live-owner, no-contact contract failure.
// The existing retry/admission policy consumes platform evidence unchanged.
func (self *multiClientWindow) recordLocalContractFailure(args *multiClientChannelArgs) {
	args.providerEvaluation.owner.localContractFailure.Store(true)
	if ok, suppressed := self.pingFailThrottle.Allow(time.Now()); ok {
		self.log.Infof("[multi]evaluation local contract acquisition unavailable [%s]%s\n",
			args.ClientId, suppressedSuffix(suppressed))
	}
	self.recordEvaluationFailure(windowFailurePlatform, nil)
}

// MultiClientGeneratorCarrierWitness is an optional generator capability:
// whether a client the generator built may have reached a provider. The API
// generator answers from the client's platform transports
// (ApiMultiClientGenerator.ClientMayHaveConnected). A generator without it is
// taken to have reached one.
type MultiClientGeneratorCarrierWitness interface {
	ClientMayHaveConnected(client *Client) bool
}

// Whether a candidate provably sent its provider nothing: its generator
// reports that no platform transport of its client ever registered, and the
// client has no route now. Its frames, contract heads included, waited for a
// carrier that never came, as a phone's do while every carrier its budget
// holds is taken, so an unanswered evaluation is local, not evidence of a
// silent provider. A bare channel, a generator without the capability and a
// client the generator no longer tracks may each have reached it. Takes the
// generator's and the route manager's locks; call with no window lock held.
func (self *multiClientWindow) candidateCarrierNeverRegistered(client *multiClientChannel) bool {
	if client == nil || client.client == nil {
		return false
	}
	witness, ok := self.generator.(MultiClientGeneratorCarrierWitness)
	if !ok || witness.ClientMayHaveConnected(client.client) {
		return false
	}
	return !client.client.RouteManager().HasActiveTransport()
}

// Why a candidate's own link gave its provider too little of the evaluation
// that started at startedAt to judge it by an unanswered ping at now, its
// deadline; "" when the provider had a fair evaluation. The provider had less
// than EvaluationMinCarrierShare of the evaluation's time when, at the
// deadline:
//   - "carrier lost": the candidate's carrier is down, though the generator
//     says it registered: its last frames waited for a route;
//   - "carrier registered late": the carrier has been up for less than the
//     share, as a phone's is when it came up late, waiting for its carrier
//     budget or dialing over a slow link, or came back after a drop;
//   - "device had no room to send": the system refused the candidate's packets
//     within the share;
//   - "device had no memory to receive": the device's memory was full of what
//     others hold, and within the share it dropped what the provider answered
//     (Client.noteReceiveDecodeRefused);
//   - "device link silent": the device's link is silent (a resume's recovery
//     window, or a tunnel-wide silence the uplink gate holds), or was rebased
//     within the share (a network change, a resume, the end of such a
//     silence).
//
// Only the end of the ping's time asks, as its deadline or as the end of its
// wait for a required session (recordEvaluationPingFailure): an answer the
// provider refused is evidence at any age. A bare channel and a window without
// the parent's evidence read the carrier alone. Takes the generator's lock and
// the leaf locks behind the evidence; call with no window lock held.
func (self *multiClientWindow) candidateLinkLate(client *multiClientChannel, startedAt time.Time, now time.Time) string {
	share := min(self.settings.EvaluationMinCarrierShare, 1)
	if share <= 0 || client == nil || client.client == nil {
		return ""
	}
	// the share of the time the evaluation ran: of PingTimeout at its own
	// deadline, of less at a pass deadline that cut it short
	minUp := time.Duration(float64(now.Sub(startedAt)) * share)
	routeManager := client.client.RouteManager()
	upSince := routeManager.CarrierUpSince()
	if upSince.IsZero() {
		// down now: a carrier that may have registered was lost; one that
		// never did is candidateCarrierNeverRegistered's, and a generator
		// that cannot say keeps the provider's verdict
		if witness, ok := self.generator.(MultiClientGeneratorCarrierWitness); ok && witness.ClientMayHaveConnected(client.client) {
			return "carrier lost"
		}
		return ""
	}
	if now.Sub(upSince) < minUp {
		return "carrier registered late"
	}
	// what the window sent until then may not have left the device
	// (transport_send_room.go)
	if now.Sub(routeManager.carriersRefusedAt()) < minUp {
		return "device had no room to send"
	}
	// the provider answered until then, and the device dropped its answers
	if client.args != nil && now.Sub(client.args.providerEvaluation.receiveRefusedAt()) < minUp {
		return "device had no memory to receive"
	}
	if self.linkEvidenceFunc != nil {
		evidence := self.linkEvidenceFunc(now)
		if evidence.silent || evidence.stale || now.Sub(evidence.freshSince) < minUp {
			return "device link silent"
		}
	}
	return ""
}

// A caller has already established that the candidate's carrier never
// registered (candidateCarrierNeverRegistered), or that the candidate's link
// gave its provider too little of the evaluation (candidateLinkLate), which
// reason names. Its provider is not cooled off or counted, and the platform is
// not counted either: the platform answered the candidate's setup and
// contract, and a platform-unreachable diagnosis would offer every app's
// "Can't reach URnetwork" prompt for a local wait.
func (self *multiClientWindow) recordLocalCarrierFailure(args *multiClientChannelArgs, reason string) {
	if ok, suppressed := self.pingFailThrottle.Allow(time.Now()); ok {
		self.log.Infof("[multi]evaluation %s [%s]%s\n",
			reason, args.ClientId, suppressedSuffix(suppressed))
	}
}

// The local reason for a candidate's unanswered ping at its deadline, now, in
// an evaluation that started at startedAt: its carrier never registered, or
// its link gave the provider too little of the evaluation
// (candidateLinkLate); "" when the silence is the provider's. Read before the
// failure cancels the candidate.
func (self *multiClientWindow) candidateDeadlineLocalReason(client *multiClientChannel, startedAt time.Time, now time.Time) string {
	if self.candidateCarrierNeverRegistered(client) {
		return "carrier never registered"
	}
	if reason := self.candidateLinkLate(client, startedAt, now); reason != "" {
		return reason
	}
	return ""
}

// True during a local acquisition wait or after its failure, before any attempted
// provider write. A probe can stop before the later ping timer classifies a wait.
// This declines measurement; it never pronounces a provider good. The immutable
// windows map and atomic witnesses permit concurrent reads.
func (self *RemoteUserNatMultiClient) ProviderContractAcquisitionUnavailable() bool {
	if self == nil {
		return false
	}
	unavailable := false
	for _, window := range self.windows {
		unavailable = unavailable || window.providerEvaluation.pendingContractWaiters.Load() > 0 ||
			window.providerEvaluation.localContractFailure.Load()
	}
	// Check every monotonic contact fence after reading absence evidence, so a
	// different window's earlier write cannot be hidden by a newly pending wait.
	for _, window := range self.windows {
		if window.providerEvaluation.providerContact.Load() {
			return false
		}
	}
	return unavailable
}

// Only data-only probes opt into the actual route-writer observation. Ordinary
// clients retain no additional per-packet atomic work or measuring authority.
func (self *providerEvaluationAttempt) beginLocalWrite(destinationId Id) {
	if self != nil && self.observeLocalWrite && self.destinationId == destinationId {
		self.owner.pendingLocalWrites.Add(1)
	}
}

// Successful application handoff is monotonic across candidate replacement.
// A contract-only head cannot prove that the queued application was admitted.
// Queue acceptance is not a claim of physical delivery or a provider reply.
func (self *providerEvaluationAttempt) endLocalWrite(destinationId Id, admitted, application bool) {
	if self != nil && self.observeLocalWrite && self.destinationId == destinationId {
		if admitted && application {
			self.owner.applicationWriteAdmitted.Store(true)
		} else if !admitted {
			self.owner.localWriteFailed.Store(true)
		}
		self.owner.pendingLocalWrites.Add(-1)
	}
}

// True only with an observed pending/refused writer and no application frame
// ever admitted to a local route. Preserve the separate attempted-write fence
// used by contract acquisition. False does not prove contact or delivery.
func (self *RemoteUserNatMultiClient) ProviderLocalWriteUnavailable() bool {
	if self == nil {
		return false
	}
	unavailable := false
	for _, window := range self.windows {
		unavailable = unavailable || window.providerEvaluation.pendingLocalWrites.Load() > 0 || window.providerEvaluation.localWriteFailed.Load()
	}
	for _, window := range self.windows {
		if window.providerEvaluation.applicationWriteAdmitted.Load() {
			return false
		}
	}
	return unavailable
}
