package connect

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// The chosen exit's client in one window, from dial to dial.
type chosenExitWindow struct {
	*identityReuseFixture
	fixture *returningClientFixture
	client  *Client
	args    *MultiClientGeneratorClientArgs
	// the session the exit was last asked in
	session TransferKey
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
	self.client, self.args = self.fixture.dial(self.fixture.ctx, self.identityReuseFixture)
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
