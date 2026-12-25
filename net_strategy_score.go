package connect

// net_strategy_score.go — per-network, delivery-verified, decayed scoring for
// the client strategy racer.
//
// The racer ranked dialers by a global, time-unweighted success ratio credited
// at handshake/response time (`clientDialer.Weight`). Two problems the 2026
// evidence names:
//   - a global time-unweighted ratio mis-ranks when a regime changes within
//     days (iran blocked quic and dns-over-tcp in the ~5-day run-up to the
//     june 2025 outage), so a stale winner keeps its rank long after it stopped
//     working;
//   - "handshake succeeded" is meaningless under russia's 16 KiB freeze and
//     iran's 6-packet grey connections -- a path must DELIVER a real payload,
//     not merely connect (lantern credits a route only after a 64 KiB body
//     actually arrives).
//
// This file adds the deployed-systems consensus (psiphon tactics/replay,
// lantern bandit tracks, outline smart dialer) as a scoring layer that sits
// over the existing race, changing the SCORING and the success definition, not
// the staggered race or the priorities:
//   - delivery verdict: only a delivered payload of `deliveryVerifiedByteCount`
//     with no stall counts as success; a handshake, or a transfer that froze
//     short of it, does not;
//   - per-network keying: scores are keyed by a client-only network id
//     (a platform path generation by default, optionally a hashed stable
//     host identifier), which is NEVER uploaded;
//   - decay + ttl: evidence decays by a half-life and expires past a ttl, so a
//     stale winner loses weight and reverts toward neutral;
//   - a bounded store: a private path generation's records are dropped when
//     the generation ends, since nothing reads its id again, and a new record
//     sweeps expired records and evicts past a cap, so a host that names many
//     stable networks keeps a bounded store too (`StrategyScoreSettings`);
//   - retain a failed winner with probability ~0.5, so one transient stall does
//     not flip a proven winner (psiphon replay);
//   - an injected prior: server-pushed per-country/asn priors are a later phase
//     (they need a server channel, not built here); the scoring accepts an
//     injected prior so that phase can plug in.
//
// The score multiplies the dialer's static configured weight. The lifetime
// handshake ratio never enters production ranking. HTTP bodies and H1/WS
// message reads supply payload evidence; short clean responses stay neutral.
//
// Concurrency: `networkStrategyScores` is safe for concurrent use; every method
// takes `stateLock`. No external calls are made under the lock.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// deliveryVerifiedByteCount is the payload a dial must deliver, with no stall
// beyond the transport's bound, before it counts as a success. Lantern's rule:
// 64 KiB, enough to outlast the point where russia's tspu freezes a flow (16
// KiB) and where iran cuts a grey connection (a few packets).
const deliveryVerifiedByteCount int64 = 64 * 1024

// StrategyScoreSettings tunes the client strategy's per-network delivery
// scores (net_strategy_score.go). Construct with DefaultStrategyScoreSettings
// and change what differs.
type StrategyScoreSettings struct {
	// How fast delivery evidence decays: a record that no verdict refreshes
	// keeps half its evidence each half-life, and its score reverts toward the
	// prior. Six hours, so a regime change within days (iran blocked quic and
	// dns-over-tcp in the ~5 days before its june 2025 outage) is not
	// out-ranked by stale evidence, while the last few hours' evidence still
	// ranks. Non-positive turns decay off: evidence keeps its full weight until
	// the ttl.
	HalfLife time.Duration
	// How long a record lives after its last verdict. Past it the record is
	// dropped and the dialer reverts to the prior, or to neutral, whatever
	// decay had left. 24 hours, psiphon's replay default: four half-lives, by
	// when decay has left a sixteenth of the evidence. A new record also
	// sweeps every expired one. Non-positive never expires a record: decay
	// alone pulls it toward the prior, and MaxRecordCount bounds the store.
	Ttl time.Duration
	// The probability that a proven winner keeps its score on a failed
	// delivery, so one transient stall does not flip it (psiphon replay). A
	// half: a winner is forgiven about every other stall, so one that keeps
	// stalling still loses its rank. Non-positive never keeps it; one or more
	// always does.
	RetainFailedProbability float64
	// The share of a record's decayed evidence that must be deliveries for
	// the record to count as a proven winner, which RetainFailedProbability
	// may keep on a failed delivery. A half, the neutral score: a winner has
	// delivered at least as often as it stalled. Non-positive makes no record
	// a winner, so every failed delivery counts; above one no record reaches
	// it either.
	WinnerThreshold float64
	// The weight of the prior (neutral when there is none) in a record's
	// score, in observations: the score is (delivered + PriorMass * prior) /
	// (total + PriorMass) over the decayed evidence. One: a single fresh
	// verdict moves a dialer halfway from the prior (a neutral 0.5 to 0.75
	// or 0.25), and once decay leaves less than one observation of evidence
	// the prior outweighs it, which is how a stale winner loses its boost
	// before the ttl. Non-positive gives the prior no weight: a record's
	// score is its delivered share alone, however little evidence decay has
	// left, and a dialer with no record still takes the prior.
	PriorMass float64
	// The most records the store keeps, one for each dialer with a verdict on
	// each network. A new record first sweeps the expired ones and then, at
	// the cap, evicts the least recently updated, so a host that names many
	// networks (SetNetworkId) keeps a bounded store. A private path
	// generation's records are dropped when it ends, whatever this is. 1024:
	// the current network's whole dialer set (the built-in dialers and up to
	// ClientStrategySettings.MaxExtenderCount extenders) about seven times
	// over, in about 150 KiB at about 150 B a record. Non-positive leaves the
	// count unbounded: only the ttl sweep bounds the store.
	MaxRecordCount int
}

// DefaultStrategyScoreSettings returns new settings on every call.
func DefaultStrategyScoreSettings() *StrategyScoreSettings {
	return &StrategyScoreSettings{
		HalfLife:                6 * time.Hour,
		Ttl:                     24 * time.Hour,
		RetainFailedProbability: 0.5,
		WinnerThreshold:         0.5,
		PriorMass:               1,
		MaxRecordCount:          1024,
	}
}

// strategyScoreNeutral is the score that maps to a multiplier of 1.0: the
// value of an unknown dialer and the default prior. A fact of
// `scoreToMultiplier`, not a tunable.
const strategyScoreNeutral = 0.5

// strategyVerdict is the outcome of one dial, finalized after the delivery
// canary rather than at the handshake.
type strategyVerdict int

const (
	// verdictHandshake is a dial that connected but has delivered nothing yet.
	// It is NOT a success: it neither credits nor penalizes the score. The
	// delivery verdict replaces it once a real payload reaches (or fails to
	// reach) `deliveryVerifiedByteCount`.
	verdictHandshake strategyVerdict = iota
	// verdictDelivered is a dial that moved `deliveryVerifiedByteCount` with no
	// stall. The only verdict that credits success.
	verdictDelivered
	// verdictStalled is a dial that connected but whose transfer froze short of
	// `deliveryVerifiedByteCount` (russia's 16 KiB freeze) -- a failed
	// delivery, not a success.
	verdictStalled
	// verdictFailed is a dial that did not connect at all. Scored like a stall.
	verdictFailed
)

// classifyDelivery is where a transport finalizes a dial's outcome: a payload
// of at least `deliveryVerifiedByteCount` that did not stall is delivered;
// anything less -- including a handshake that then froze at 16 KiB -- is a
// stall. This is the single place the "a path must deliver" rule lives.
func classifyDelivery(bytesDelivered int64, stalled bool) strategyVerdict {
	if stalled || bytesDelivered < deliveryVerifiedByteCount {
		return verdictStalled
	}
	return verdictDelivered
}

// deriveNetworkId maps the client-only network identifiers (wifi bssid,
// cellular mcc-mnc) to an opaque local key. The raw identifiers are hashed so
// not even the in-process key is the bssid, and the result is used ONLY as a
// local map key -- it is never placed in any uploaded or emitted field (see
// `strategyScoreReport`). An empty input yields the empty id, the "unknown
// network" bucket.
func deriveNetworkId(identifiers ...string) string {
	joined := strings.Join(identifiers, "\x00")
	if joined == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(joined))
	return hex.EncodeToString(sum[:8])
}

// scoreToMultiplier maps a score in [0,1] to a shuffle-weight multiplier in
// [0.5, 1.5]: neutral (0.5) is 1.0, a proven deliverer is up to 1.5, a proven
// staller down to 0.5. A multiplier keeps the existing weighted shuffle and
// priorities intact and only biases the draw.
func scoreToMultiplier(score float32) float32 {
	return 0.5 + score
}

type networkScoreKey struct {
	networkId string
	dialerKey string
}

// A stable configuration hash plus its activation generation prevents a late
// attempt from repopulating an earlier configuration after it returns.
type strategyScoreConfig struct {
	hash       string
	generation uint64
}

// decayedScore holds the delivered and total evidence mass as of updateTime.
// The ratio alone is decay-invariant, so ranking uses the absolute masses
// blended with the prior (`PriorMass`): as the masses decay the
// blend reverts toward the prior, which is what makes a stale winner lose
// weight.
type decayedScore struct {
	deliveredWeight float64
	totalWeight     float64
	// last verdict time: both the decay anchor and the ttl anchor. Reads never
	// advance it, so a frequently-weighed record still ages out on schedule.
	updateTime time.Time
}

// decayFactor is 0.5^(elapsed/halfLife), 1 when now is not after updateTime
// or halfLife is not positive (no decay).
func (self *decayedScore) decayFactor(now time.Time, halfLife time.Duration) float64 {
	if halfLife <= 0 || !now.After(self.updateTime) {
		return 1
	}
	return math.Pow(0.5, float64(now.Sub(self.updateTime))/float64(halfLife))
}

// decayTo scales the stored masses to now and moves the anchor; called only
// when a verdict is recorded.
func (self *decayedScore) decayTo(now time.Time, halfLife time.Duration) {
	factor := self.decayFactor(now, halfLife)
	self.deliveredWeight *= factor
	self.totalWeight *= factor
	self.updateTime = now
}

// decayedRatioAt is delivered/total after decaying to now, 0 when there is no
// evidence. Used only for the winner test; the ranking blend uses the masses.
func (self *decayedScore) decayedRatioAt(now time.Time, halfLife time.Duration) float64 {
	factor := self.decayFactor(now, halfLife)
	total := self.totalWeight * factor
	if total <= 0 {
		return 0
	}
	return (self.deliveredWeight * factor) / total
}

type networkStrategyScores struct {
	stateLock sync.Mutex
	scores    map[networkScoreKey]*decayedScore

	// configHash invalidates the whole store when the strategy config changes
	// (a new app version, new server-pushed tactics): a winner learned under
	// the old strategy set must not be replayed under the new one.
	configHash       string
	configGeneration uint64

	// The strategy's current network, set under the strategy's lock
	// (`ClientStrategy.setCurrentNetworkIdWithLock`), and whether its id is a
	// private path generation (`ClientStrategy.networkChanged`) rather than a
	// stable id a host named (`SetNetworkId`). A private generation is never
	// current again once the strategy leaves it, so its records are dropped
	// then, and a verdict stamped with it that finishes later is ignored. A
	// bare store is on no private generation and records every verdict.
	currentNetworkId      string
	currentNetworkPrivate bool

	settings StrategyScoreSettings

	// now and retainFailedWinner are seams. now defaults to time.Now;
	// retainFailedWinner defaults to a draw from the store's own
	// NewSecureRand generator. Tests inject a fake clock and a scripted coin
	// for determinism.
	now                func() time.Time
	retainFailedWinner func() bool

	// prior is the injected server prior for a dialer on a network, in [0,1];
	// nil (the default) means no prior, which is neutral. The server-pushed
	// per-country/asn prior is a later phase that supplies this; nothing here
	// opens a server channel.
	prior func(networkId string, dialerKey string) (float32, bool)

	// When each dialer last read a complete api answer on each network
	// (recordAnswerForConfig). An answer is too short to prove a path
	// delivers, so it credits no score and the ranking never reads it; it
	// makes the dialer warm for a GET's race (ClientStrategy.dialerWarm), so
	// that a network stops racing every route for every GET once its first
	// answers came back (net_http_api_race.go). A POST still proves its route
	// with a hello of its own. A stalled or failed
	// verdict of the dialer on the network ends it. Kept, bounded and dropped
	// as the scores are: the ttl, MaxRecordCount, a configuration change and
	// the end of a private generation.
	answerTimes map[networkScoreKey]time.Time
	// Moves on each new answer mark and each delivered verdict, the evidence
	// that makes a dialer warm, so that a race reads its routes' evidence
	// again only when it changed (evidenceGenerationValue).
	evidenceGeneration atomic.Uint64
}

// newNetworkStrategyScores builds an empty store with the default settings.
func newNetworkStrategyScores() *networkStrategyScores {
	return newNetworkStrategyScoresWithSettings(DefaultStrategyScoreSettings())
}

// newNetworkStrategyScoresWithSettings builds an empty store with a copy of
// settings. The retain coin draws from a generator seeded from crypto/rand,
// never from the clock: which proven winner survives a stall shows on the
// wire, so it must not follow from when the client started.
func newNetworkStrategyScoresWithSettings(settings *StrategyScoreSettings) *networkStrategyScores {
	// shared by every retain draw, so guarded by stateLock
	rng := NewSecureRand()
	scores := &networkStrategyScores{
		scores:      map[networkScoreKey]*decayedScore{},
		answerTimes: map[networkScoreKey]time.Time{},
		settings:    *settings,
		now:         time.Now,
	}
	scores.retainFailedWinner = func() bool {
		scores.stateLock.Lock()
		defer scores.stateLock.Unlock()
		return rng.Float64() < scores.settings.RetainFailedProbability
	}
	return scores
}

// setConfigHash clears every learned score when the config hash changes,
// invalidating replay across a strategy-set change. The first call establishes
// the baseline and clears nothing.
func (self *networkStrategyScores) setConfigHash(configHash string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.configHash == configHash {
		return
	}
	if self.configHash != "" {
		self.scores = map[networkScoreKey]*decayedScore{}
		self.answerTimes = map[networkScoreKey]time.Time{}
	}
	self.configHash = configHash
	self.configGeneration++
}

// Snapshots immutable attempt ownership before consulting the strategy's live
// dialers. A concurrent configuration change can only make this snapshot stale.
func (self *networkStrategyScores) configuration() strategyScoreConfig {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return strategyScoreConfig{hash: self.configHash, generation: self.configGeneration}
}

// Moves the store onto the strategy's current network. Leaving a private
// generation drops its records: no read and no new attempt can reach its id
// again, and Go maps do not shrink, so kept records would stay for the life of
// the strategy. A stable id keeps its records for a later visit, bounded by
// the ttl and MaxRecordCount. Naming the private generation that is current
// (only the empty id can be both) keeps its records, since the network is the
// same.
func (self *networkStrategyScores) setCurrentNetwork(networkId string, private bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.currentNetworkPrivate && self.currentNetworkId != networkId {
		for key := range self.scores {
			if key.networkId == self.currentNetworkId {
				delete(self.scores, key)
			}
		}
		for key := range self.answerTimes {
			if key.networkId == self.currentNetworkId {
				delete(self.answerTimes, key)
			}
		}
	}
	self.currentNetworkId = networkId
	self.currentNetworkPrivate = private
}

// Whether the current network is a private generation, which an attempt
// stamps so that its verdict is ignored once the generation ends. The
// strategy calls this under its lock, with the network it stamps.
func (self *networkStrategyScores) onPrivateNetwork() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.currentNetworkPrivate
}

// recordVerdict folds one finalized dial outcome into the per-network record.
// A handshake-only verdict is a no-op: nothing is credited until the delivery
// canary resolves. A delivered verdict credits; a stalled/failed verdict
// penalizes, except that a proven winner is retained with
// `RetainFailedProbability` so one transient stall does not flip it.
func (self *networkStrategyScores) recordVerdict(networkId string, dialerKey string, verdict strategyVerdict) {
	self.recordVerdictForConfig(nil, false, networkId, dialerKey, verdict)
}

// Late deliveries cannot repopulate scores after their strategy set changed,
// or after the private network generation they were stamped with ended
// (privateNetwork): its records were dropped then, and a record under its id
// would never be read. A new record first bounds the store (MaxRecordCount).
func (self *networkStrategyScores) recordVerdictForConfig(config *strategyScoreConfig, privateNetwork bool, networkId string, dialerKey string, verdict strategyVerdict) {
	if verdict == verdictHandshake {
		return
	}
	// the retain coin is drawn outside stateLock (its default takes the lock)
	retainCoin := false
	if verdict == verdictStalled || verdict == verdictFailed {
		retainCoin = self.retainFailedWinner()
	}

	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if config != nil && (config.hash != self.configHash || config.generation != self.configGeneration) {
		return
	}
	if privateNetwork && networkId != self.currentNetworkId {
		return
	}

	now := self.now()
	key := networkScoreKey{networkId: networkId, dialerKey: dialerKey}
	switch verdict {
	case verdictDelivered:
		self.evidenceGeneration.Add(1)
	case verdictStalled, verdictFailed:
		// the route failed on the network since it answered: the api's races
		// race it again (answerTimes), whatever the retain coin keeps
		delete(self.answerTimes, key)
	}
	score := self.scores[key]
	if score == nil {
		// Bound the store before it grows. Weight drops only the expired record
		// it reads, and only a private generation's records go when it ends, so
		// a stable id that is not read again would keep its records. A pass
		// reads at most MaxRecordCount records, and only for a new key.
		if ttl := self.settings.Ttl; 0 < ttl {
			for recordKey, record := range self.scores {
				if ttl <= now.Sub(record.updateTime) {
					delete(self.scores, recordKey)
				}
			}
		}
		if maxRecordCount := self.settings.MaxRecordCount; 0 < maxRecordCount {
			for maxRecordCount <= len(self.scores) {
				// evict the least recently updated
				var oldestKey networkScoreKey
				var oldest *decayedScore
				for recordKey, record := range self.scores {
					if oldest == nil || record.updateTime.Before(oldest.updateTime) {
						oldestKey = recordKey
						oldest = record
					}
				}
				delete(self.scores, oldestKey)
			}
		}
		score = &decayedScore{updateTime: now}
		self.scores[key] = score
	}
	score.decayTo(now, self.settings.HalfLife)

	switch verdict {
	case verdictDelivered:
		score.deliveredWeight += 1
		score.totalWeight += 1
	case verdictStalled, verdictFailed:
		winnerThreshold := self.settings.WinnerThreshold
		isWinner := 0 < winnerThreshold && winnerThreshold <= score.decayedRatioAt(now, self.settings.HalfLife)
		if isWinner && retainCoin {
			// keep the winner: do not count this failure against it
			return
		}
		score.totalWeight += 1
	}
}

// Records that the dialer read a complete api answer on the network
// (answerTimes), under a verdict's fences: an attempt of a configuration or a
// private generation that has ended records nothing. A new mark first bounds
// the marks as a new record bounds the scores.
func (self *networkStrategyScores) recordAnswerForConfig(config *strategyScoreConfig, privateNetwork bool, networkId string, dialerKey string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if config != nil && (config.hash != self.configHash || config.generation != self.configGeneration) {
		return
	}
	if privateNetwork && networkId != self.currentNetworkId {
		return
	}
	now := self.now()
	key := networkScoreKey{networkId: networkId, dialerKey: dialerKey}
	if _, ok := self.answerTimes[key]; !ok {
		if ttl := self.settings.Ttl; 0 < ttl {
			for answerKey, answerTime := range self.answerTimes {
				if ttl <= now.Sub(answerTime) {
					delete(self.answerTimes, answerKey)
				}
			}
		}
		if maxRecordCount := self.settings.MaxRecordCount; 0 < maxRecordCount {
			for maxRecordCount <= len(self.answerTimes) {
				// drop the least recently answered
				var oldestKey networkScoreKey
				var oldestTime time.Time
				first := true
				for answerKey, answerTime := range self.answerTimes {
					if first || answerTime.Before(oldestTime) {
						oldestKey, oldestTime, first = answerKey, answerTime, false
					}
				}
				delete(self.answerTimes, oldestKey)
			}
		}
		self.evidenceGeneration.Add(1)
	}
	self.answerTimes[key] = now
}

// Whether the dialer read a complete api answer on the network within the ttl
// and has not failed there since (answerTimes). A read never adds a mark.
func (self *networkStrategyScores) answered(networkId string, dialerKey string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	key := networkScoreKey{networkId: networkId, dialerKey: dialerKey}
	answerTime, ok := self.answerTimes[key]
	if !ok {
		return false
	}
	if ttl := self.settings.Ttl; 0 < ttl && ttl <= self.now().Sub(answerTime) {
		delete(self.answerTimes, key)
		return false
	}
	return true
}

// Ends the dialer's answer mark on the network: an api race found it unable
// to write a request within its head start while another route answered.
func (self *networkStrategyScores) forgetAnswer(networkId string, dialerKey string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.answerTimes, networkScoreKey{networkId: networkId, dialerKey: dialerKey})
}

// The count of the changes of the evidence that makes a dialer warm
// (evidenceGeneration). Safe without the lock.
func (self *networkStrategyScores) evidenceGenerationValue() uint64 {
	return self.evidenceGeneration.Load()
}

// weight is the shuffle-weight multiplier for a dialer on a network: the
// delivered/total evidence (decayed) blended with the prior, mapped through
// `scoreToMultiplier`. An expired (past ttl) or absent record reverts to the
// prior, or to neutral 1.0 when there is none -- so an un-learned strategy
// races exactly as before. A read never adds a record.
func (self *networkStrategyScores) weight(networkId string, dialerKey string) float32 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	now := self.now()
	priorValue := float64(strategyScoreNeutral)
	if self.prior != nil {
		if p, ok := self.prior(networkId, dialerKey); ok {
			priorValue = float64(p)
		}
	}
	key := networkScoreKey{networkId: networkId, dialerKey: dialerKey}
	score := self.scores[key]
	if score == nil || (0 < self.settings.Ttl && self.settings.Ttl <= now.Sub(score.updateTime)) {
		if score != nil {
			delete(self.scores, key)
		}
		return scoreToMultiplier(float32(priorValue))
	}
	factor := score.decayFactor(now, self.settings.HalfLife)
	delivered := score.deliveredWeight * factor
	total := score.totalWeight * factor
	priorMass := max(self.settings.PriorMass, 0)
	if total+priorMass <= 0 {
		// no evidence left and no weight on the prior
		return scoreToMultiplier(float32(priorValue))
	}
	effective := (delivered + priorMass*priorValue) / (total + priorMass)
	return scoreToMultiplier(float32(effective))
}

// strategyScoreReport is the uploadable telemetry shape: delivery outcomes
// bucketed by strategy family, aggregated across ALL networks. It carries NO
// network id and NO per-network keys -- the network id is client-only. A test
// asserts the id never appears in this struct or its json.
type strategyScoreReport struct {
	Families map[string]strategyFamilyOutcomes `json:"families"`
}

type strategyFamilyOutcomes struct {
	Delivered int `json:"delivered"`
	Stalled   int `json:"stalled"`
}

// report aggregates the learned evidence into uploadable telemetry, dropping
// the network id entirely: it buckets by strategy family (the dialer key's
// family prefix) and sums across networks. Two clients on different networks
// with the same outcomes produce the same report.
func (self *networkStrategyScores) report() strategyScoreReport {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	families := map[string]strategyFamilyOutcomes{}
	for key, score := range self.scores {
		family := strategyFamilyOf(key.dialerKey)
		outcomes := families[family]
		// round the decayed masses to whole observations for the bucket
		outcomes.Delivered += int(math.Round(score.deliveredWeight))
		outcomes.Stalled += int(math.Round(score.totalWeight - score.deliveredWeight))
		families[family] = outcomes
	}
	return strategyScoreReport{Families: families}
}

// strategyFamilyOf is the family of a dialer key: the part before the first
// space, so "extender tcptls" and an address-qualified key share the family
// "extender" ... actually the family is the whole description without any
// address, which the dialer key places before a "|". Keys without a "|" are
// their own family.
func strategyFamilyOf(dialerKey string) string {
	if i := strings.IndexByte(dialerKey, '|'); 0 <= i {
		return dialerKey[:i]
	}
	return dialerKey
}

// sortedFamilies is a test/diagnostic helper: the report's families in a
// stable order.
func (self strategyScoreReport) sortedFamilies() []string {
	families := make([]string, 0, len(self.Families))
	for family := range self.Families {
		families = append(families, family)
	}
	sort.Strings(families)
	return families
}

// marshalJson is the exact bytes an uploader would send; the no-id test scans
// it for the network id.
func (self strategyScoreReport) marshalJson() ([]byte, error) {
	return json.Marshal(self)
}

// setPrior installs the injected per-network prior (the server-prior phase's
// seam). nil restores neutral.
func (self *networkStrategyScores) setPrior(prior func(networkId string, dialerKey string) (float32, bool)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.prior = prior
}

// The opaque vless configuration identity includes every dialing field while
// omitting its display name and unused crawl hint. Normalized defaults and user
// ids keep equivalent configurations stable. Only the hash is retained.
func vlessStrategyKey(config *VlessConfig) string {
	identity := config.Copy()
	identity.Name, identity.SpiderX = "", ""
	identity.Network, identity.Security = config.network(), config.security()
	identity.ServerName, identity.Host = config.serverName(), config.httpHost()
	identity.Path = vlessHttpRequestUrl(config).String()
	if id, err := vlessId(config.Id); err == nil {
		identity.Id = hex.EncodeToString(id[:])
	}
	if len(identity.Alpns) == 0 {
		identity.Alpns = nil
	}
	// VlessConfig contains only json-compatible scalar and slice fields.
	encoded, _ := json.Marshal(identity)
	sum := sha256.Sum256(encoded)
	return "vless|" + hex.EncodeToString(sum[:])
}

// The scoring identity separates endpoint configurations without changing the
// description before "|", which is the only part family telemetry publishes.
func (self *clientDialer) dialerKey() string {
	if self.strategyKey != "" {
		return self.strategyKey
	}
	if self.extenderConfig != nil {
		return self.description + "|" + self.extenderConfig.Ip.Unmap().String()
	}
	return self.description
}

// strategyDialerKey rebuilds the scoring key from the info a completed dial
// reports, so a delivery outcome lands on the same record the ranking reads.
func (self *DialerInfo) strategyDialerKey() string {
	if self.strategyKey != "" {
		return self.strategyKey
	}
	if self.ExtenderIp.IsValid() {
		return self.Description + "|" + self.ExtenderIp.Unmap().String()
	}
	return self.Description
}

// Finalizes a stamped attempt at most once, against its original network and
// strategy configuration. HTTP and H1/WS reads report automatically. Consumers
// of the raw WebSocket API can use its returned DialerInfo to report delivery;
// a manually constructed description cannot be attributed and is ignored.
func (self *ClientStrategy) RecordDeliveryOutcome(info *DialerInfo, bytesDelivered int64, stalled bool) {
	if self == nil || self.scores == nil || info == nil || info.delivery == nil || info.delivery.scores != self.scores {
		return
	}
	info.delivery.finish(classifyDelivery(bytesDelivered, stalled))
}

// Owns one attempt's immutable network/config identity and one delivery verdict.
// Reads and explicit outcome reports may run concurrently.
type strategyDeliveryAttempt struct {
	scores    *networkStrategyScores
	networkId string
	// networkId is a private path generation, whose verdict counts only while
	// it is current
	privateNetwork bool
	dialerKey      string
	config         strategyScoreConfig
	stateLock      sync.Mutex
	bytesDelivered int64
	finished       bool
}

// Captures attribution before dialing, including for attempts that finish after
// a network transition. An unstamped DialerInfo is never evidence.
func (self *ClientStrategy) dialerInfo(dialer *clientDialer) *DialerInfo {
	info := dialer.Info()
	if info == nil || self.scores == nil {
		return info
	}
	config := self.scores.configuration()
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if !self.dialers[dialer] {
			// A selection retired before stamping owns no current attempt.
			return
		}
		info.delivery = &strategyDeliveryAttempt{
			scores:         self.scores,
			networkId:      self.currentNetworkId,
			privateNetwork: self.scores.onPrivateNetwork(),
			dialerKey:      info.strategyDialerKey(),
			config:         config,
		}
	}()
	return info
}

// Serial preference uses the same decayed network evidence as weighted racing.
func (self *ClientStrategy) dialerDelivered(dialer *clientDialer) bool {
	if self.scores == nil {
		return dialer.IsLastSuccess()
	}
	info := self.dialerInfo(dialer)
	if info == nil || info.delivery == nil {
		return false
	}
	return 1 < self.scores.weight(info.delivery.networkId, info.delivery.dialerKey)
}

// Whether a race sends to the dialer first instead of racing it: it delivered
// on the current network (dialerDelivered), or, for a GET's race (`answers`),
// read a complete api answer there that no failure followed (answerTimes).
// Every other race needs the delivery: a POST proves its route with a hello
// of its own, and a carrier needs a route that delivers.
func (self *ClientStrategy) dialerWarm(dialer *clientDialer, answers bool) bool {
	if self.scores == nil {
		return dialer.IsLastSuccess()
	}
	info := self.dialerInfo(dialer)
	if info == nil || info.delivery == nil {
		return false
	}
	if 1 < self.scores.weight(info.delivery.networkId, info.delivery.dialerKey) {
		return true
	}
	return answers && self.scores.answered(info.delivery.networkId, info.delivery.dialerKey)
}

// Ends the dialer's answer mark on the current network (forgetAnswer).
func (self *ClientStrategy) forgetDialerAnswer(dialer *clientDialer) {
	if self.scores == nil {
		return
	}
	info := self.dialerInfo(dialer)
	if info == nil || info.delivery == nil {
		return
	}
	self.scores.forgetAnswer(info.delivery.networkId, info.delivery.dialerKey)
}

// The count of the changes of the strategy's warm evidence
// (evidenceGenerationValue), zero for a bare strategy.
func (self *ClientStrategy) evidenceGeneration() uint64 {
	if self.scores == nil {
		return 0
	}
	return self.scores.evidenceGenerationValue()
}

// Finalizes at most once, with the score store called outside the attempt lock.
func (self *strategyDeliveryAttempt) finish(verdict strategyVerdict) {
	if self.markFinished() {
		self.scores.recordVerdictForConfig(&self.config, self.privateNetwork, self.networkId, self.dialerKey, verdict)
	}
}

// Finalizes a complete api answer short of a delivery: neutral for the score,
// and the dialer's answer mark on its network (recordAnswerForConfig).
func (self *strategyDeliveryAttempt) finishAnswered() {
	if self.markFinished() {
		self.scores.recordAnswerForConfig(&self.config, self.privateNetwork, self.networkId, self.dialerKey)
	}
}

// Whether this call finalized the attempt, which no other call did before.
func (self *strategyDeliveryAttempt) markFinished() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.finished {
		return false
	}
	self.finished = true
	return true
}

// Only received payload credits delivery. Clean short responses are neutral
// for the score, and a complete HTTP answer marks the dialer answered for a
// GET's race (finishAnswered); canceled race losers are neutral; read
// failures and deadlines are stalls.
func (self *DialerInfo) observeRead(ctx context.Context, count int, err error, finalEof bool) {
	if self == nil || self.delivery == nil {
		return
	}
	attempt := self.delivery
	bytesDelivered := func() int64 {
		attempt.stateLock.Lock()
		defer attempt.stateLock.Unlock()
		if attempt.finished {
			return -1
		}
		attempt.bytesDelivered += int64(count)
		return attempt.bytesDelivered
	}()
	if bytesDelivered < 0 {
		return
	}
	cleanEnd := errors.Is(err, io.EOF) || websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway)
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		attempt.finish(verdictHandshake)
	case err != nil && !cleanEnd:
		attempt.finish(verdictStalled)
	case deliveryVerifiedByteCount <= bytesDelivered:
		attempt.finish(verdictDelivered)
	case cleanEnd:
		if finalEof {
			attempt.finishAnswered()
		}
	}
}

// Optionally supplies stable host identifiers to revisit a network's evidence.
// Raw identifiers are hashed and never uploaded. Without this optional hint,
// the existing NetworkChanged platform signal supplies a fresh local generation.
// Existing attempts retain their original identity after either kind of change,
// though a verdict of a private generation that has ended is ignored.
func (self *ClientStrategy) SetNetworkId(identifiers ...string) {
	networkId := deriveNetworkId(identifiers...)
	changed := false
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.currentNetworkId != networkId {
			self.findProvidersNetworkGeneration++
			changed = true
		}
		// a named network is stable, even the one that was the current
		// private generation
		self.setCurrentNetworkIdWithLock(networkId, false)
	}()
	if changed {
		// another network holds no mode for what this one showed
		self.h3PathHold.networkChanged()
	}
}

// Moves the strategy onto a network: a private path generation
// (networkChanged), which is never current again once left, or a stable id a
// host named (SetNetworkId). The scores learn of the move in the same locked
// scope, so an attempt stamped under mutex sees the network and whether it is
// private together. The caller holds mutex.
func (self *ClientStrategy) setCurrentNetworkIdWithLock(networkId string, private bool) {
	self.currentNetworkId = networkId
	if self.scores != nil {
		self.scores.setCurrentNetwork(networkId, private)
	}
}

// SetStrategyPrior installs the injected per-network prior the scoring blends
// in where it has no local evidence. The server-pushed per-country/asn prior is
// a later phase (it needs a server channel, not built here); this is the seam
// it plugs into.
func (self *ClientStrategy) SetStrategyPrior(prior func(networkId string, dialerKey string) (float32, bool)) {
	if self.scores == nil {
		return
	}
	self.scores.setPrior(prior)
}

// strategyConfigHashWithLock hashes the live dialer-set identity and the tls
// fingerprint kill switch, so any change to which dialers exist (vless added,
// extenders configured, the fingerprint flipped) yields a new hash and
// invalidates learned winners. The caller holds mutex.
func (self *ClientStrategy) strategyConfigHashWithLock() string {
	keys := make([]string, 0, len(self.dialers))
	for dialer := range self.dialers {
		keys = append(keys, dialer.dialerKey())
	}
	sort.Strings(keys)
	fingerprint := ""
	if self.settings != nil {
		fingerprint = self.settings.TlsClientHelloFingerprint
	}
	sum := sha256.Sum256([]byte(fingerprint + "\x00" + strings.Join(keys, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// invalidateScoresForConfigChangeWithLock recomputes the config hash and clears
// learned scores if it changed. The caller holds mutex. A no-op when scoring is
// not set up (a bare test-constructed strategy).
func (self *ClientStrategy) invalidateScoresForConfigChangeWithLock() {
	if self.scores == nil {
		return
	}
	self.scores.setConfigHash(self.strategyConfigHashWithLock())
}
