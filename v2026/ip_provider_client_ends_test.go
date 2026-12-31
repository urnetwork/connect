package connect

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// However a client's page ends, nothing of it stays open at the provider.
func TestNothingOfAPageStaysOpen(t *testing.T) {
	const small, large = 8 * 1024, 4 * 1024 * 1024
	closeSequences := func(f *contendedProviderFixture, client *contendedSource) {
		f.client.sendBuffer.cancelDestinationAndWait(client.id)
	}
	for _, end := range []struct {
		name      string
		route     int32
		byteCount int
		// what one client may hold, zero for the fixture's
		windowByteCount ByteCount
		// the provider gets no contract for the client
		refused bool
		do      func(f *contendedProviderFixture, client *contendedSource)
	}{
		{name: "it comes", route: contendedRouteDeliver, byteCount: large, do: func(*contendedProviderFixture, *contendedSource) {}},
		{name: "a small one never comes", route: contendedRouteDrop, byteCount: small, do: func(f *contendedProviderFixture, _ *contendedSource) {
			time.Sleep(f.client.settings.SendBufferSettings.RetainedAckTimeout + time.Minute)
		}},
		{name: "a large one never comes", route: contendedRouteDrop, byteCount: large, do: func(f *contendedProviderFixture, _ *contendedSource) {
			time.Sleep(f.provider.settings.ReturnSendAbandonTimeout + time.Minute)
		}},
		{name: "its connection closes", route: contendedRouteHold, byteCount: small, do: closeSequences},
		{name: "its connection closes while more waits", route: contendedRouteHold, byteCount: small, windowByteCount: 2 * 1024, do: func(f *contendedProviderFixture, client *contendedSource) {
			// what waits goes out over the next connection, and comes
			client.route.Store(contendedRouteDeliver)
			closeSequences(f, client)
			time.Sleep(time.Minute)
		}},
		{name: "the client disconnects", route: contendedRouteHold, byteCount: large, do: func(f *contendedProviderFixture, client *contendedSource) {
			f.provider.contractStatus(providerSourceReliabilityStatus(client.id))
			time.Sleep(time.Second)
		}},
		{name: "the provider closes", route: contendedRouteHold, byteCount: large, do: func(f *contendedProviderFixture, _ *contendedSource) { f.close() }},
		{name: "the provider may not send", route: contendedRouteDeliver, byteCount: small, refused: true, do: func(f *contendedProviderFixture, client *contendedSource) {
			// every message ends this way until the provider may send again
			time.Sleep(3 * f.client.settings.SendBufferSettings.CreateContractTimeout)
			contractManager := f.client.ContractManager()
			contractManager.mutex.Lock()
			contractManager.sendNoContractClientIds[client.id] = true
			contractManager.mutex.Unlock()
			time.Sleep(time.Minute)
		}},
	} {
		t.Run(end.name, func(t *testing.T) {
			runInSilentSourceBubble(t, func(t *testing.T) {
				f := newContendedProviderFixture(t, kib(256), nil, func(settings *ClientSettings, _ *LocalUserNatSettings) {
					settings.SendBufferSettings.LogicalDataLaneCount = 0
					if 0 < end.windowByteCount {
						settings.SendBufferSettings.ResendQueueMaxByteCount = end.windowByteCount
					}
				})
				var taken atomic.Int64
				f.provider.afterReturnSendAttemptForTest = func(result providerReturnSendResult) {
					if result.sent {
						taken.Add(1)
					}
				}
				client := f.addSource(end.route)
				if end.refused {
					contractManager := f.client.ContractManager()
					contractManager.mutex.Lock()
					contractManager.sendNoContractClientIds[client.id] = false
					contractManager.mutex.Unlock()
				}
				client.open(40010, 8010, end.byteCount).start()
				time.Sleep(5 * time.Second)
				synctest.Wait()
				f.provider.stateLock.Lock()
				evidence := f.provider.sourceAckEvidences[client.id]
				f.provider.stateLock.Unlock()
				if evidence == nil || taken.Load() == 0 {
					t.Fatalf("premise: the provider sent %d messages", taken.Load())
				}
				comes := end.route == contendedRouteDeliver && !end.refused
				if open := evidence.outstanding.Load(); comes != (open == 0) {
					t.Fatalf("premise: %d are open on their way", open)
				}
				end.do(f, client)
				synctest.Wait()
				if open := evidence.outstanding.Load(); open != 0 {
					t.Fatalf("%d of %d stay open", open, taken.Load())
				}
			})
		})
	}
}

// The same when the client's connection changes while a page is on its way, and
// the rest of it goes out in smaller parts.
func TestNothingOfAPageStaysOpenAfterAConnectionChanges(t *testing.T) {
	for name, closed := range map[string]bool{"it comes": false, "its connection closes": true} {
		t.Run(name, func(t *testing.T) {
			runInSilentSourceBubble(t, func(t *testing.T) {
				const pageByteCount = 16 * 1024
				var once sync.Once
				var armed, holding atomic.Bool
				begun, gathered := make(chan struct{}), make(chan struct{})
				written, goOn := make(chan struct{}), make(chan struct{})
				f := newContendedProviderFixture(t, kib(256), nil, func(settings *ClientSettings, _ *LocalUserNatSettings) {
					settings.SendBufferSettings.LogicalDataLaneCount = 0
					settings.SendBufferSettings.afterCreateSendGroupCompletionForTest = func(sendSequenceId, int) {
						once.Do(func() { armed.Store(true) })
					}
					settings.SendBufferSettings.afterInitialWriteQueuedForTest = func(sendSequenceId, uint64) {
						if armed.CompareAndSwap(true, false) {
							close(written)
							<-goOn
						}
					}
				})
				f.provider.afterReturnSendAttemptForTest = func(providerReturnSendResult) {
					if holding.CompareAndSwap(true, false) {
						close(begun)
						<-gathered
					}
				}
				client := f.addSource(contendedRouteHold)
				// a connection that takes messages of up to that many bytes
				connect := func(maxMessageByteCount int) {
					routeManager := f.client.RouteManager()
					var earlier []Transport
					routeManager.mutex.Lock()
					for transport, routes := range routeManager.writerMatchState.transportRoutes {
						if slices.Contains(routes, client.toSource) {
							earlier = append(earlier, transport)
						}
					}
					routeManager.mutex.Unlock()
					for _, transport := range earlier {
						routeManager.RemoveTransport(transport)
					}
					routeManager.UpdateTransportWithProperties(
						NewSendGatewayTransportWithType(TransportTypeH1),
						[]Route{client.toSource},
						TransferCarrierProperties{MaxMessageByteCount: maxMessageByteCount},
					)
				}
				connect(64 * 1024)
				page := client.open(40010, 8010, pageByteCount)
				load := func(byteCount int) {
					if _, err := page.origin.remote.Write(make([]byte, byteCount)); err != nil {
						t.Fatalf("premise: the page isn't taken: %v", err)
					}
				}
				synctest.Wait()
				// the rest of the page gathers behind its first byte and goes out
				// together, in as many parts every time
				holding.Store(true)
				load(1)
				<-begun
				load(pageByteCount - 1)
				synctest.Wait()
				close(gathered)
				select {
				case <-written:
				case <-time.After(time.Minute):
					t.Fatal("premise: the page goes out in one part")
				}
				var completion *sendGroupCompletion
				f.client.sendBuffer.mutex.Lock()
				for id, sequence := range f.client.sendBuffer.sendSequences {
					if id.Destination == client.id {
						for _, item := range sequence.sendItems {
							for _, record := range item.acks.records {
								if record.group != nil {
									completion = record.group
								}
							}
						}
					}
				}
				f.client.sendBuffer.mutex.Unlock()
				if completion == nil {
					close(goOn)
					t.Fatal("premise: the page goes out in one part")
				}
				parts := completion.chunkCount
				connect(2 * 1024)
				close(goOn)
				synctest.Wait()
				if closed {
					f.client.sendBuffer.cancelDestinationAndWait(client.id)
				} else {
					for client.deliverHeld() != 0 {
						time.Sleep(time.Second)
						synctest.Wait()
					}
					if received := client.receivedByteCount(page); received != pageByteCount {
						t.Fatalf("premise: the page received %d of %d bytes", received, pageByteCount)
					}
				}
				synctest.Wait()
				if completion.chunkCount <= parts {
					t.Fatalf("premise: %d parts, and %d after the change", parts, completion.chunkCount)
				}
				f.provider.stateLock.Lock()
				evidence := f.provider.sourceAckEvidences[client.id]
				f.provider.stateLock.Unlock()
				if open := evidence.outstanding.Load(); open != 0 {
					t.Fatalf("%d stay open", open)
				}
			})
		})
	}
}

// A client that loaded a page and then leaves is let go after
// ReturnSendAbandonTimeout.
func TestAClientThatLeavesAfterItsPageIsLetGo(t *testing.T) {
	runInSilentSourceBubble(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const pageByteCount = 8 * 1024
		f := newContendedProviderFixture(t, kib(256), nil, func(settings *ClientSettings, _ *LocalUserNatSettings) {
			settings.SendBufferSettings.LogicalDataLaneCount = 0
		})
		// time passes in the bubble only when everything else has settled
		f.provider.afterReturnSendAttemptForTest = func(providerReturnSendResult) { time.Sleep(time.Second) }
		client := f.addSource(contendedRouteDeliver)
		page := client.open(40010, 8010, pageByteCount)
		page.start()
		time.Sleep(time.Minute)
		synctest.Wait()
		if received := client.receivedByteCount(page); received != pageByteCount {
			t.Fatalf("premise: the page received %d of %d bytes", received, pageByteCount)
		}
		client.route.Store(contendedRouteDrop)
		client.open(40011, 8011, 4*1024*1024).start()
		bound := f.provider.settings.ReturnSendAbandonTimeout
		time.Sleep(bound - 5*time.Second)
		if released := f.released(); 0 < len(released) {
			t.Fatalf("let go before %s", bound)
		}
		time.Sleep(20 * time.Second)
		synctest.Wait()
		if released := f.released(); !slices.Equal(released, []Id{client.id}) {
			t.Fatalf("%d were let go after %s, want the client that left", len(released), bound)
		}
		if count, held := f.holdings(client); count != 0 || held != 0 {
			t.Fatalf("the client that left still has %d connections and holds %d bytes", count, held)
		}
	})
}
