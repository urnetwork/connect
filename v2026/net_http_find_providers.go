package connect

import (
	"context"
	"crypto/sha256"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"
)

type findProvidersHttpOperationKey struct{}
type windowDiscoveryHttpKey struct{}
type contractControlHttpOperationKey struct{}
type authNetworkClientHttpOperationKey struct{}

type verifiedHttpEndpoint uint8

const (
	findProvidersHttpEndpoint verifiedHttpEndpoint = iota
	contractControlHttpEndpoint
	authNetworkClientHttpEndpoint
	registrationControlHttpEndpoint
	verifiedHttpEndpointCount
)

func (self verifiedHttpEndpoint) path() string {
	switch self {
	case contractControlHttpEndpoint, registrationControlHttpEndpoint:
		return "/connect/control"
	case authNetworkClientHttpEndpoint:
		return "/network/auth-client"
	default:
		return "/network/find-providers2"
	}
}

// A short successful response is evidence about the specific HTTP endpoint only.
// It must not change the strategy's delivery score or choose among routes.
type verifiedHttpAuthority struct {
	sourceClientId Id
	origin         string
	credentialHash [sha256.Size]byte
}

type verifiedHttpEvidence struct {
	hint      verifiedHttpHint
	extraHint verifiedHttpHint
	version   uint64
}

func (self *verifiedHttpEvidence) hints() [2]*verifiedHttpHint {
	return [2]*verifiedHttpHint{&self.hint, &self.extraHint}
}

func (self *verifiedHttpEvidence) deadline() time.Time {
	if self.extraHint.deadline.After(self.hint.deadline) {
		return self.extraHint.deadline
	}
	return self.hint.deadline
}

func (self *verifiedHttpEvidence) clearConnection(connection *clientHttpPoolConn) {
	for _, hint := range self.hints() {
		if hint.connection == connection {
			*hint = verifiedHttpHint{}
		}
	}
}

func (self *verifiedHttpEvidence) publish(hint verifiedHttpHint, multiple bool) {
	if multiple && self.hint.connection != hint.connection &&
		(self.extraHint.connection == hint.connection || self.hint.deadline.After(self.extraHint.deadline)) {
		self.extraHint = hint
		return
	}
	self.hint = hint
}

const maxVerifiedHttpAuthorityCount = 32

// Accessed under the pool lock. Evidence for a credential can expire or be
// evicted while its request is in flight, so publication checks slot identity.
func (self *clientHttpPool) verifiedHttpEvidenceWithLock(operation *verifiedHttpOperation, create bool) *verifiedHttpEvidence {
	if operation.endpoint == findProvidersHttpEndpoint {
		return &self.findProvidersEvidence
	}
	authority := verifiedHttpAuthority{sourceClientId: operation.sourceClientId, origin: operation.origin, credentialHash: operation.credentialHash}
	endpoint := operation.endpoint
	// Successful registration exercises the same signed control route.
	if endpoint == registrationControlHttpEndpoint {
		endpoint = contractControlHttpEndpoint
	}
	endpointEvidence := &self.verifiedHttpAuthorityEvidenceByEndpoint[endpoint]
	evidence := (*endpointEvidence)[authority]
	if evidence != nil || !create {
		return evidence
	}
	if (*endpointEvidence) == nil {
		(*endpointEvidence) = make(map[verifiedHttpAuthority]*verifiedHttpEvidence)
	}
	if maxVerifiedHttpAuthorityCount <= len((*endpointEvidence)) {
		var oldestAuthority verifiedHttpAuthority
		var oldestEvidence *verifiedHttpEvidence
		for candidateAuthority, candidateEvidence := range *endpointEvidence {
			if oldestEvidence == nil || candidateEvidence.deadline().Before(oldestEvidence.deadline()) {
				oldestAuthority, oldestEvidence = candidateAuthority, candidateEvidence
			}
		}
		delete((*endpointEvidence), oldestAuthority)
	}
	evidence = &verifiedHttpEvidence{}
	(*endpointEvidence)[authority] = evidence
	return evidence
}

type verifiedHttpOperation struct {
	windowDiscovery                                         bool
	strategy                                                *ClientStrategy
	endpoint                                                verifiedHttpEndpoint
	sourceClientId                                          Id
	credentialHash                                          [sha256.Size]byte
	dialer                                                  *clientDialer
	origin                                                  string
	networkGeneration, dialerGeneration, extenderGeneration uint64

	pool             *clientHttpPool
	poolVersion      uint64
	evidence         *verifiedHttpEvidence
	positiveResponse bool
	connection       *atomic.Pointer[clientHttpPoolConn]
}

type verifiedHttpHint struct {
	credentialHash                                          [sha256.Size]byte
	connection                                              *clientHttpPoolConn
	origin                                                  string
	networkGeneration, dialerGeneration, extenderGeneration uint64
	deadline                                                time.Time
}

func (self *verifiedHttpOperation) prepare(request *http.Request) bool {
	if request.Method != http.MethodPost || request.URL.Path != self.endpoint.path() ||
		request.URL.RawPath != "" || request.URL.RawQuery != "" || request.URL.ForceQuery ||
		moveDialOverrideFromContext(request.Context()) != nil ||
		(request.URL.Scheme != "https" && request.URL.Scheme != "http") ||
		request.Host != request.URL.Host || !strings.HasPrefix(request.Header.Get("Authorization"), "Bearer ") {
		return false
	}
	// These headers can opt a POST into transport retries after an ambiguous
	// write. Leave requests with either header on their ordinary strategy path.
	if _, ok := request.Header["Idempotency-Key"]; ok {
		return false
	}
	if _, ok := request.Header["X-Idempotency-Key"]; ok {
		return false
	}

	if self.windowDiscovery {
		address, err := netip.ParseAddr(request.URL.Hostname())
		authorization := request.Header.Values("Authorization")
		self.windowDiscovery = err == nil && address.Zone() == "" && request.URL.Scheme == "http" &&
			request.URL.User == nil && request.URL.Fragment == "" && request.URL.Opaque == "" &&
			len(authorization) == 1 && authorization[0] != "Bearer "
	}

	if self.endpoint != findProvidersHttpEndpoint {
		address, err := netip.ParseAddr(request.URL.Hostname())
		authorization := request.Header.Values("Authorization")
		if len(authorization) != 1 {
			return false
		}
		bearer, _ := strings.CutPrefix(authorization[0], "Bearer ")
		if err != nil || address.Zone() != "" || bearer == "" ||
			request.URL.Scheme != "http" || request.URL.User != nil ||
			request.URL.Fragment != "" || request.URL.Opaque != "" {
			return false
		}
		self.credentialHash = sha256.Sum256([]byte(bearer))
	}

	strategy := self.strategy
	strategy.mutex.Lock()
	defer strategy.mutex.Unlock()
	settings := strategy.settings
	if strategy.closed || len(strategy.dialers) != 1 || len(strategy.extenderIpSecrets) != 0 ||
		!settings.EnableNormal || settings.EnableResilient || settings.ExtenderDirectory != nil ||
		settings.AltUrl != "" || settings.ConnectSettings.ProxySettings != nil ||
		len(settings.ExtenderConfigs) != 0 || len(settings.VlessConfigs) != 0 {
		return false
	}
	for dialer := range strategy.dialers {
		if dialer.description != "normal" || dialer.httpClientFactory != nil || dialer.dialContext != nil {
			return false
		}
		self.dialer = dialer
	}
	self.origin = request.URL.Scheme + "://" + request.URL.Host
	self.networkGeneration = strategy.findProvidersNetworkGeneration
	self.dialerGeneration = strategy.dialerGeneration
	self.extenderGeneration = strategy.customExtenderGeneration
	return true
}

func (self *verifiedHttpOperation) currentWithLock() bool {
	strategy := self.strategy
	return !strategy.closed &&
		strategy.findProvidersNetworkGeneration == self.networkGeneration &&
		strategy.dialerGeneration == self.dialerGeneration &&
		strategy.customExtenderGeneration == self.extenderGeneration
}

// Validate and lease the same live pool. Retirement before this point leaves
// the normal HELLO path available. Entering Do spends the one POST attempt.
func (self *verifiedHttpOperation) acquire(ctx context.Context) *clientHttpPool {
	if ctx.Err() != nil || self.strategy.dialerDelivered(self.dialer) {
		return nil
	}

	self.strategy.mutex.Lock()
	defer self.strategy.mutex.Unlock()
	if !self.currentWithLock() {
		return nil
	}
	self.dialer.mutex.Lock()
	defer self.dialer.mutex.Unlock()
	pool := self.dialer.httpPool
	if self.dialer.retired || pool == nil {
		return nil
	}

	pool.stateLock.Lock()
	defer pool.stateLock.Unlock()
	evidence := pool.verifiedHttpEvidenceWithLock(self, false)
	if evidence == nil {
		return nil
	}
	if pool.retired {
		return nil
	}
	now := time.Now()
	for _, hint := range evidence.hints() {
		if hint.connection == nil || !pool.conns[hint.connection] ||
			hint.origin != self.origin || hint.credentialHash != self.credentialHash ||
			hint.networkGeneration != self.networkGeneration ||
			hint.dialerGeneration != self.dialerGeneration ||
			hint.extenderGeneration != self.extenderGeneration ||
			!now.Before(hint.deadline) {
			continue
		}
		*hint = verifiedHttpHint{}
		pool.activeCount++
		self.pool = pool
		self.evidence = evidence
		self.poolVersion = evidence.version
		return pool
	}
	return nil
}

// Lease the sole direct route established by prepare, after checking that
// the strategy generations are still current.
func (self *verifiedHttpOperation) acquireSoleRoute(ctx context.Context) *clientHttpPool {
	self.strategy.mutex.Lock()
	defer self.strategy.mutex.Unlock()
	if ctx.Err() != nil || !self.currentWithLock() {
		return nil
	}
	_, pool := self.dialer.acquireHttpClient()
	return pool
}

func (self *verifiedHttpOperation) begin(request *http.Request, dialer *clientDialer, pool *clientHttpPool) *http.Request {
	if dialer != self.dialer {
		return request
	}
	if self.pool != pool {
		pool.stateLock.Lock()
		self.pool = pool
		self.evidence = pool.verifiedHttpEvidenceWithLock(self, true)
		self.poolVersion = self.evidence.version
		pool.stateLock.Unlock()
	}

	// The callback belongs to this POST attempt. An earlier attempt's
	// checkout cannot change which socket this attempt proved reachable.
	connection := &atomic.Pointer[clientHttpPoolConn]{}
	self.connection = connection
	ctx := httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			conn := info.Conn
			if secure, ok := conn.(interface{ NetConn() net.Conn }); ok {
				conn = secure.NetConn()
			}
			owned, _ := conn.(*clientHttpPoolConn)
			connection.Store(owned)
		},
	})
	return request.WithContext(ctx)
}

func (self *verifiedHttpOperation) observe(result *evalResult) {
	if result.dialer != self.dialer || result.httpPool != self.pool || result.err != nil || result.response == nil {
		return
	}
	request := result.response.Request
	if result.response.StatusCode == http.StatusOK && request != nil && request.Response == nil &&
		request.Method == http.MethodPost && request.URL.Path == self.endpoint.path() &&
		request.URL.Scheme+"://"+request.URL.Host == self.origin {
		self.positiveResponse = true
	}
}

func (self *verifiedHttpOperation) finish(valid bool) {
	if self.pool == nil {
		return
	}

	self.strategy.mutex.Lock()
	defer self.strategy.mutex.Unlock()
	if !self.currentWithLock() {
		return
	}
	self.dialer.mutex.Lock()
	defer self.dialer.mutex.Unlock()
	if self.dialer.retired || self.dialer.httpPool != self.pool {
		return
	}

	self.pool.stateLock.Lock()
	defer self.pool.stateLock.Unlock()
	evidence := self.pool.verifiedHttpEvidenceWithLock(self, false)
	if self.pool.retired || evidence == nil || evidence != self.evidence {
		return
	}
	connection := self.connection.Load()
	if !valid || !self.positiveResponse || !self.pool.conns[connection] {
		if self.endpoint == registrationControlHttpEndpoint {
			return
		}
		evidence.version++
		evidence.hint = verifiedHttpHint{}
		evidence.extraHint = verifiedHttpHint{}
		return
	}

	if evidence.version != self.poolVersion {
		return
	}

	timeout := self.strategy.settings.RequestTimeout
	if idleTimeout := self.strategy.settings.ConnectSettings.IdleConnTimeout; 0 < idleTimeout {
		timeout = min(timeout, idleTimeout)
	}
	evidence.publish(verifiedHttpHint{
		connection:         connection,
		credentialHash:     self.credentialHash,
		origin:             self.origin,
		networkGeneration:  self.networkGeneration,
		dialerGeneration:   self.dialerGeneration,
		extenderGeneration: self.extenderGeneration,
		deadline:           time.Now().Add(timeout),
	}, self.endpoint == contractControlHttpEndpoint || self.endpoint == registrationControlHttpEndpoint)
}
