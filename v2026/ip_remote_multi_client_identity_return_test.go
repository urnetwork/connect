// A window that comes back to its exit, after a restart of the app or of a
// hosted proxy or because a hosted proxy dials the exit again, loads pages
// right away again. A window's real client, its exit's client and the
// platform's record of both run in a synctest bubble over an in-memory link;
// no public API request is allowed.
package connect

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// One-way delay between a window's client and its exit: a 60 ms round trip.
const returningClientOneWay = 30 * time.Millisecond

// How long a page may take: a few round trips.
const returningClientPageTimeout = 2 * time.Second

// Records every line at every level.
type returningClientLogger struct {
	stateLock sync.Mutex
	lines     strings.Builder
}

func (self *returningClientLogger) add(line string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lines.WriteString(line + "\n")
}

func (self *returningClientLogger) text() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.lines.String()
}

func (self *returningClientLogger) Info(args ...any) { self.add(fmt.Sprint(args...)) }
func (self *returningClientLogger) Infof(format string, args ...any) {
	self.add(fmt.Sprintf(format, args...))
}
func (self *returningClientLogger) Warningf(format string, args ...any) {
	self.add(fmt.Sprintf(format, args...))
}
func (self *returningClientLogger) Errorf(format string, args ...any) {
	self.add(fmt.Sprintf(format, args...))
}
func (self *returningClientLogger) V(int32) Verbose { return self }
func (self *returningClientLogger) Enabled() bool   { return true }

// An app's store: its file leaves out the clients' provide secret keys (sdk
// window_identity_store.go).
type appIdentityStore struct{ fakeIdentityStore }

func (self *appIdentityStore) StoreWindowClientIdentities(identities []*WindowClientIdentity) {
	stored := []*WindowClientIdentity{}
	for _, identity := range identities {
		withoutKeys := *identity
		withoutKeys.ProvideSecretKeys = nil
		stored = append(stored, &withoutKeys)
	}
	self.fakeIdentityStore.StoreWindowClientIdentities(stored)
}

// One exit, the platform's record of each client's keys, and the link between
// the exit and whichever window client is attached.
type returningClientFixture struct {
	t      *testing.T
	ctx    context.Context
	cancel context.CancelFunc
	log    *returningClientLogger
	// as an app's window has it by default; a hosted proxy's has it off
	postQuantumEncryption bool
	exitId                Id
	exit                  *Client
	// ends the exit's link, before the exit when its program is killed
	exitCancel context.CancelFunc
	exitIn     chan []byte
	received   chan string
	workers    sync.WaitGroup

	stateLock sync.Mutex
	// each client's keys as the platform last took them, the exit's too
	provideSecretKeys map[Id]map[protocol.ProvideMode][]byte
	publicKeys        map[Id][]byte
	// the clients the platform was asked to remove, in order
	removed []Id
	// how many contracts each side was given
	clientContractCount, exitContractCount int
	// where the exit's frames go
	clientIn chan []byte
	// where those to a client beside that one go
	besideIn map[Id]chan []byte
	// how often a client gave each of its contracts back
	closedContracts map[Id]int
	// what no frame of a client may say in the clear
	sealed string
	// the clients that gave a message up, which ends a window's client, and a
	// wake for each time one is added
	failed     map[*Client]bool
	failedWake chan struct{}
	// takes a frame of the exit off its link, to be delivered late or never
	holdFromExit func(frame []byte) bool
}

func newReturningClientFixture(t *testing.T, postQuantumEncryption bool) *returningClientFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	self := &returningClientFixture{
		t:                     t,
		ctx:                   ctx,
		cancel:                cancel,
		log:                   &returningClientLogger{},
		postQuantumEncryption: postQuantumEncryption,
		exitIn:                make(chan []byte),
		received:              make(chan string, 1024),
		provideSecretKeys:     map[Id]map[protocol.ProvideMode][]byte{},
		publicKeys:            map[Id][]byte{},
		closedContracts:       map[Id]int{},
		besideIn:              map[Id]chan []byte{},
		failed:                map[*Client]bool{},
		failedWake:            make(chan struct{}, 1),
	}
	self.exitId = NewId()
	self.startExit(nil)
	return self
}

// Starts the exit's program and joins it to its link. A program started again
// has the keys and the certificate the one before it stored.
func (self *returningClientFixture) startExit(before *Client) {
	settings := self.clientSettings()
	if before != nil {
		settings.ClientKeySeed = before.ClientKeyManager().Seed()
		settings.EncryptionSettings.ProvideTlsCertificatePem = before.encryptionSessionManager.ProvideTlsCertificatePem()
		settings.EncryptionSettings.ProvideTlsPrivateKeyPem = before.encryptionSessionManager.ProvideTlsPrivateKeyPem()
	}
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	settings.EncryptionSettings.NewPeerClientPublicKeyFetcher = func(peerId Id) func(context.Context) ([]byte, error) {
		return func(context.Context) ([]byte, error) { return self.publicKey(peerId), nil }
	}
	exit := NewClient(self.ctx, self.exitId, &returningClientExitOob{fixture: self, exitId: self.exitId}, settings)
	if before != nil {
		exit.ContractManager().LoadProvideSecretKeys(before.ContractManager().GetProvideSecretKeys())
	}
	exit.ContractManager().SetProvideModes(map[protocol.ProvideMode]bool{
		protocol.ProvideMode_Network: true,
		protocol.ProvideMode_Public:  true,
	})
	self.stateLock.Lock()
	self.provideSecretKeys[self.exitId] = exit.ContractManager().GetProvideSecretKeys()
	self.publicKeys[self.exitId] = exit.ClientKeyManager().PublicKey()
	self.stateLock.Unlock()
	linkCtx, linkCancel := context.WithCancel(self.ctx)
	self.exit, self.exitCancel = exit, linkCancel
	exitIn, exitOut := make(chan []byte), make(chan []byte)
	exit.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{exitOut})
	exit.RouteManager().UpdateTransport(NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{exitIn})
	blackholeControlId(self.ctx, exit.RouteManager())
	exit.AddReceiveCallback(func(source TransferPath, frames []*protocol.Frame, peer Peer) {
		self.answer(exit, source, frames, peer)
	})
	delayed := make(chan []byte)
	self.workers.Add(3)
	go func() {
		defer self.workers.Done()
		for {
			select {
			case <-linkCtx.Done():
				return
			case frame := <-self.exitIn:
				self.requireSealed(frame)
				select {
				case <-linkCtx.Done():
					MessagePoolReturn(frame)
					return
				case exitIn <- frame:
				}
			}
		}
	}()
	go func() {
		defer self.workers.Done()
		runFreshRouteDelayLine(linkCtx, returningClientOneWay, exitOut, delayed)
	}()
	go func() {
		defer self.workers.Done()
		for {
			select {
			case <-linkCtx.Done():
				return
			case frame := <-delayed:
				self.stateLock.Lock()
				clientIn, hold := self.clientIn, self.holdFromExit
				if besideIn := self.besideIn[destinationOfFrame(frame)]; besideIn != nil {
					clientIn = besideIn
				}
				self.stateLock.Unlock()
				if hold != nil && hold(frame) {
					continue
				}
				select {
				case clientIn <- frame:
				case <-time.After(returningClientOneWay):
					// nobody is there
					MessagePoolReturn(frame)
				}
			}
		}
	}()
}

// Kills the exit's program and starts it again. It has no time to tell anybody,
// and what is sent to it in the meantime is lost.
func (self *returningClientFixture) restartExit(away time.Duration) {
	self.t.Helper()
	exit := self.exit
	self.exitCancel()
	if err := exit.CloseAndWait(self.ctx); err != nil {
		self.t.Fatal(err)
	}
	back := time.After(away)
	for {
		select {
		case frame := <-self.exitIn:
			self.requireSealed(frame)
			MessagePoolReturn(frame)
		case <-back:
			self.startExit(exit)
			return
		}
	}
}

// Both ends need a contract for everything they send, as in production. The
// default settings ask for contracts only from a date on that the bubble's
// clock, which starts in the year 2000, is years before.
func (self *returningClientFixture) clientSettings() *ClientSettings {
	settings := closeWaitClientSettings()
	settings.ContractManagerSettings = DefaultContractManagerSettingsNoNetworkEvents()
	settings.Log = self.log
	return settings
}

// The settings of a window's client, as newMultiClientChannel makes them.
func (self *returningClientFixture) windowClientSettings() *ClientSettings {
	settings := self.clientSettings()
	if self.postQuantumEncryption {
		settings.EncryptionSettings.Mode = EncryptionModeRequired
		settings.EncryptionSettings.EncryptionControlUseCompanion = false
		settings.EncryptionSettings.NewPeerClientPublicKeyFetcher = func(Id) func(context.Context) ([]byte, error) {
			return func(context.Context) ([]byte, error) { return self.publicKey(self.exitId), nil }
		}
	}
	return settings
}

// The exit's answer to each page a client asks for, in the session it was
// asked in, as a provider answers.
func (self *returningClientFixture) answer(exit *Client, source TransferPath, frames []*protocol.Frame, peer Peer) {
	for _, frame := range frames {
		message, err := FromFrame(frame)
		if err != nil {
			continue
		}
		page, ok := message.(*protocol.SimpleMessage)
		if !ok {
			continue
		}
		self.workers.Add(1)
		go func() {
			defer self.workers.Done()
			answer := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: page.Content})
			if !exit.SendWithTimeout(answer, source.SourceId, func(error) {}, time.Minute, providerReplyTransferKey(peer.TransferKey, peer.ProvideMode)) {
				MessagePoolReturn(answer.MessageBytes)
			}
		}()
	}
}

func (self *returningClientFixture) publicKey(clientId Id) []byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.publicKeys[clientId]
}

// The contract the platform gives `sourceId` for `createContract`, signed with
// the destination's key. nil when it knows no such key.
func (self *returningClientFixture) contract(sourceId Id, createContract *protocol.CreateContract) *protocol.Frame {
	destinationId, err := IdFromBytes(createContract.DestinationId)
	if err != nil {
		return nil
	}
	provideMode := protocol.ProvideMode_Public
	if createContract.Companion {
		provideMode = protocol.ProvideMode_Stream
	}
	self.stateLock.Lock()
	secretKey, publicKey := self.provideSecretKeys[destinationId][provideMode], self.publicKeys[destinationId]
	self.stateLock.Unlock()
	if len(secretKey) == 0 {
		return nil
	}
	storedContractBytes, err := ProtoMarshal(&protocol.StoredContract{
		ContractId:                 NewId().Bytes(),
		TransferByteCount:          createContract.TransferByteCount,
		SourceId:                   sourceId.Bytes(),
		DestinationId:              destinationId.Bytes(),
		DestinationClientPublicKey: publicKey,
	})
	if err != nil {
		return nil
	}
	defer MessagePoolReturn(storedContractBytes)
	frame, err := ToFrame(&protocol.CreateContractResult{Contract: &protocol.Contract{
		StoredContractBytes: slices.Clone(storedContractBytes),
		StoredContractHmac:  SignStoredContract(DefaultContractManagerSettingsNoNetworkEvents(), secretKey, storedContractBytes),
		ProvideMode:         provideMode,
	}}, DefaultProtocolVersion)
	if err != nil {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if destinationId == self.exitId {
		self.clientContractCount += 1
	} else {
		self.exitContractCount += 1
	}
	return frame
}

// The exit's requests to the platform.
type returningClientExitOob struct {
	fixture *returningClientFixture
	exitId  Id
}

func (self *returningClientExitOob) SendControl(frames []*protocol.Frame, callback func([]*protocol.Frame, error)) {
	results := []*protocol.Frame{}
	for _, frame := range frames {
		if message, err := FromFrame(frame); err == nil {
			if createContract, ok := message.(*protocol.CreateContract); ok {
				if result := self.fixture.contract(self.exitId, createContract); result != nil {
					results = append(results, result)
				}
			}
		}
		MessagePoolReturn(frame.MessageBytes)
	}
	if callback != nil {
		HandleError(func() { callback(results, nil) })
	}
	for _, result := range results {
		MessagePoolReturn(result.MessageBytes)
	}
}

// The platform's answer to a window client's control: it takes the client's
// keys and gives contracts. Every other request has no result.
func (self *returningClientFixture) ConnectControl(_ context.Context, byJwt string, args *ConnectControlArgs) (*ConnectControlResult, error) {
	client, err := ParseByJwtUnverified(byJwt)
	if err != nil {
		return nil, err
	}
	packBytes, err := base64.StdEncoding.DecodeString(args.Pack)
	if err != nil {
		return nil, err
	}
	pack := &protocol.Pack{}
	if err := ProtoUnmarshal(packBytes, pack); err != nil {
		return nil, err
	}
	results := &protocol.Pack{}
	for _, frame := range pack.Frames {
		message, err := FromFrame(frame)
		if err != nil {
			return nil, err
		}
		switch message := message.(type) {
		case *protocol.Provide:
			provideSecretKeys := map[protocol.ProvideMode][]byte{}
			for _, key := range message.Keys {
				provideSecretKeys[key.Mode] = slices.Clone(key.ProvideSecretKey)
			}
			self.stateLock.Lock()
			self.provideSecretKeys[client.ClientId] = provideSecretKeys
			self.stateLock.Unlock()
		case *protocol.ClientKey:
			self.stateLock.Lock()
			self.publicKeys[client.ClientId] = slices.Clone(message.PublicKey)
			self.stateLock.Unlock()
		case *protocol.CloseContract:
			if contractId, err := IdFromBytes(message.ContractId); err == nil && !message.Checkpoint {
				self.stateLock.Lock()
				self.closedContracts[contractId] += 1
				self.stateLock.Unlock()
			}
		case *protocol.CreateContract:
			if result := self.contract(client.ClientId, message); result != nil {
				results.Frames = append(results.Frames, result)
			}
		}
	}
	if len(results.Frames) == 0 {
		return &ConnectControlResult{}, nil
	}
	resultBytes, err := ProtoMarshal(results)
	for _, result := range results.Frames {
		MessagePoolReturn(result.MessageBytes)
	}
	if err != nil {
		return nil, err
	}
	defer MessagePoolReturn(resultBytes)
	return &ConnectControlResult{Pack: base64.StdEncoding.EncodeToString(resultBytes)}, nil
}

// A window's generator pinned to the exit, for one run of the app.
func (self *returningClientFixture) newGenerator(ctx context.Context, store MultiClientIdentityStore) *identityReuseFixture {
	self.t.Helper()
	exitId := self.exit.ClientId()
	fixture := newIdentityReuseFixture(self.t, ctx, []*ProviderSpec{{ClientId: &exitId}}, func(settings *ApiMultiClientGeneratorSettings) {
		settings.ClientControl = self
		settings.ClientCredentials = &generatorCredentialFixture{
			auth: settings.ClientCredentials.AuthNetworkClient,
			remove: func(_ context.Context, args *RemoveNetworkClientArgs) (*RemoveNetworkClientResult, error) {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.removed = append(self.removed, args.ClientId)
				return &RemoveNetworkClientResult{}, nil
			},
		}
	})
	fixture.destination = RequireMultiHopId(exitId)
	fixture.generator.SetPostQuantumEncryption(self.postQuantumEncryption)
	if store != nil {
		fixture.generator.SetIdentityStore(store)
	}
	fixture.generator.newPlatformTransport = func(client *Client, _ *ClientAuth, _ TransportMode, _ *PlatformTransportSettings) apiWindowPlatformTransport {
		self.attach(client)
		return newFakeWindowPlatformTransport(true)
	}
	return fixture
}

// Joins the client to the exit in place of the one before it.
func (self *returningClientFixture) attach(client *Client) {
	clientOut, clientIn := make(chan []byte), make(chan []byte)
	client.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(self.exit.ClientId())), []Route{clientOut})
	client.RouteManager().UpdateTransport(NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{clientIn})
	self.stateLock.Lock()
	self.clientIn = clientIn
	self.stateLock.Unlock()
	self.workers.Add(1)
	go func() {
		defer self.workers.Done()
		runFreshRouteDelayLine(self.ctx, returningClientOneWay, clientOut, self.exitIn)
	}()
}

// Leaves the client that is attached now joined when another one is attached.
func (self *returningClientFixture) keepAttached(client *Client) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.besideIn[client.ClientId()] = self.clientIn
}

func destinationOfFrame(frame []byte) Id {
	transferFrame := &protocol.TransferFrame{}
	if err := ProtoUnmarshal(frame, transferFrame); err != nil {
		return Id{}
	}
	destinationId, _ := IdFromBytes(transferFrame.GetTransferPath().GetDestinationId())
	return destinationId
}

// Dials the exit for one run of the app. The client's ctx is the run's.
func (self *returningClientFixture) dial(ctx context.Context, window *identityReuseFixture) (*Client, *MultiClientGeneratorClientArgs) {
	self.t.Helper()
	start := time.Now()
	args, err := window.generator.NewClientArgsForDestinationContext(ctx, window.destination)
	if err != nil {
		self.t.Fatal(err)
	}
	if took := time.Since(start); took != 0 {
		self.t.Errorf("the dial waited %s, want it to wait for nothing", took)
	}
	return self.newClient(ctx, window, args), args
}

// The window's client of `args`, joined to the exit.
func (self *returningClientFixture) newClient(ctx context.Context, window *identityReuseFixture, args *MultiClientGeneratorClientArgs) *Client {
	self.t.Helper()
	client, err := window.generator.NewClientContext(ctx, ctx, args, self.windowClientSettings())
	if err != nil {
		self.t.Fatal(err)
	}
	client.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		for _, frame := range frames {
			if message, err := FromFrame(frame); err == nil {
				if page, ok := message.(*protocol.SimpleMessage); ok {
					self.received <- page.Content
				}
			}
		}
	})
	return client
}

// Ends the window's client and then the window.
func (self *identityReuseFixture) close(t *testing.T, client *Client, args *MultiClientGeneratorClientArgs) {
	t.Helper()
	self.generator.RemoveClientWithArgs(client, args)
	client.Cancel()
	if err := self.generator.CloseAndWait(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Asks the exit for a page, once, and waits for it. Fails the test, and goes
// on, when it does not come in time. A page asked for earlier may come first:
// the exit sends it again when the client ended before it confirmed it.
func (self *returningClientFixture) loadPage(client *Client, name string) {
	self.t.Helper()
	frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: name})
	start := time.Now()
	if !client.SendWithTimeout(frame, self.exit.ClientId(), func(error) {}, returningClientPageTimeout) {
		MessagePoolReturn(frame.MessageBytes)
	}
	timeout := time.After(returningClientPageTimeout - time.Since(start))
	for {
		select {
		case page := <-self.received:
			if page == name {
				self.t.Logf("%s after %s", name, time.Since(start))
				return
			}
		case <-timeout:
			self.t.Errorf("%s did not load within %s", name, returningClientPageTimeout)
			return
		}
	}
}

func (self *returningClientFixture) setHoldFromExit(hold func(frame []byte) bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.holdFromExit = hold
}

// Delivers a frame of the exit to the client that is attached now.
func (self *returningClientFixture) sendToClient(frame []byte) {
	self.stateLock.Lock()
	clientIn := self.clientIn
	self.stateLock.Unlock()
	clientIn <- frame
}

// How many contracts the platform gave the clients so far.
func (self *returningClientFixture) contractCount() int {
	synctest.Wait()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.clientContractCount
}

// Fails the test when a client's frame says `sealed` in the clear.
func (self *returningClientFixture) requireSealed(frame []byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.sealed != "" && bytes.Contains(frame, []byte(self.sealed)) {
		self.t.Error("a page went out in the clear")
	}
}

// Fails the test when a client did not give each of its contracts back once.
func (self *returningClientFixture) requireContractsClosed() {
	self.t.Helper()
	synctest.Wait()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.closedContracts) != self.clientContractCount {
		self.t.Errorf("%d of %d contracts given back", len(self.closedContracts), self.clientContractCount)
	}
	for _, count := range self.closedContracts {
		if count != 1 {
			self.t.Errorf("a contract given back %d times, want once", count)
		}
	}
}

// Asks the exit for a page and does not wait for it. A client that has no
// encryption yet has `timeout` to get it.
func (self *returningClientFixture) askForPage(client *Client, name string, timeout time.Duration) {
	frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: name})
	ackCallback := func(err error) {
		if err != nil {
			self.stateLock.Lock()
			self.failed[client] = true
			self.stateLock.Unlock()
			select {
			case self.failedWake <- struct{}{}:
			default:
			}
		}
	}
	if !client.SendWithTimeout(frame, self.exitId, ackCallback, timeout) {
		MessagePoolReturn(frame.MessageBytes)
	}
}

// Whether the client gave a message up.
func (self *returningClientFixture) hasFailed(client *Client) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.failed[client]
}

func (self *returningClientFixture) close() {
	self.t.Helper()
	self.cancel()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer closeCancel()
	if err := self.exit.CloseAndWait(closeCtx); err != nil {
		self.t.Errorf("close the exit: %v", err)
	}
	self.workers.Wait()
	// the bubble's remaining timers end here
	time.Sleep(time.Minute)
	synctest.Wait()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.clientContractCount == 0 || self.exitContractCount == 0 {
		self.t.Errorf("%d contracts to the exit and %d for its answers: the pages went without", self.clientContractCount, self.exitContractCount)
	}
}

// The clients the platform was asked to remove so far.
func (self *returningClientFixture) removedClientIds() []Id {
	synctest.Wait()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.removed)
}

// One run of the app, or of a hosted proxy, on the store: dials the exit and
// loads a page. The run goes on until `end`.
func (self *returningClientFixture) run(store MultiClientIdentityStore, page string) (args *MultiClientGeneratorClientArgs, end func()) {
	self.t.Helper()
	ctx, cancel := context.WithCancel(self.ctx)
	window := self.newGenerator(ctx, store)
	client, args := self.dial(ctx, window)
	self.loadPage(client, page)
	return args, func() {
		cancel()
		window.close(self.t, client, args)
	}
}

// Runs `test` in a bubble with its fixture.
func testReturningClient(t *testing.T, postQuantumEncryption bool, test func(*testing.T, *returningClientFixture)) {
	t.Helper()
	// the process-wide message pool worker must not start inside the bubble
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		fixture := newReturningClientFixture(t, postQuantumEncryption)
		defer fixture.close()
		test(t, fixture)
	})
}

// The app is ended and started again five seconds later, connected to the
// same exit. Its first page has to load right away. The exit gets a new
// client, and the one before it is removed, once.
func TestFirstPageAfterARestartOfTheAppLoadsRightAway(t *testing.T) {
	testReturningClient(t, true, func(t *testing.T, fixture *returningClientFixture) {
		store := &appIdentityStore{}
		first, end := fixture.run(store, "the page before the restart")
		end()
		time.Sleep(5 * time.Second)
		second, end := fixture.run(store, "the first page after the restart")
		if removed := fixture.removedClientIds(); !slices.Equal(removed, []Id{first.ClientId}) {
			t.Errorf("%d clients removed, want only the one from before the restart", len(removed))
		}
		end()
		stored := store.snapshot()
		if len(stored) != 1 || stored[0].ClientId != second.ClientId || stored[0].Destination != RequireMultiHopId(fixture.exit.ClientId()) {
			t.Errorf("%d clients stored, want only the new one of the same exit", len(stored))
		}
		requireNotLogged(t, fixture.log.text(), first)
	})
}

// A hosted proxy is restarted. It goes on with the client it had, which is not
// removed, and its first page has to load right away.
func TestFirstPageAfterARestartOfAHostedProxyLoadsRightAway(t *testing.T) {
	testReturningClient(t, false, func(t *testing.T, fixture *returningClientFixture) {
		store := &fakeIdentityStore{}
		first, end := fixture.run(store, "the page before the restart")
		end()
		time.Sleep(5 * time.Second)
		second, end := fixture.run(store, "the first page after the restart")
		defer end()
		if second.ClientId != first.ClientId || !second.restored {
			t.Error("the proxy did not go on with the client it had")
		}
		if removed := fixture.removedClientIds(); len(removed) != 0 {
			t.Errorf("%d clients removed, want none", len(removed))
		}
		requireNotLogged(t, fixture.log.text(), first)
	})
}

// A hosted proxy gives up a dial of its chosen exit and dials the exit again
// within the same run. It goes on with the client it had, and the first page
// after the next dial has to load right away.
func TestFirstPageAfterTheSameExitIsDialedAgainLoadsRightAway(t *testing.T) {
	testReturningClient(t, false, func(t *testing.T, fixture *returningClientFixture) {
		window := fixture.newGenerator(fixture.ctx, nil)
		client, first := fixture.dial(fixture.ctx, window)
		fixture.loadPage(client, "the page before the dial is given up")
		window.generator.RemoveClientWithArgs(client, first)
		client.Cancel()
		time.Sleep(5 * time.Second)

		client, second := fixture.dial(fixture.ctx, window)
		if second.ClientId != first.ClientId {
			t.Error("the next dial did not go on with the client of the one before")
		}
		fixture.loadPage(client, "the first page after the next dial")
		if removed := fixture.removedClientIds(); len(removed) != 0 {
			t.Errorf("%d clients removed, want none", len(removed))
		}
		requireNotLogged(t, fixture.log.text(), first)
		window.close(t, client, second)
	})
}

// A hosted proxy is ended while its window has a renewed client of the exit.
// Started again, it goes on with that client, and its first page has to load
// right away.
func TestFirstPageAfterARestartWithARenewedClientLoadsRightAway(t *testing.T) {
	testReturningClient(t, false, func(t *testing.T, fixture *returningClientFixture) {
		store := &fakeIdentityStore{}
		ctx, cancel := context.WithCancel(fixture.ctx)
		window := fixture.newGenerator(ctx, store)
		renewed, err := window.generator.NewClientArgsForFreshDestinationContext(ctx, window.destination, NewId())
		if err != nil {
			t.Fatal(err)
		}
		client := fixture.newClient(ctx, window, renewed)
		fixture.loadPage(client, "the page before the restart")
		cancel()
		window.close(t, client, renewed)
		time.Sleep(5 * time.Second)

		second, end := fixture.run(store, "the first page after the restart")
		defer end()
		if second.ClientId != renewed.ClientId {
			t.Error("the proxy did not go on with the renewed client")
		}
	})
}

// A hosted proxy is updated while it is connected. The first page of the new
// version has to load right away, through the same exit, and so has the one
// after its next restart. Only the earlier version's client is removed.
func TestFirstPageAfterAnUpdateLoadsRightAway(t *testing.T) {
	testReturningClient(t, false, func(t *testing.T, fixture *returningClientFixture) {
		store := &fakeIdentityStore{}
		before, end := fixture.run(store, "the page before the update")
		end()
		for _, identity := range store.snapshot() {
			// as an earlier version stored it
			identity.ProvideSecretKeys = nil
		}
		time.Sleep(5 * time.Second)
		updated, end := fixture.run(store, "the first page after the update")
		end()
		stored := store.snapshot()
		if len(stored) != 1 || stored[0].ClientId != updated.ClientId || stored[0].Destination != RequireMultiHopId(fixture.exit.ClientId()) {
			t.Fatalf("%d clients stored, want only the new one of the same exit", len(stored))
		}
		time.Sleep(5 * time.Second)
		restarted, end := fixture.run(store, "the first page after the next restart")
		defer end()
		if restarted.ClientId != updated.ClientId {
			t.Error("the proxy did not go on with the client it had")
		}
		if removed := fixture.removedClientIds(); !slices.Equal(removed, []Id{before.ClientId}) {
			t.Errorf("%d clients removed, want only the one from before the update", len(removed))
		}
	})
}

// The app is started again while the platform registers nobody, and ended
// before it does. Two dials of its exit run at the same time, twice. The app
// still has its exit, once, for its next dial and for its next start, and
// removes no client until it has a new one.
func TestAppKeepsItsExitWhenNoClientCanBeRegistered(t *testing.T) {
	testReturningClient(t, true, func(t *testing.T, fixture *returningClientFixture) {
		store := &appIdentityStore{}
		first, end := fixture.run(store, "the page before the restart")
		end()

		ctx, cancel := context.WithCancel(fixture.ctx)
		window := fixture.newGenerator(ctx, store)
		var refuse chan struct{}
		window.generator.clientCredentials = &generatorCredentialFixture{
			auth: func(context.Context, *AuthNetworkClientArgs) (*AuthNetworkClientResult, error) {
				<-refuse
				return nil, errors.New("the platform registers nobody")
			},
			remove: window.generator.clientCredentials.RemoveNetworkClient,
		}
		for range 2 {
			refuse = make(chan struct{})
			var dials sync.WaitGroup
			for range 2 {
				dials.Add(1)
				go func() {
					defer dials.Done()
					if _, err := window.generator.NewClientArgsForDestinationContext(ctx, window.destination); err == nil {
						t.Error("the dial got a client")
					}
				}()
			}
			// both wait for the platform
			synctest.Wait()
			close(refuse)
			dials.Wait()
			state := window.generator.identityState
			if restored := state.RestoredDestinations(); !slices.Equal(restored, []MultiHopId{window.destination}) || len(state.restored[window.destination]) != 1 {
				t.Errorf("the window goes back to %d exits, the one it had %d times, want it once", len(restored), len(state.restored[window.destination]))
			}
		}
		cancel()
		if err := window.generator.CloseAndWait(t.Context()); err != nil {
			t.Fatal(err)
		}
		if stored := store.snapshot(); len(stored) != 1 || stored[0].ClientId != first.ClientId {
			t.Errorf("%d exits stored, want the one the app had", len(stored))
		}
		if removed := fixture.removedClientIds(); len(removed) != 0 {
			t.Errorf("%d clients removed, want none", len(removed))
		}

		_, end = fixture.run(store, "the first page after the next start")
		defer end()
		if removed := fixture.removedClientIds(); !slices.Equal(removed, []Id{first.ClientId}) {
			t.Errorf("%d clients removed, want only the one from before the restart", len(removed))
		}
	})
}

// The platform does not answer the removal of the client that is left behind.
// Nothing waits for it: the first page loads right away.
func TestFirstPageLoadsRightAwayWhenTheClientBeforeItCannotBeRemoved(t *testing.T) {
	testReturningClient(t, true, func(t *testing.T, fixture *returningClientFixture) {
		store := &appIdentityStore{}
		_, end := fixture.run(store, "the page before the restart")
		end()
		time.Sleep(5 * time.Second)

		ctx, cancel := context.WithCancel(fixture.ctx)
		window := fixture.newGenerator(ctx, store)
		window.generator.clientCredentials = &generatorCredentialFixture{
			auth: window.generator.clientCredentials.AuthNetworkClient,
			remove: func(ctx context.Context, _ *RemoveNetworkClientArgs) (*RemoveNetworkClientResult, error) {
				<-ctx.Done()
				return nil, errors.New("the platform does not answer")
			},
		}
		client, args := fixture.dial(ctx, window)
		fixture.loadPage(client, "the first page after the restart")
		cancel()
		window.generator.RemoveClientWithArgs(client, args)
		client.Cancel()
		if err := window.generator.CloseAndWait(t.Context()); err == nil {
			t.Error("the platform answered the removal")
		}
	})
}

// No line at any level carries the client's sign-in or one of its keys, in
// part or whole.
func requireNotLogged(t *testing.T, text string, args *MultiClientGeneratorClientArgs) {
	t.Helper()
	if text == "" {
		t.Error("nothing was logged, so the check saw nothing")
	}
	parts := map[string]string{"sign-in": args.ClientAuth.ByJwt[len(args.ClientAuth.ByJwt)-12:]}
	for provideMode, key := range args.provideSecretKeys {
		start := key[:6]
		parts[provideMode.String()+" key as text"] = string(start)
		parts[provideMode.String()+" key in hex"] = hex.EncodeToString(start)
		parts[provideMode.String()+" key in base64"] = base64.StdEncoding.EncodeToString(start)
		parts[provideMode.String()+" key as numbers"] = strings.Trim(fmt.Sprint(start), "[]")
	}
	for name, part := range parts {
		if strings.Contains(strings.ToLower(text), strings.ToLower(part)) {
			t.Errorf("the client's %s was logged", name)
		}
	}
}
