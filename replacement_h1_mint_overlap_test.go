package connect

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReplacementH1StartsTlsWhileProviderListingIsHeld(t *testing.T) {
	testReplacementH1WhileListingIsHeld(t, true, false, false)
}

func TestReplacementH1OrdinaryListingDoesNotPrepareTls(t *testing.T) {
	testReplacementH1WhileListingIsHeld(t, false, false, false)
}

func TestReplacementH1ClosesWhenRefreshRetiresDuringListing(t *testing.T) {
	testReplacementH1WhileListingIsHeld(t, true, true, false)
}

func TestReplacementH1StaleRefreshDoesNotPrepareTls(t *testing.T) {
	testReplacementH1WhileListingIsHeld(t, true, false, true)
}

func testReplacementH1WhileListingIsHeld(t *testing.T, refresh, retire, stale bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listingEntered := make(chan struct{})
	var listingOnce sync.Once
	var platformRequests atomic.Int64
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !refresh && r.Method == http.MethodGet && r.URL.Path == "/hello" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/network/find-providers2" {
			t.Errorf("unexpected request during listing: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var query FindProviders2Args
		if err := json.NewDecoder(r.Body).Decode(&query); err != nil {
			t.Errorf("decode provider lookup: %v", err)
			return
		}
		listingOnce.Do(func() { close(listingEntered) })
		<-r.Context().Done()
	}))
	defer apiServer.Close()
	socketClosed := make(chan struct{})
	var closeOnce sync.Once
	platform := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		platformRequests.Add(1)
		http.NotFound(w, r)
	}))
	platform.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closeOnce.Do(func() { close(socketClosed) })
		}
	}
	platform.StartTLS()
	defer platform.Close()
	tlsVerified := make(chan struct{})
	var verifyOnce sync.Once
	tlsConfig := platform.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tlsConfig.VerifyConnection = func(tls.ConnectionState) error {
		verifyOnce.Do(func() { close(tlsVerified) })
		return nil
	}
	strategy, _ := newDeliveryTestStrategy(t, tlsConfig)
	api := NewBringYourApi(ctx, strategy, apiServer.URL)
	defer api.Close()
	api.SetByJwt(rand.Text())
	sourceId := NewId()
	generator := &ApiMultiClientGenerator{
		ctx: ctx, api: api, sourceClientId: &sourceId, clientStrategy: strategy,
		specs:                 []*ProviderSpec{{}},
		platformUrl:           "wss://" + strings.TrimPrefix(platform.URL, "https://"),
		platformTransportMode: TransportModeH1,
		settings:              DefaultApiMultiClientGeneratorSettings(),
	}
	generator.identityState = newWindowIdentityState(ctx, nil)
	window := outcomeTestWindow(ctx, newRecordingLogger())
	window.generator = generator
	window.clientChannelArgs = make(chan *multiClientChannelArgs)
	window.windowSizeLimit = 1
	window.settings.WindowGeneratorTimeout = 2 * time.Second
	sourceCtx, cancelSource := context.WithCancel(ctx)
	defer cancelSource()
	if refresh {
		update := &multiClientChannelUpdate{parentCtx: sourceCtx}
		update.discoveryAttemptStamp.Store(1)
		owner := &tcpSynRetry{update: update, references: 1}
		if !stale {
			update.synRetry = owner
			owner.references++
		}
		victim := &multiClientChannel{}
		victim.serviceRefreshReservation.Store(owner)
		window.serviceRefreshOwner, window.serviceRefreshVictim, window.serviceRefreshStamp = owner, victim, 1
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		window.randomEnumerateClientArgs()
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-listingEntered:
	case <-done:
		t.Fatal("enumerator exited before calling the listing")
	case <-time.After(time.Second):
		t.Fatal("enumerator did not start the provider lookup")
	}
	select {
	case <-tlsVerified:
		if !refresh || stale {
			t.Fatal("UNQUALIFIED_LISTING_STARTED_REPLACEMENT_TLS")
		}
		if requests := platformRequests.Load(); requests != 0 {
			t.Fatalf("platform received %d HTTP requests while the provider lookup was held", requests)
		}
	case <-time.After(500 * time.Millisecond):
		if refresh && !stale {
			t.Fatal("HELD_PROVIDER_LISTING_BLOCKS_REPLACEMENT_TLS")
		}
		return
	}
	if retire {
		window.finishServiceRefresh(window.serviceRefreshSnapshot().owner)
		if sourceCtx.Err() != nil {
			t.Fatal("the refresh's source should outlive pass retirement")
		}
	} else {
		cancelSource()
	}
	select {
	case <-socketClosed:
	case <-time.After(time.Second):
		t.Fatal("FINISHED_REFRESH_LEFT_PREPARED_TLS_SOCKET_OPEN")
	}
}

func TestReplacementH1StartsTlsWhileIdentityMintIsHeld(t *testing.T) {
	testReplacementH1DuringMint(t, false)
}

func TestReplacementH1ReplacesExpiredListingSocketDuringMint(t *testing.T) {
	testReplacementH1DuringMint(t, true)
}

func testReplacementH1DuringMint(t *testing.T, expireEarly bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	mintEntered := make(chan struct{})
	releaseMint := make(chan struct{})
	var mintOnce sync.Once
	var mints, upgrades atomic.Int64
	credential := rand.Text()
	sourceId, childId := NewId(), NewId()
	childJwt := generatorCredentialTestJwt(t, childId)
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/network/auth-client" ||
			r.Header.Get("Authorization") != "Bearer "+credential {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		var query AuthNetworkClientArgs
		if err := json.NewDecoder(r.Body).Decode(&query); err != nil || query.SourceClientId == nil || *query.SourceClientId != sourceId {
			http.Error(w, "unexpected mint source", http.StatusBadRequest)
			return
		}
		mints.Add(1)
		mintOnce.Do(func() { close(mintEntered) })
		select {
		case <-releaseMint:
			_ = json.NewEncoder(w).Encode(AuthNetworkClientResult{ByClientJwt: childJwt})
		case <-r.Context().Done():
		}
	}))
	defer apiServer.Close()

	platform := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrades.Add(1)
		http.Error(w, "upgrade reached platform", http.StatusBadRequest)
	}))
	defer platform.Close()
	tlsVerified := make(chan struct{}, 2)
	tlsConfig := platform.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tlsConfig.VerifyConnection = func(tls.ConnectionState) error {
		select {
		case tlsVerified <- struct{}{}:
		default:
		}
		return nil
	}
	strategy, _ := newDeliveryTestStrategy(t, tlsConfig)
	api := NewBringYourApi(ctx, strategy, apiServer.URL)
	defer api.Close()
	api.SetByJwt(credential)
	generator := &ApiMultiClientGenerator{
		ctx: ctx, api: api, sourceClientId: &sourceId, clientStrategy: strategy,
		platformUrl:           "wss://" + strings.TrimPrefix(platform.URL, "https://"),
		platformTransportMode: TransportModeH1,
		settings:              DefaultApiMultiClientGeneratorSettings(),
	}

	var preparation any = true
	if expireEarly {
		earlyCtx, cancelEarly := context.WithCancel(ctx)
		defer cancelEarly()
		early, version := generator.prepareReplacementH1ForMint(earlyCtx)
		if early == nil {
			t.Fatal("the early attempt did not start")
		}
		select {
		case <-tlsVerified:
		case <-time.After(time.Second):
			t.Fatal("the early socket did not complete verification")
		}
		select {
		case <-early.done:
		case <-time.After(time.Second):
			t.Fatal("the early attempt did not settle")
		}
		cancelEarly()
		early.closeAndWait()
		strategy.mutex.Lock()
		// Model a cold-dial slot becoming available before mint.
		strategy.nextConnectTime = time.Time{}
		strategy.mutex.Unlock()
		preparation = replacementH1MintPreparation{socket: early, policyVersion: version}
	}
	budget, cancelBudget := context.WithTimeout(ctx, 3*time.Second)
	defer cancelBudget()
	done := make(chan error, 1)
	go func() {
		_, err := generator.NewClientArgsContext(context.WithValue(budget, replacementH1PreparationKey{}, preparation))
		done <- err
	}()
	select {
	case <-mintEntered:
	case <-budget.Done():
		cancelBudget()
		<-done
		t.Fatal("identity mint did not enter the held handler")
	}
	select {
	case <-tlsVerified:
		if upgrades.Load() != 0 {
			t.Fatal("platform received an HTTP upgrade before a credential was minted")
		}
	case <-budget.Done():
		cancelBudget()
		<-done
		if upgrades.Load() != 0 || mints.Load() != 1 {
			t.Fatalf("unexpected request counts: upgrades=%d mints=%d", upgrades.Load(), mints.Load())
		}
		t.Fatal("HELD_IDENTITY_MINT_BLOCKS_H1_TLS_START")
	}
	close(releaseMint)
	if err := <-done; err != nil || mints.Load() != 1 {
		t.Fatalf("mint failed: err=%v mints=%d", err, mints.Load())
	}
}

func TestReplacementH1MintInheritsTheListingSocket(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listingEntered := make(chan struct{})
	releaseListing := make(chan struct{})
	mintEntered, releaseMint := make(chan struct{}, 1), make(chan struct{})
	sourceId, childId, providerId := NewId(), NewId(), NewId()
	childJwt := generatorCredentialTestJwt(t, childId)
	var mints atomic.Int64
	var listingOnce sync.Once
	var platformRequests atomic.Int64
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/network/auth-client" {
			var query AuthNetworkClientArgs
			if err := json.NewDecoder(r.Body).Decode(&query); err != nil || query.SourceClientId == nil || *query.SourceClientId != sourceId {
				t.Error("mint used the wrong source")
				return
			}
			mints.Add(1)
			select {
			case mintEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseMint:
				_ = json.NewEncoder(w).Encode(AuthNetworkClientResult{ByClientJwt: childJwt})
			case <-r.Context().Done():
			}
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/network/find-providers2" {
			t.Errorf("unexpected request during listing: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var query FindProviders2Args
		if err := json.NewDecoder(r.Body).Decode(&query); err != nil {
			t.Errorf("decode provider lookup: %v", err)
			return
		}
		listingOnce.Do(func() { close(listingEntered) })
		select {
		case <-releaseListing:
			_ = json.NewEncoder(w).Encode(FindProviders2Result{Select: query.Select, Providers: []*FindProvidersProvider{
				{ClientId: providerId, IpFamily: IpFamilyV4Only, Capabilities: &capabilityClassB},
			}})
		case <-r.Context().Done():
		}
	}))
	defer apiServer.Close()
	firstSocket := make(chan string, 1)
	upgraded := make(chan string, 1)
	var socketCount atomic.Int64
	platform := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		platformRequests.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+childJwt {
			http.Error(w, "unexpected platform request", http.StatusUnauthorized)
			return
		}
		conn, err := AcceptFramedUpgrade(w, r, H1FramerProtocol, time.Second)
		if err != nil {
			t.Errorf("accept minted H1 upgrade: %v", err)
			return
		}
		defer conn.Close()
		upgraded <- r.RemoteAddr
		<-ctx.Done()
	}))
	platform.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateNew && socketCount.Add(1) == 1 {
			firstSocket <- conn.RemoteAddr().String()
		}
	}
	platform.StartTLS()
	defer platform.Close()
	tlsVerified := make(chan struct{})
	var verifyOnce sync.Once
	tlsConfig := platform.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tlsConfig.VerifyConnection = func(tls.ConnectionState) error {
		verifyOnce.Do(func() { close(tlsVerified) })
		return nil
	}
	strategy, _ := newDeliveryTestStrategy(t, tlsConfig)
	api := NewBringYourApi(ctx, strategy, apiServer.URL)
	defer api.Close()
	api.SetByJwt(rand.Text())
	generator := &ApiMultiClientGenerator{
		ctx: ctx, api: api, sourceClientId: &sourceId, clientStrategy: strategy,
		specs:                 []*ProviderSpec{{}},
		platformUrl:           "wss://" + strings.TrimPrefix(platform.URL, "https://"),
		platformTransportMode: TransportModeH1,
		settings:              DefaultApiMultiClientGeneratorSettings(),
	}
	generator.identityState = newWindowIdentityState(ctx, nil)
	window := outcomeTestWindow(ctx, newRecordingLogger())
	window.generator = generator
	window.clientChannelArgs = make(chan *multiClientChannelArgs)
	window.windowSizeLimit = 1
	window.settings.WindowGeneratorTimeout = 2 * time.Second
	sourceCtx, cancelSource := context.WithCancel(ctx)
	defer cancelSource()
	update := &multiClientChannelUpdate{parentCtx: sourceCtx}
	update.discoveryAttemptStamp.Store(1)
	owner := &tcpSynRetry{update: update, references: 1}
	update.synRetry = owner
	owner.references++
	victim := &multiClientChannel{}
	victim.serviceRefreshReservation.Store(owner)
	window.serviceRefreshOwner, window.serviceRefreshVictim, window.serviceRefreshStamp = owner, victim, 1

	done := make(chan struct{})
	go func() {
		defer close(done)
		window.randomEnumerateClientArgs()
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-listingEntered:
	case <-done:
		t.Fatal("enumerator exited before calling the listing")
	case <-time.After(time.Second):
		t.Fatal("enumerator did not start the provider lookup")
	}
	select {
	case <-tlsVerified:
		if requests := platformRequests.Load(); requests != 0 {
			t.Fatalf("platform received %d HTTP requests while the provider lookup was held", requests)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("HELD_PROVIDER_LISTING_BLOCKS_REPLACEMENT_TLS")
	}
	earlyAddress := <-firstSocket
	close(releaseListing)
	select {
	case <-mintEntered:
		if platformRequests.Load() != 0 || socketCount.Load() != 1 {
			t.Fatal("the held mint did not preserve a single idle TLS socket")
		}
	case <-time.After(time.Second):
		t.Fatal("the eligible listing did not start a mint")
	}
	close(releaseMint)
	select {
	case args := <-window.clientChannelArgs:
		if args == nil || args.ClientId != childId || args.Destination.Tail() != providerId || args.h1Preparation == nil {
			t.Fatal("eligible lookup did not hand the prepared socket to its minted child")
		}
		preparation := args.h1Preparation
		defer preparation.cancelIfUnowned()
		select {
		case <-preparation.done:
		case <-time.After(time.Second):
			t.Fatal("the handed off preparation did not complete")
		}
		preparation.stateLock.Lock()
		socket := preparation.conn
		preparation.stateLock.Unlock()
		if socket == nil || socket.LocalAddr().String() != earlyAddress || socketCount.Load() != 1 || mints.Load() != 1 || platformRequests.Load() != 0 {
			t.Fatal("minted args did not carry the exact idle socket opened during listing")
		}
		settings := generator.newPlatformTransportSettings()
		settings.h1Preparation = preparation
		settings.H1Upgrade = testingH1UpgradeWithoutProbe()
		transport := NewPlatformTransportWithTargetMode(ctx, strategy, NewRouteManager(ctx, "replacement-listing"), generator.platformUrl, args.ClientAuth, TransportModeH1, settings)
		defer func() { cancel(); transport.Close() }()
		select {
		case used := <-upgraded:
			if used != earlyAddress || socketCount.Load() != 1 || platformRequests.Load() != 1 {
				t.Fatalf("authenticated upgrade used socket %s, expected %s", used, earlyAddress)
			}
		case <-time.After(time.Second):
			t.Fatal("minted child did not send an authenticated H1 upgrade")
		}

	case <-time.After(time.Second):
		t.Fatal("real listing and mint did not hand off client args")
	}
}
