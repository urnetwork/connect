package connect

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A network answers nothing for a while: the h1 dials run into their timeout, and each
// dial of the h3 family fails at once. The pause between two h1 dials grows with the
// failed h1 dials alone, so h1 is soon connected when the network carries it again.
// Every failed dial of h3 and of the dns carriers used to double it too, and after its
// second dial h1 waited for up to a minute.
func TestFailedDialsOfOtherModesDoNotLengthenTheH1Pause(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		certificate := newCarrierTestSpaceCertificate(t)
		startTime := time.Now()
		var stateLock sync.Mutex
		// when an h1 dial last tried tcp, and the longest time between two tries
		tryTime, longest, h3Count := startTime, time.Duration(0), 0
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{
			configure: func(settings *ClientStrategySettings) {
				settings.ConnectSettings.DialContextSettings = &DialContextSettings{
					DialContext: func(ctx context.Context, _ string, _ string) (net.Conn, error) {
						func() {
							stateLock.Lock()
							defer stateLock.Unlock()
							longest = max(longest, time.Since(tryTime))
							tryTime = time.Now()
						}()
						<-ctx.Done()
						return nil, ctx.Err()
					},
				}
			},
		})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		settings.H3PacketConnFactory = func(context.Context) (net.PacketConn, error) {
			stateLock.Lock()
			defer stateLock.Unlock()
			h3Count += 1
			return nil, errors.New("the network carries no udp")
		}
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeAuto)
		// three h1 dials of 15 s and the pauses after them, up to 5 s and up to 10 s
		transport.watch(time.Minute)
		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			longest = max(longest, time.Since(tryTime))
			if h3Count < 4 {
				t.Errorf("%d dials of the h3 family failed, want several", h3Count)
			}
			// a dial tries tcp again every 5 s
			if bound := strategy.settings.ConnectTimeout + 2*settings.ReconnectTimeout; bound < longest {
				t.Errorf("h1 did not try the network for %s, want at most %s", longest, bound)
			}
		}()
		transport.close(t)
		carrierTestCancelAndWait(cancel)
	})
}
