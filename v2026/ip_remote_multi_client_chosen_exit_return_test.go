package connect

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The chosen exit's client in one window, from dial to dial.
type chosenExitWindow struct {
	*identityReuseFixture
	fixture *returningClientFixture
	client  *Client
	args    *MultiClientGeneratorClientArgs
	// the session the exit was last asked in
	session TransferKey
	// the clients replaced because they gave a message up, in order
	givenUp []Id
}

func newChosenExitWindow(fixture *returningClientFixture) *chosenExitWindow {
	window := &chosenExitWindow{identityReuseFixture: fixture.newGenerator(fixture.ctx, nil), fixture: fixture}
	window.client, window.args = fixture.dial(fixture.ctx, window.identityReuseFixture)
	return window
}

func (self *chosenExitWindow) loadPage(name string) {
	self.fixture.t.Helper()
	removeCallback := self.fixture.exit.AddReceiveCallback(func(_ TransferPath, _ []*protocol.Frame, peer Peer) {
		self.fixture.stateLock.Lock()
		defer self.fixture.stateLock.Unlock()
		self.session = providerReplyTransferKey(peer.TransferKey, peer.ProvideMode)
	})
	defer removeCallback()
	self.fixture.loadPage(self.client, name)
}

// Gives the client up and dials the exit again at once, before that client has
// ended, as a window does when its exit fails, when it is shuffled and when the
// encryption is switched. With `pageOnItsWay` the exit then still sends the
// client before one page. Returns that client's id.
func (self *chosenExitWindow) redial(pageOnItsWay bool) Id {
	t := self.fixture.t
	t.Helper()
	client, args := self.client, self.args
	self.generator.RemoveClientWithArgs(client, args)
	nextClient, nextArgs := self.fixture.dial(self.fixture.ctx, self.identityReuseFixture)
	self.fixture.stateLock.Lock()
	self.client, self.args = nextClient, nextArgs
	self.fixture.stateLock.Unlock()
	client.Cancel()
	if pageOnItsWay {
		self.fixture.stateLock.Lock()
		session := self.session
		self.fixture.stateLock.Unlock()
		frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "a page nobody waits for"})
		if !self.fixture.exit.SendWithTimeout(frame, args.ClientId, func(error) {}, 0, session) {
			MessagePoolReturn(frame.MessageBytes)
			t.Error("the exit did not take the page on its way")
		}
	}
	return args.ClientId
}

// The chosen exit of an app fails and stays away for a while. The dials that do
// not reach it end one after the other, and the first page after it is back has
// to load right away. Every client but the last is removed, once.
func TestChosenExitThatComesBackLoadsPagesRightAway(t *testing.T) {
	for _, away := range []time.Duration{5 * time.Second, 30 * time.Second} {
		for _, pageOnItsWay := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s page on its way %t", away, pageOnItsWay), func(t *testing.T) {
				testReturningClient(t, true, func(t *testing.T, fixture *returningClientFixture) {
					window := newChosenExitWindow(fixture)
					window.loadPage("the page before the exit fails")
					givenUp := []Id{window.redial(pageOnItsWay)}
					time.Sleep(away)

					givenUp = append(givenUp, window.redial(false))
					window.loadPage("the first page after the exit is back")
					if slices.Contains(givenUp, window.args.ClientId) {
						t.Error("the app went on with a client it gave up")
					}
					if removed := fixture.removedClientIds(); !slices.Equal(removed, givenUp) {
						t.Errorf("%d clients removed, want the %d given up, once each", len(removed), len(givenUp))
					}
					window.close(t, window.client, window.args)
				})
			})
		}
	}
}

// The chosen exit of an app fails again and again. Every page loads right away,
// every client but the last is removed, once, and closing the window removes
// the last.
func TestChosenExitThatKeepsFailingLeavesNoClientBehind(t *testing.T) {
	testReturningClient(t, true, func(t *testing.T, fixture *returningClientFixture) {
		window := newChosenExitWindow(fixture)
		givenUp := []Id{}
		for range 10 {
			window.loadPage("a page before the exit fails")
			givenUp = append(givenUp, window.redial(true))
			time.Sleep(15 * time.Second)
		}
		if removed := fixture.removedClientIds(); !slices.Equal(removed, givenUp) {
			t.Errorf("%d clients removed, want the %d given up, once each", len(removed), len(givenUp))
		}
		window.close(t, window.client, window.args)
		if removed := fixture.removedClientIds(); !slices.Equal(removed, append(givenUp, window.args.ClientId)) {
			t.Errorf("%d clients removed after the window closed, want all %d", len(removed), len(givenUp)+1)
		}
	})
}

// An app switches encryption off while it is connected through its chosen
// exit, and shuffles later. Both times the first page has to load right away.
func TestChosenExitLoadsPagesRightAwayAfterEncryptionIsSwitchedOff(t *testing.T) {
	testChosenExitAfterEncryptionIsSwitched(t, true)
}

// The same after encryption is switched on.
func TestChosenExitLoadsPagesRightAwayAfterEncryptionIsSwitchedOn(t *testing.T) {
	testChosenExitAfterEncryptionIsSwitched(t, false)
}

func testChosenExitAfterEncryptionIsSwitched(t *testing.T, encryptionBefore bool) {
	for _, pageOnItsWay := range []bool{false, true} {
		t.Run(fmt.Sprintf("page on its way %t", pageOnItsWay), func(t *testing.T) {
			testReturningClient(t, encryptionBefore, func(t *testing.T, fixture *returningClientFixture) {
				window := newChosenExitWindow(fixture)
				window.loadPage("the page before the switch")

				// the generator hears of it before the window gives the client up
				fixture.postQuantumEncryption = !encryptionBefore
				window.generator.SetPostQuantumEncryption(!encryptionBefore)
				first := window.redial(pageOnItsWay)
				window.loadPage("the first page after the switch")
				time.Sleep(15 * time.Second)

				window.redial(false)
				window.loadPage("the first page after the shuffle")
				if window.args.ClientId == first {
					t.Error("the app went on with the client from before the switch")
				}
				if removed := fixture.removedClientIds(); !slices.Contains(removed, first) {
					t.Error("the client from before the switch was not removed")
				}
				window.close(t, window.client, window.args)
			})
		})
	}
}

// An app's dial of its chosen exit ends before it reached the platform, so no
// exit has seen the client. The next dial goes on with it, and nothing is
// removed.
func TestChosenExitThatWasNotReachedKeepsItsClient(t *testing.T) {
	testReturningClient(t, true, func(t *testing.T, fixture *returningClientFixture) {
		window := fixture.newGenerator(fixture.ctx, nil)
		reached := window.generator.newPlatformTransport
		window.generator.newPlatformTransport = func(*Client, *ClientAuth, TransportMode, *PlatformTransportSettings) apiWindowPlatformTransport {
			return &registrationWindowPlatformTransport{}
		}
		client, first := fixture.dial(fixture.ctx, window)
		window.generator.RemoveClientWithArgs(client, first)
		client.Cancel()
		time.Sleep(5 * time.Second)

		window.generator.newPlatformTransport = reached
		client, second := fixture.dial(fixture.ctx, window)
		fixture.loadPage(client, "the first page when the exit is reached")
		if second.ClientId != first.ClientId {
			t.Error("the next dial did not go on with the client no exit has seen")
		}
		if removed := fixture.removedClientIds(); len(removed) != 0 {
			t.Errorf("%d clients removed, want none", len(removed))
		}
		window.close(t, client, second)
	})
}

// The chosen exit of an app cannot be reached for ten minutes, while the
// platform can. The window's own loops dial it less and less often, whichever
// client a dial has: each dial registers one client and removes it before the
// next registers its own.
func TestChosenExitThatCannotBeReachedIsDialedLessAndLess(t *testing.T) {
	// the process-wide message pool worker must not start inside the bubble
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var stateLock sync.Mutex
		registered := []time.Duration{}
		removedCount, mostAtOnce := 0, 0
		startTime := time.Now()
		fixture := newIdentityReuseFixture(t, ctx, nil, func(settings *ApiMultiClientGeneratorSettings) {
			settings.ClientControl = &refusingIdentityReuseControl{}
			// the platform confirms the exit the app names
			settings.ProviderDiscovery = localDiscoveryTestFunc(func(_ context.Context, _ string, args *FindProviders2Args) (*FindProviders2Result, error) {
				providers := []*FindProvidersProvider{}
				for _, spec := range args.Specs {
					if spec.ClientId != nil {
						providers = append(providers, &FindProvidersProvider{ClientId: *spec.ClientId, EstimatedBytesPerSecond: 1024})
					}
				}
				return &FindProviders2Result{Providers: providers}, nil
			})
			credentials := settings.ClientCredentials
			settings.ClientCredentials = &generatorCredentialFixture{
				auth: func(ctx context.Context, args *AuthNetworkClientArgs) (*AuthNetworkClientResult, error) {
					stateLock.Lock()
					registered = append(registered, time.Since(startTime).Round(100*time.Millisecond))
					mostAtOnce = max(mostAtOnce, len(registered)-removedCount)
					stateLock.Unlock()
					return credentials.AuthNetworkClient(ctx, args)
				},
				remove: func(ctx context.Context, args *RemoveNetworkClientArgs) (*RemoveNetworkClientResult, error) {
					stateLock.Lock()
					removedCount += 1
					stateLock.Unlock()
					return credentials.RemoveNetworkClient(ctx, args)
				},
			}
		})
		fixture.generator.SetPostQuantumEncryption(true)
		fixture.generator.newPlatformTransport = func(*Client, *ClientAuth, TransportMode, *PlatformTransportSettings) apiWindowPlatformTransport {
			return newFakeWindowPlatformTransport(true)
		}

		window := outcomeTestWindow(ctx, newRecordingLogger())
		window.cancel = cancel
		window.generator = fixture.generator
		window.windowSizeLimit = 1
		window.clientChannelArgs = make(chan *multiClientChannelArgs)
		window.contractStatusCallbacks = NewCallbackList[*contractStatusCallbackWorker]()
		window.budgetFailThrottle = newLogThrottle(window.settings.EvaluationFailureLogInterval)
		window.backendDegradedForTest = func() bool { return false }
		var loops sync.WaitGroup
		loops.Add(2)
		go func() {
			defer loops.Done()
			window.randomEnumerateClientArgs()
		}()
		go func() {
			defer loops.Done()
			window.resize()
		}()
		time.Sleep(10 * time.Minute)
		cancel()
		loops.Wait()
		fixture.generator.CloseAndWait(t.Context())
		synctest.Wait()

		t.Logf("clients registered at %v, %d removed, at most %d at once", registered, removedCount, mostAtOnce)
		// the bounds of TestFixedDestinationRedialIsPacedAfterFailedEvaluation
		if len(registered) < 4 || 10 < len(registered) {
			t.Errorf("%d clients registered in 10 minutes, want 4 to 10", len(registered))
		}
		if removedCount != len(registered) {
			t.Errorf("%d of %d clients removed", removedCount, len(registered))
		}
		if mostAtOnce != 1 {
			t.Errorf("%d clients at once, want one", mostAtOnce)
		}
	})
}

// How long the first page may take when the window has to dial the exit again: a
// few round trips each for the exit's answer, the dial and the app's next
// question, and one resend.
func chosenExitDialAgainTimeout() time.Duration {
	return DefaultSendBufferSettings().MinResendInterval + 20*2*returningClientOneWay
}

// Asks the exit for a page or says a word, whichever client the window has.
func (self *chosenExitWindow) ask(name string) {
	self.fixture.stateLock.Lock()
	client := self.client
	self.fixture.stateLock.Unlock()
	self.fixture.askForPage(client, name, 0)
}

// Dials the exit again when its client gave a message up, as a window does. The
// app's connections have ended then, and it asks for its page again.
func (self *chosenExitWindow) redialFailed(name string) {
	if self.fixture.hasFailed(self.client) {
		self.givenUp = append(self.givenUp, self.redial(false))
		self.fixture.askForPage(self.client, name, chosenExitDialAgainTimeout())
	}
}

// Asks the exit for a page every second until it comes, as a browser does, and
// again when its connection ends. Fails the test when it does not come in time.
func (self *chosenExitWindow) loadPageAskingAgain(name string, pageTimeout time.Duration) {
	t := self.fixture.t
	t.Helper()
	start := time.Now()
	again := time.NewTicker(time.Second)
	defer again.Stop()
	timeout := time.After(pageTimeout)
	self.ask(name)
	for {
		select {
		case page := <-self.fixture.received:
			if page == name {
				t.Logf("%s after %s", name, time.Since(start))
				return
			}
		case <-self.fixture.failedWake:
			self.redialFailed(name)
		case <-again.C:
			self.ask(name)
		case <-timeout:
			t.Errorf("%s did not load within %s", name, pageTimeout)
			return
		}
	}
}

// Sends what `next` returns every 20 ms, as much as the client takes, until the
// returned func is called.
func (self *chosenExitWindow) keepSending(next func() string) (end func()) {
	ctx, cancel := context.WithCancel(self.fixture.ctx)
	var worker sync.WaitGroup
	worker.Add(1)
	go func() {
		defer worker.Done()
		for ctx.Err() == nil {
			self.ask(next())
			time.Sleep(20 * time.Millisecond)
		}
	}()
	return func() {
		cancel()
		worker.Wait()
	}
}

// Runs `test` with an app that has loaded a page through its chosen exit. No
// later page may leave the app in the clear, every contract is given back once,
// and every client is removed once.
func testChosenExitDialedAgain(t *testing.T, test func(*testing.T, *returningClientFixture, *chosenExitWindow)) {
	t.Helper()
	testReturningClient(t, true, func(t *testing.T, fixture *returningClientFixture) {
		window := newChosenExitWindow(fixture)
		window.loadPage("the page before")
		// the app has used the exit for a while
		time.Sleep(10 * time.Second)
		fixture.stateLock.Lock()
		// every page is named so. "page" alone is short enough to turn up in
		// what is sealed.
		fixture.sealed = regexp.MustCompile("[a-z] page")
		fixture.stateLock.Unlock()
		test(t, fixture, window)
		window.close(t, window.client, window.args)
		if removed := fixture.removedClientIds(); !slices.Equal(removed, append(window.givenUp, window.args.ClientId)) {
			t.Errorf("%d clients removed, want all %d, once each", len(removed), len(window.givenUp)+1)
		}
		// the reports of contracts that ended reach the platform
		time.Sleep(time.Minute)
		fixture.requireContractsClosed()
	})
}

// The chosen exit of an app restarts, with a page on its way to it or without
// one. The first page after the exit is back has to load right away.
func TestChosenExitThatRestartsLoadsPagesRightAway(t *testing.T) {
	for _, away := range []time.Duration{3 * time.Second, 20 * time.Second} {
		for _, pageOnItsWay := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s page on its way %t", away, pageOnItsWay), func(t *testing.T) {
				testChosenExitDialedAgain(t, func(t *testing.T, fixture *returningClientFixture, window *chosenExitWindow) {
					if pageOnItsWay {
						fixture.exitCancel()
						window.ask("the page on its way")
					}
					fixture.restartExit(away)
					window.loadPageAskingAgain("the first page after the restart", chosenExitDialAgainTimeout())
				})
			})
		}
	}
}

// The chosen exit of an app restarts during a call, which says a word every 20
// ms. The first page after the exit is back has to load right away, and the
// call goes on.
func TestChosenExitThatRestartsDuringACallLoadsPagesRightAway(t *testing.T) {
	testChosenExitDialedAgain(t, func(t *testing.T, fixture *returningClientFixture, window *chosenExitWindow) {
		const word = "a word beside the page"
		endCall := window.keepSending(func() string { return word })
		time.Sleep(time.Second)
		fixture.restartExit(3 * time.Second)
		window.loadPageAskingAgain("the first page after the restart", chosenExitDialAgainTimeout())
		answeredCount := 0
		for end := time.After(time.Second); end != nil; {
			select {
			case message := <-fixture.received:
				if message == word {
					answeredCount += 1
				}
			case <-end:
				end = nil
			}
		}
		if answeredCount < 40 {
			t.Errorf("%d words of the call answered in a second, want its 50", answeredCount)
		}
		endCall()
	})
}

// The chosen exit of an app restarts during an upload. The first page after the
// exit is back has to load right away.
func TestChosenExitThatRestartsDuringAnUploadLoadsPagesRightAway(t *testing.T) {
	testChosenExitDialedAgain(t, func(t *testing.T, fixture *returningClientFixture, window *chosenExitWindow) {
		part := strings.Repeat("part of the upload beside the page ", 512)
		endUpload := window.keepSending(func() string { return part })
		time.Sleep(time.Second)
		fixture.restartExit(3 * time.Second)
		window.loadPageAskingAgain("the first page after the restart", chosenExitDialAgainTimeout())
		endUpload()
	})
}

// An app is quiet for eight minutes, as on a phone that sleeps, while its chosen
// exit runs on. The first page after that has to load right away.
func TestFirstPageAfterALongPauseLoadsRightAway(t *testing.T) {
	testChosenExitDialedAgain(t, func(t *testing.T, fixture *returningClientFixture, window *chosenExitWindow) {
		time.Sleep(8 * time.Minute)
		window.loadPageAskingAgain("the first page after the pause", chosenExitDialAgainTimeout())
	})
}

// An app is quiet for three minutes, while its chosen exit serves another app.
// The first page after that has to load right away.
func TestFirstPageAfterAPauseBesideAnotherAppLoadsRightAway(t *testing.T) {
	testChosenExitDialedAgain(t, func(t *testing.T, fixture *returningClientFixture, window *chosenExitWindow) {
		time.Sleep(3 * time.Minute)
		fixture.exit.encryptionSessionManager.Testing_DropSessions(window.args.ClientId)
		window.loadPageAskingAgain("the first page after the pause", chosenExitDialAgainTimeout())
	})
}

// An app dials its chosen exit again. Only the connections of that client end: a
// second client of the exit in the same program and a client of another exit,
// each saying a word every 20 ms, go on.
func TestExitDialedAgainEndsNoOtherClient(t *testing.T) {
	testReturningClient(t, true, func(t *testing.T, fixture *returningClientFixture) {
		otherExit := newReturningClientFixture(t, true)
		defer otherExit.close()
		window := newChosenExitWindow(fixture)
		window.loadPage("the page before")
		fixture.keepAttached(window.client)
		sameExit := newChosenExitWindow(fixture)
		sameExit.loadPage("the second client's page before")
		fixture.keepAttached(sameExit.client)
		others := []*chosenExitWindow{sameExit, newChosenExitWindow(otherExit)}
		others[1].loadPage("the other exit's page before")
		time.Sleep(10 * time.Second)

		endCalls := []func(){}
		for _, other := range others {
			endCalls = append(endCalls, other.keepSending(func() string { return "a word" }))
		}
		time.Sleep(time.Second)
		fixture.exit.encryptionSessionManager.Testing_DropSessions(window.args.ClientId)
		window.loadPageAskingAgain("the first page after the pause", chosenExitDialAgainTimeout())
		time.Sleep(time.Second)
		if len(window.givenUp) != 1 {
			t.Errorf("%d clients given up, want one", len(window.givenUp))
		}
		for i, other := range others {
			endCalls[i]()
			if other.fixture.hasFailed(other.client) {
				t.Errorf("client %d of another exit or beside it gave a message up", i)
			}
		}
		for _, w := range append(others, window) {
			w.close(t, w.client, w.args)
		}
	})
}

// A chosen exit that has to be dialed again is not dialed over and over, and
// every dial loads pages.
func TestChosenExitIsNotDialedOverAndOver(t *testing.T) {
	testChosenExitDialedAgain(t, func(t *testing.T, fixture *returningClientFixture, window *chosenExitWindow) {
		loadedCount := 0
		dialTime, shortest := time.Time{}, time.Hour
		again := time.NewTicker(time.Second)
		defer again.Stop()
		for end := time.After(10 * time.Minute); end != nil; {
			select {
			case <-fixture.received:
				loadedCount += 1
			case <-fixture.failedWake:
				if fixture.hasFailed(window.client) {
					if !dialTime.IsZero() {
						shortest = min(shortest, time.Since(dialTime))
					}
					dialTime = time.Now()
				}
				window.redialFailed("a page")
			case <-again.C:
				fixture.exit.encryptionSessionManager.Testing_DropSessions(window.args.ClientId)
				window.ask("a page")
			case <-end:
				end = nil
			}
		}
		t.Logf("%d pages loaded", loadedCount)
		if loadedCount < len(window.givenUp) {
			t.Error("a dial loaded no page")
		}
		if shortest < DefaultEncryptionSettings().UnknownWrapNackRestartCooldown {
			t.Errorf("two dials %s apart, want at least %s", shortest, DefaultEncryptionSettings().UnknownWrapNackRestartCooldown)
		}
	})
}

// A chosen exit restarts twice. What the first run still says arrives late. It
// must not change what runs by then.
func TestLateAnswerOfARestartedExitChangesNothing(t *testing.T) {
	testChosenExitDialedAgain(t, func(t *testing.T, fixture *returningClientFixture, window *chosenExitWindow) {
		late := [][]byte{}
		fixture.setHoldFromExit(func(frame []byte) bool {
			if tlsWireControl(frame, protocol.EncryptedControlType_EncryptedControlUnknownWrapNack) == nil {
				return false
			}
			late = append(late, frame)
			return true
		})
		fixture.restartExit(time.Second)
		for range 3 {
			window.ask("a page of the first run")
			time.Sleep(time.Second)
		}
		fixture.setHoldFromExit(nil)
		synctest.Wait()
		if len(late) == 0 {
			t.Fatal("the first run said nothing")
		}

		fixture.restartExit(time.Second)
		window.loadPageAskingAgain("the first page of the second run", 2*chosenExitDialAgainTimeout())
		time.Sleep(10 * time.Second)
		client, contractCount := window.client, fixture.contractCount()
		for round := range 3 {
			for _, frame := range late {
				fixture.sendToClient(MessagePoolCopy(frame))
			}
			time.Sleep(10 * time.Second)
			window.loadPage(fmt.Sprintf("the page after late answer %d", round+1))
		}
		for _, frame := range late {
			MessagePoolReturn(frame)
		}
		if fixture.hasFailed(client) {
			t.Error("the late answer ended the client that ran")
		}
		if after := fixture.contractCount(); after != contractCount {
			t.Errorf("the late answer cost %d contracts, want none", after-contractCount)
		}
	})
}

// The chosen exit of an app restarts, and the app dials it again. Only the
// client of that dial is stored for the app's next start, not the one before.
// That start loads its first page right away and leaves neither behind.
func TestAppStoresTheClientOfTheDialAfterARestartOfTheExit(t *testing.T) {
	testReturningClient(t, true, func(t *testing.T, fixture *returningClientFixture) {
		store := &appIdentityStore{}
		ctx, cancel := context.WithCancel(fixture.ctx)
		window := &chosenExitWindow{identityReuseFixture: fixture.newGenerator(ctx, store), fixture: fixture}
		window.client, window.args = fixture.dial(ctx, window.identityReuseFixture)
		window.loadPage("the page before")
		time.Sleep(10 * time.Second)
		fixture.restartExit(3 * time.Second)
		window.loadPageAskingAgain("the first page after the restart", chosenExitDialAgainTimeout())
		cancel()
		window.close(t, window.client, window.args)
		stored := store.snapshot()
		if len(window.givenUp) != 1 || len(stored) != 1 || stored[0].ClientId != window.args.ClientId {
			t.Errorf("%d clients given up and %d stored, want one and the one of the last dial", len(window.givenUp), len(stored))
		}

		time.Sleep(5 * time.Second)
		_, end := fixture.run(store, "the first page after the app's next start")
		defer end()
		if removed := fixture.removedClientIds(); !slices.Equal(removed, append(window.givenUp, window.args.ClientId)) {
			t.Errorf("%d clients removed, want the one given up and the one stored, once each", len(removed))
		}
	})
}
