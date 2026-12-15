package connect

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReplacementH1PreparationTransfersExactlyOneTlsConnection(t *testing.T) {
	var requests atomic.Int64
	platform := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer platform.Close()
	tlsConfig := platform.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	strategy, dialer := newDeliveryTestStrategy(t, tlsConfig)
	address := strings.TrimPrefix(platform.URL, "https://")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	settings := DefaultPlatformTransportSettings()
	budget := NewPlatformTransportBudget(settings.H1MemoryReservationByteCount()*2, 2)
	settings.PlatformTransportBudget = budget
	preparation := strategy.prepareReplacementH1(ctx, "wss://"+address, settings)
	if preparation == nil {
		t.Fatal("literal sole direct route was ineligible")
	}
	conn, reservation := preparation.take(ctx, dialer, address)
	if conn == nil || reservation == nil {
		t.Fatal("TLS connection was not prepared")
	}
	defer reservation.Release()
	defer conn.Close()
	if stats := budget.Stats(); stats.UsedTransportCount != 1 || stats.PendingH1Count != 0 {
		t.Fatalf("adoption did not retain exactly one active H1 claim: %+v", stats)
	}
	if requests.Load() != 0 {
		t.Fatal("preparation wrote an HTTP request")
	}
	if other, _ := preparation.take(ctx, dialer, address); other != nil {
		other.Close()
		t.Fatal("TLS connection transferred twice")
	}
	if other := strategy.prepareReplacementH1(ctx, "wss://"+address, settings); other != nil {
		other.cancel()
		t.Fatal("preparation started when the H1 budget was full")
	}
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", address); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent || requests.Load() != 1 {
		t.Fatalf("unexpected adopted-connection outcome: status=%d requests=%d", response.StatusCode, requests.Load())
	}
}

func TestReplacementH1UpgradeUsesPreparedSocket(t *testing.T) {
	testReplacementH1UpgradeUsesPreparedSocket(t, false)
}

func TestReplacementH1UpgradeAdoptsWhileTlsIsInFlight(t *testing.T) {
	testReplacementH1UpgradeUsesPreparedSocket(t, true)
}

func testReplacementH1UpgradeUsesPreparedSocket(t *testing.T, holdTls bool) {
	t.Helper()
	resetH1UpgradeTestState(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	clientId := NewId()
	credential := generatorCredentialTestJwt(t, clientId)
	upgraded := make(chan string, 1)
	platform := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+credential {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := AcceptFramedUpgrade(w, r, H1FramerProtocol, time.Second)
		if err != nil {
			t.Errorf("accept prepared upgrade: %v", err)
			return
		}
		defer conn.Close()
		upgraded <- r.RemoteAddr
		<-ctx.Done()
	}))
	hello := make(chan string, 1)
	releaseTls := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseTls) }) }
	var observeOnce sync.Once
	if holdTls {
		platform.TLS = &tls.Config{
			GetConfigForClient: func(helloInfo *tls.ClientHelloInfo) (*tls.Config, error) {
				observeOnce.Do(func() { hello <- helloInfo.Conn.RemoteAddr().String() })
				select {
				case <-releaseTls:
					return nil, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
		}
	}
	platform.StartTLS()
	defer platform.Close()
	defer release()
	tlsConfig := platform.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	strategy, _ := newDeliveryTestStrategy(t, tlsConfig)
	address := "wss://" + strings.TrimPrefix(platform.URL, "https://")
	settings := DefaultPlatformTransportSettings()
	settings.H1MaxMessageByteCount = 4096
	settings.PlatformTransportBudget = NewPlatformTransportBudget(settings.H1MemoryReservationByteCount()*2, 2)
	preparation := strategy.prepareReplacementH1(ctx, address, settings)
	if preparation == nil {
		t.Fatal("replacement TLS route was not prepared")
	}
	var socketAddress string
	if holdTls {
		select {
		case socketAddress = <-hello:
		case <-ctx.Done():
			t.Fatal("the prepared TLS attempt did not reach the platform")
		}
	} else {
		select {
		case <-preparation.done:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		preparation.stateLock.Lock()
		socket := preparation.conn
		preparation.stateLock.Unlock()
		if socket == nil {
			t.Fatal("TLS preparation failed")
		}
		socketAddress = socket.LocalAddr().String()
	}
	settings.h1Preparation = preparation
	auth := &ClientAuth{ByJwt: credential, InstanceId: NewId()}
	transport := NewPlatformTransportWithTargetMode(ctx, strategy, NewRouteManager(ctx, "replacement-h1"), address, auth, TransportModeH1, settings)
	defer func() {
		cancel()
		transport.Close()
	}()
	if holdTls {
		select {
		case <-preparation.done:
			t.Fatal("construction waited for the TLS handshake")
		default:
		}
		release()
	}
	select {
	case remote := <-upgraded:
		if remote != socketAddress {
			t.Fatalf("platform upgrade used socket %s, wanted %s", remote, socketAddress)
		}
	case <-ctx.Done():
		t.Fatal("authenticated upgrade did not reach the platform")
	}
	if stats := settings.PlatformTransportBudget.Stats(); stats.UsedTransportCount != 1 || stats.PendingH1Count != 0 {
		t.Fatalf("adopted socket changed the H1 claim count: %+v", stats)
	}
}

func TestReplacementH1PreparationReleasesOnNetworkChange(t *testing.T) {
	platform := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("preparation sent an HTTP request")
	}))
	defer platform.Close()
	tlsConfig := platform.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	strategy, dialer := newDeliveryTestStrategy(t, tlsConfig)
	address := strings.TrimPrefix(platform.URL, "https://")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	settings := DefaultPlatformTransportSettings()
	budget := NewPlatformTransportBudget(settings.H1MemoryReservationByteCount()*2, 2)
	settings.PlatformTransportBudget = budget
	preparation := strategy.prepareReplacementH1(ctx, "wss://"+address, settings)
	if preparation == nil {
		t.Fatal("replacement TLS route was not prepared")
	}
	select {
	case <-preparation.done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if stats := budget.Stats(); stats.UsedTransportCount != 1 {
		t.Fatalf("expected one prepared claim before network change: %+v", stats)
	}
	NetworkChanged()
	for {
		notify := budget.CapacityNotify()
		if stats := budget.Stats(); stats.UsedTransportCount == 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("prepared H1 budget remained held after a network change")
		case <-notify:
		}
	}
	if conn, _ := preparation.take(ctx, dialer, address); conn != nil {
		conn.Close()
		t.Fatal("old connection was reusable after a network change")
	}
}

func TestReplacementH1PreparationLeavesTheLastOrdinarySlotAvailable(t *testing.T) {
	platform := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer platform.Close()
	tlsConfig := platform.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	strategy, _ := newDeliveryTestStrategy(t, tlsConfig)
	address := strings.TrimPrefix(platform.URL, "https://")
	settings := DefaultPlatformTransportSettings()
	byteCount := settings.H1MemoryReservationByteCount()
	settings.PlatformTransportBudget = NewPlatformTransportBudget(byteCount, 1)
	preparation := strategy.prepareReplacementH1(t.Context(), "wss://"+address, settings)
	if preparation != nil {
		preparation.closeAndWait()
		t.Fatal("PREPARATION_TAKES_LAST_ORDINARY_H1_SLOT")
	}
	claim := settings.PlatformTransportBudget.register(platformTransportBudgetH1, byteCount, true)
	defer claim.Release()
	if !claim.TryAcquire() {
		t.Fatal("ordinary H1 could not take the slot")
	}
}

func TestReplacementH1AdoptsBeforeDialWorkerStarts(t *testing.T) {
	platform := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("prepared socket sent an HTTP request")
	}))
	defer platform.Close()
	strategy, dialer := newDeliveryTestStrategy(t, platform.Client().Transport.(*http.Transport).TLSClientConfig.Clone())
	settings := DefaultPlatformTransportSettings()
	byteCount := settings.H1MemoryReservationByteCount()
	budget := NewPlatformTransportBudget(2*byteCount, 2)
	settings.PlatformTransportBudget = budget
	reservation := budget.register(platformTransportBudgetH1, byteCount, true)
	if !reservation.tryAcquire(true) {
		t.Fatal("could not reserve preparation capacity")
	}
	defer reservation.Release()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	address := strings.TrimPrefix(platform.URL, "https://")
	preparation := &replacementH1Preparation{
		strategy: strategy, dialer: dialer, address: address, ctx: ctx, cancel: cancel,
		networkGeneration: strategy.findProvidersNetworkGeneration,
		dialerGeneration:  strategy.dialerGeneration, pathGeneration: networkPathGeneration.Load(),
		budget: budget, byteCount: byteCount, reservation: reservation, done: make(chan struct{}),
	}

	// Hold the worker at its launch boundary until the constructed transport
	// claims the preparation. Worker scheduling must not force a cold dial.
	adopted, adoptedReservation := preparation.transfer(ctx, strategy, settings)
	if adopted != preparation {
		t.Fatal("transport discarded its current preparation before the dial worker ran")
	}
	if adoptedReservation != reservation || preparation.reservation != nil {
		t.Fatal("transport did not take exclusive ownership of the existing reservation")
	}
	if stats := budget.Stats(); stats.UsedTransportCount != 1 {
		t.Fatalf("handoff changed the active transport count: %+v", stats)
	}
	go preparation.run()
	defer preparation.closeAndWait()
	conn, _ := adopted.take(ctx, dialer, address)
	if conn == nil {
		t.Fatal("adopted preparation did not deliver its TLS connection")
	}
	conn.Close()
}

// The make-before-break preparation's tls dial is a dial's handshake: it holds
// an h1 dial's memory in the owner's dial ledger while it dials, and gives it
// back when the dial ends. A preparation the ledger cannot hold is not made,
// and leaves the carrier budget as it was. Before, the preparation dialed
// before any reservation, outside the ledger.
func TestReplacementH1PreparationHoldsItsTlsDialInTheDialLedger(t *testing.T) {
	// a platform that takes the tcp connection and never answers the tls
	// handshake, so the dial stays in flight until it is canceled
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var acceptedLock sync.Mutex
	accepted := []net.Conn{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			acceptedLock.Lock()
			accepted = append(accepted, conn)
			acceptedLock.Unlock()
		}
	}()
	defer func() {
		acceptedLock.Lock()
		defer acceptedLock.Unlock()
		for _, conn := range accepted {
			conn.Close()
		}
	}()
	strategy, _ := newDeliveryTestStrategy(t, &tls.Config{ServerName: "platform.example"})
	address := listener.Addr().String()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	settings := DefaultPlatformTransportSettings()
	carriers := NewPlatformTransportBudget(settings.H1MemoryReservationByteCount()*2, 2)
	settings.PlatformTransportBudget = carriers
	ledger := NewTransferMemoryBudget(1024 * 1024)
	settings.DialMemoryBudget = ledger
	preparation := strategy.prepareReplacementH1(ctx, "wss://"+address, settings)
	if preparation == nil {
		t.Fatal("the literal sole direct route was not prepared")
	}
	if got := ledger.UsedByteCount(); got != settings.H1DialMemoryByteCount {
		preparation.closeAndWait()
		t.Fatalf("the preparation's tls dial holds %d in the dial ledger, want an h1 dial's %d", got, settings.H1DialMemoryByteCount)
	}
	preparation.closeAndWait()
	if got := ledger.UsedByteCount(); got != 0 {
		t.Fatalf("the ledger holds %d after the preparation's dial ended", got)
	}

	// a full ledger: no preparation, and the carrier budget untouched
	if !ledger.TryReserve(ledger.TotalByteCount()) {
		t.Fatal("could not fill the ledger")
	}
	if other := strategy.prepareReplacementH1(ctx, "wss://"+address, settings); other != nil {
		other.closeAndWait()
		t.Fatal("a preparation was made with the dial ledger full")
	}
	if stats := carriers.Stats(); stats.UsedTransportCount != 0 || stats.PendingH1Count != 0 {
		t.Fatalf("a preparation refused by the ledger left a carrier claim: %+v", stats)
	}
}
