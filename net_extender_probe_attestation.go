package connect

import (
	"cmp"
	"context"
	"encoding/hex"
	"slices"
	"sync"
	"time"
)

// The attestation of every provider in a process beyond the one its probe
// pass attests as (GEOMAP §2.5, §5.1).
//
// A network client's probe pass ranks the extenders and attests as one
// provider, the first one installed (ExtenderNetworkClient.SetProbeAttestor).
// A process that runs several providers on one path -- several devices in one
// network space, the slots of a miner that share a dial path -- used to
// attest as that one alone, so every other provider of the process never
// appeared in a ping report and the operator could never place it (about 4%
// of the providers online were pinged on 2026-12-21). This runner attests as
// each of the others: every provider attests the closest extenders the pass
// ranked -- the window, up to WindowCount of them, the provider's designed
// sample -- under its own client key, and reports its pings through its own
// reporter, so each report is signed by the provider whose path it measured.
//
// The runner never ranks and never writes the directory: it reads the samples
// the pass measured to choose the window, and the latency it measures is the
// attestor's claim, reported and nothing else. A space that reads another's
// directory (sdk NewNetworkSpaceWithUrlsOnExtenderHost) runs its own runner
// over its own dial path, since a ping must measure the path of the provider
// that signs it.
//
// The load is bounded per runner, whatever the number of providers: one
// candidate probe -- ProbeCountPerExtender probes -- per ProbeInterval, the
// runner waiting the whole interval after each, so a process makes at most
// ProbeCountPerExtender probes per ProbeInterval for all of its providers
// together. Each provider attests each extender of its window again once per
// RefreshTimeout after a co-signed attestation, or after RetryTimeout when the
// target refused, sent no verdict or could not be dialed. The state is
// bounded too: at most MaxAttestorCount providers, and per provider the due
// times of the window alone.
//
// Safe for concurrent use. The loop runs from construction until the context
// ends or Close.
type ExtenderProbeAttestation struct {
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	done      chan struct{}
	log       Logger

	settings        *ExtenderProbeAttestationSettings
	directory       *ExtenderDirectory
	connectSettings *ConnectSettings

	wake *Monitor

	stateLock sync.Mutex
	// in the order they were added
	entries []*extenderProbeAttestationEntry
	// the entry the next pick starts from, so every provider is served in
	// turn and none waits behind another's whole window
	nextEntryIndex int
	// candidate probes made, for the status and the tests
	probeCount int
}

// One provider the runner attests as.
type extenderProbeAttestationEntry struct {
	attestor *ExtenderProbeAttestor
	reporter *ExtenderPingReporter
	// by the identity key (hex) of an extender of the window, when this
	// provider attests it next; an extender with none is due now
	dueTimes map[string]time.Time
}

// How the runner paces and sizes its attestation. The defaults are the
// network client's own (ExtenderNetworkClientSettings: the Attestor* fields,
// the window and the probe budget), so a provider attested here samples what
// the provider of the pass samples.
type ExtenderProbeAttestationSettings struct {
	Log Logger

	// The least time between two candidate probes of the runner, the
	// per-device rate limit (ExtenderNetworkClientSettings.AttestorProbeInterval).
	// Non-positive attests as no provider.
	ProbeInterval time.Duration
	// How long a co-signed attestation of an extender stands before the
	// provider attests it again (AttestorRefreshTimeout).
	RefreshTimeout time.Duration
	// How long a provider waits before it attests an extender again after an
	// attestation that was not co-signed (AttestorRetryTimeout).
	RetryTimeout time.Duration
	// The most providers one runner attests as (AttestorMaxCount).
	MaxAttestorCount int

	// The window: the closest WindowCount extenders by the samples the pass
	// measured, verified and distinct, drawn from the first CandidateCount
	// verified candidates of each family the host has.
	WindowCount    int
	CandidateCount int
	// the probes one candidate gets, of which the lowest rtt is the claim,
	// and the budget of one probe
	ProbeCountPerExtender int
	ProbeTimeout          time.Duration
	// How long the loop waits with no provider, unless one is added.
	IdleTimeout time.Duration
	// How long the loop waits to look again at a window with no extender
	// measured yet, unless the pass that measures wakes it
	// (AttestorWindowTimeout).
	WindowTimeout time.Duration

	// The only clock the runner reads. Tests install a fake one.
	Now func() time.Time
	// When set, replaces time.After as the loop's waits. Tests read the wait
	// the loop chose through it and hold the loop on it without a sleep.
	After func(wait time.Duration) <-chan time.Time
	// When set, replaces the host family probe (probeFamilySupport).
	IpVersionSupported func(ipVersion int) bool
	// When set, replaces one probe of one carrier inside the carrier walk, as
	// ExtenderNetworkClientSettings.ProbeLatency does. Nil is
	// ProbeExtenderLatency over the runner's connect settings.
	ProbeLatency func(
		ctx context.Context,
		extenderConfig *ExtenderConfig,
		attestor *ExtenderProbeAttestor,
	) (*ExtenderLatencyProbe, error)
}

// The runner settings of DefaultExtenderNetworkClientSettings.
func DefaultExtenderProbeAttestationSettings() *ExtenderProbeAttestationSettings {
	return ExtenderProbeAttestationSettingsFor(DefaultExtenderNetworkClientSettings())
}

// The runner settings a network client with these settings runs: its
// Attestor* fields, its window and probe budget, its refresh period as the
// idle wait, and its clock, waits and seams. A space that runs a runner of
// its own, over another space's directory, builds it from the settings its
// network client would have.
func ExtenderProbeAttestationSettingsFor(settings *ExtenderNetworkClientSettings) *ExtenderProbeAttestationSettings {
	now := settings.Now
	if now == nil {
		now = time.Now
	}
	return &ExtenderProbeAttestationSettings{
		Log:                   settings.Log,
		ProbeInterval:         settings.AttestorProbeInterval,
		RefreshTimeout:        settings.AttestorRefreshTimeout,
		RetryTimeout:          settings.AttestorRetryTimeout,
		MaxAttestorCount:      settings.AttestorMaxCount,
		WindowCount:           settings.ProbeWindowCount,
		CandidateCount:        settings.ProbeMaxCandidateCount,
		ProbeCountPerExtender: settings.ProbeCountPerExtender,
		ProbeTimeout:          settings.ProbeTimeout,
		IdleTimeout:           settings.RebootstrapTimeout,
		WindowTimeout:         settings.AttestorWindowTimeout,
		Now:                   now,
		After:                 settings.ProbeAfter,
		IpVersionSupported:    settings.IpVersionSupported,
		ProbeLatency:          settings.ProbeLatency,
	}
}

// The runner is running when this returns. `directory` is where the window is
// read from, and `connectSettings` the dial path every probe takes, nil for
// the default; neither is written.
func NewExtenderProbeAttestation(
	ctx context.Context,
	directory *ExtenderDirectory,
	connectSettings *ConnectSettings,
	settings *ExtenderProbeAttestationSettings,
) *ExtenderProbeAttestation {
	if settings == nil {
		settings = DefaultExtenderProbeAttestationSettings()
	}
	if settings.Now == nil {
		copied := *settings
		copied.Now = time.Now
		settings = &copied
	}
	if connectSettings == nil {
		connectSettings = DefaultConnectSettings()
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	self := &ExtenderProbeAttestation{
		ctx:             cancelCtx,
		cancel:          cancel,
		done:            make(chan struct{}),
		log:             loggerOrDefault(settings.Log),
		settings:        settings,
		directory:       directory,
		connectSettings: connectSettings,
		wake:            NewMonitor(),
		entries:         []*extenderProbeAttestationEntry{},
	}
	go HandleError(func() {
		defer close(self.done)
		self.run()
	}, cancel)
	return self
}

// Attests as the provider from now on, reporting through `reporter`, or
// replaces the reporter of one already added. An attestor that names no
// single provider, or a nil reporter -- a ping nobody reports is not worth
// the extender's work -- is refused (false), and so is one past
// MaxAttestorCount.
func (self *ExtenderProbeAttestation) Add(attestor *ExtenderProbeAttestor, reporter *ExtenderPingReporter) bool {
	if attestor.Kind() != ExtenderPingerKindProvider || reporter == nil {
		return false
	}
	added := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, entry := range self.entries {
			if entry.attestor == attestor {
				entry.reporter = reporter
				return true
			}
		}
		if self.settings.MaxAttestorCount <= len(self.entries) {
			return false
		}
		self.entries = append(self.entries, &extenderProbeAttestationEntry{
			attestor: attestor,
			reporter: reporter,
			dueTimes: map[string]time.Time{},
		})
		self.wake.NotifyAll()
		return true
	}()
	if !added {
		self.log.Infof("[extender]probe attestation holds %d providers; another attests nothing\n", self.settings.MaxAttestorCount)
	}
	return added
}

// Attests as the provider no more. A probe of it in flight still reports.
func (self *ExtenderProbeAttestation) Remove(attestor *ExtenderProbeAttestor) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.entries = slices.DeleteFunc(self.entries, func(entry *extenderProbeAttestationEntry) bool {
		return entry.attestor == attestor
	})
	if len(self.entries) <= self.nextEntryIndex {
		self.nextEntryIndex = 0
	}
}

// The providers attested as, in the order added.
func (self *ExtenderProbeAttestation) Attestors() []*ExtenderProbeAttestor {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	attestors := make([]*ExtenderProbeAttestor, 0, len(self.entries))
	for _, entry := range self.entries {
		attestors = append(attestors, entry.attestor)
	}
	return attestors
}

// Candidate probes made so far.
func (self *ExtenderProbeAttestation) ProbeCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.probeCount
}

// Looks again at once for what is due: the pass that owns the samples
// measured, so the window may have changed.
func (self *ExtenderProbeAttestation) Wake() {
	self.wake.NotifyAll()
}

// Ends the loop and joins it.
func (self *ExtenderProbeAttestation) Close() {
	self.closeOnce.Do(func() {
		self.cancel()
		<-self.done
	})
}

// The loop: one candidate probe when one is due, then the whole ProbeInterval
// whatever wakes it, which is the rate limit; with nothing due, a wait until
// the next due time, an attestor or a new window wakes it, or IdleTimeout with
// no provider, WindowTimeout with no window yet.
func (self *ExtenderProbeAttestation) run() {
	if self.settings.ProbeInterval <= 0 {
		<-self.ctx.Done()
		return
	}
	after := self.settings.After
	if after == nil {
		after = time.After
	}
	for {
		// subscribe before the pick, so a wake that lands while it runs is
		// carried into the wait instead of being lost
		wake := self.wake.NotifyChannel()
		probed, nextDueTime, windowEmpty := self.attestNext()
		if probed {
			select {
			case <-self.ctx.Done():
				return
			case <-after(self.settings.ProbeInterval):
			}
			continue
		}
		// never sooner than the interval: a due time a moment away is not
		// worth a wake of its own
		wait := max(self.settings.IdleTimeout, self.settings.ProbeInterval)
		switch {
		case !nextDueTime.IsZero():
			wait = max(nextDueTime.Sub(self.settings.Now()), self.settings.ProbeInterval)
		case windowEmpty:
			// a runner over another space's directory is woken by no pass,
			// so it looks again on its own
			wait = max(self.settings.WindowTimeout, self.settings.ProbeInterval)
		}
		select {
		case <-self.ctx.Done():
			return
		case <-wake:
		case <-after(wait):
		}
	}
}

// One step: the first provider, in turn, with an extender of the window due,
// attests it -- one candidate probe, reported through the provider's reporter
// -- and the extender's next due time is set by the outcome. Returns whether
// it probed and, when it did not, the earliest time something comes due (zero
// when nothing will without a change) and whether that is for want of a
// window, with providers to attest as.
func (self *ExtenderProbeAttestation) attestNext() (bool, time.Time, bool) {
	entries, startIndex := func() ([]*extenderProbeAttestationEntry, int) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.Clone(self.entries), self.nextEntryIndex
	}()
	if len(entries) == 0 {
		return false, time.Time{}, false
	}
	window := self.window()
	if len(window) == 0 {
		return false, time.Time{}, true
	}
	windowKeys := make([]string, len(window))
	for i, candidate := range window {
		windowKeys[i] = hex.EncodeToString(candidate.PublicKey)
	}
	now := self.settings.Now()

	var pickedEntry *extenderProbeAttestationEntry
	// the entry's attestor and reporter as picked, since Add may replace the
	// reporter while the probe runs
	var pickedAttestor *ExtenderProbeAttestor
	var pickedReporter *ExtenderPingReporter
	var pickedCandidate *ExtenderCandidate
	pickedKey := ""
	var nextDueTime time.Time
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for offset := 0; offset < len(entries); offset += 1 {
			entryIndex := (startIndex + offset) % len(entries)
			entry := entries[entryIndex]
			// only the window's due times are kept, which bounds them
			for key := range entry.dueTimes {
				if !slices.Contains(windowKeys, key) {
					delete(entry.dueTimes, key)
				}
			}
			for i, key := range windowKeys {
				dueTime, ok := entry.dueTimes[key]
				if !ok || !extenderBefore(now, dueTime) {
					if pickedEntry == nil {
						pickedEntry = entry
						pickedAttestor = entry.attestor
						pickedReporter = entry.reporter
						pickedCandidate = window[i]
						pickedKey = key
						self.nextEntryIndex = (entryIndex + 1) % len(entries)
					}
					continue
				}
				if nextDueTime.IsZero() || dueTime.Before(nextDueTime) {
					nextDueTime = dueTime
				}
			}
		}
	}()
	if pickedEntry == nil {
		return false, nextDueTime, false
	}

	probeLatency := self.settings.ProbeLatency
	if probeLatency == nil {
		probeLatency = func(
			ctx context.Context,
			extenderConfig *ExtenderConfig,
			attestor *ExtenderProbeAttestor,
		) (*ExtenderLatencyProbe, error) {
			return ProbeExtenderLatency(ctx, self.connectSettings, extenderConfig, attestor)
		}
	}
	candidateProbe, err := probeExtenderCandidate(
		self.ctx,
		self.connectSettings,
		self.directory,
		pickedCandidate,
		self.settings.ProbeCountPerExtender,
		self.settings.ProbeTimeout,
		func(ctx context.Context, extenderConfig *ExtenderConfig) (*ExtenderLatencyProbe, error) {
			return probeLatency(ctx, extenderConfig, pickedAttestor)
		},
	)
	outcome := ExtenderPingUnattested
	if err != nil {
		self.log.Infof("[extender]attestation probe err = %s\n", extenderErrorText(err))
	} else {
		for _, probe := range candidateProbe.probes {
			pickedReporter.Report(ExtenderPingReportFromProbe(probe))
		}
		outcome, _ = candidateProbe.outcome()
	}
	dueTime := now.Add(self.settings.RetryTimeout)
	if outcome == ExtenderPingCosigned {
		dueTime = now.Add(self.settings.RefreshTimeout)
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		pickedEntry.dueTimes[pickedKey] = dueTime
		self.probeCount += 1
	}()
	return true, time.Time{}, false
}

// The extenders every provider attests: the WindowCount closest by the
// samples the pass measured, verified, not limited and distinct by identity,
// lowest rtt first.
func (self *ExtenderProbeAttestation) window() []*ExtenderCandidate {
	if self.directory == nil || self.settings.WindowCount <= 0 {
		return []*ExtenderCandidate{}
	}
	ipVersionSupported := self.settings.IpVersionSupported
	if ipVersionSupported == nil {
		ipVersionSupported = probeFamilySupport
	}
	candidates := []*ExtenderCandidate{}
	for _, ipVersion := range []int{4, 6} {
		if !ipVersionSupported(ipVersion) {
			continue
		}
		for _, candidate := range self.directory.VerifiedCandidates(ipVersion, self.settings.CandidateCount) {
			if candidate.Latency <= 0 || len(candidate.PublicKey) == 0 || candidate.Expired || !candidate.LimitedUntil.IsZero() {
				continue
			}
			candidates = append(candidates, candidate)
		}
	}
	slices.SortStableFunc(candidates, func(a *ExtenderCandidate, b *ExtenderCandidate) int {
		if c := cmp.Compare(a.Latency, b.Latency); c != 0 {
			return c
		}
		return a.Ip.Compare(b.Ip)
	})
	window := []*ExtenderCandidate{}
	keys := map[string]bool{}
	for _, candidate := range candidates {
		if self.settings.WindowCount <= len(window) {
			break
		}
		key := hex.EncodeToString(candidate.PublicKey)
		if keys[key] {
			continue
		}
		keys[key] = true
		window = append(window, candidate)
	}
	return window
}
