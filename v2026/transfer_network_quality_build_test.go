// A host reports network changes on its own thread at any time, and a report
// reaches every client in the process-wide network quality listener list. A
// client that joins the list before NewClient has finished building it hands
// the report a client whose fields are still being set.
package connect

import (
	"context"
	"runtime"
	"testing"
	"time"
)

// The id the next listener to join the process-wide quality list gets. Ids
// only grow, so a listener with this id or a later one joined after the call.
func nextNetworkQualityListenerId() int {
	networkQualityChangeListeners.mutex.Lock()
	defer networkQualityChangeListeners.mutex.Unlock()
	return networkQualityChangeListeners.nextCallbackId
}

// Whether a listener with firstId or a later id is in the process-wide list.
func networkQualityListenerJoinedSince(firstId int) bool {
	networkQualityChangeListeners.mutex.Lock()
	defer networkQualityChangeListeners.mutex.Unlock()
	callbackIds := networkQualityChangeListeners.callbackIds
	return 0 < len(callbackIds) && firstId <= callbackIds[len(callbackIds)-1]
}

func newNetworkQualityBuildTestSettings() *ClientSettings {
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOff
	return settings
}

func closeNetworkQualityBuildTestClient(t *testing.T, client *Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.CloseAndWait(ctx); err != nil {
		t.Errorf("close the client: %v", err)
	}
}

// A host's report reaches a new client only once the client is built. Both
// host reports are checked: a quality report, and a network change, which
// also counts as a quality change. Each report goes out as soon as the new
// client shows up in the list, and waits for nothing else the constructor
// does. So if a client joins the list before its quality state is set, the
// race detector sees the report read client.networkQuality while the
// constructor writes it. Joining is the only step the report may wait for,
// so it checks the list until the client is there.
func TestNetworkReportsReachANewClientOnlyAfterItIsBuilt(t *testing.T) {
	for _, c := range []struct {
		name   string
		report func()
	}{
		{"NetworkQualityChanged", NetworkQualityChanged},
		{"NetworkChanged", NetworkChanged},
	} {
		firstId := nextNetworkQualityListenerId()
		reported := make(chan bool, 1)
		go func() {
			// only bounds a failure: a new client joins the list once built
			deadline := time.Now().Add(30 * time.Second)
			for !networkQualityListenerJoinedSince(firstId) {
				if deadline.Before(time.Now()) {
					reported <- false
					return
				}
				runtime.Gosched()
			}
			c.report()
			reported <- true
		}()

		client := NewClient(context.Background(), NewId(), NewNoContractClientOob(), newNetworkQualityBuildTestSettings())
		if !<-reported {
			closeNetworkQualityBuildTestClient(t, client)
			t.Fatalf("%s: the new client never joined the network quality listener list", c.name)
		}

		// once built, the client takes the report
		client.networkQuality.stateLock.Lock()
		generation := client.networkQuality.localGeneration
		client.networkQuality.stateLock.Unlock()
		closeNetworkQualityBuildTestClient(t, client)
		if generation != 1 {
			t.Fatalf("%s: the new client took %d reports, want 1", c.name, generation)
		}
	}
}

// The same rule without the race detector: construction is held at its last
// step, with every part of the client built, and both host reports go out
// while it waits. Neither may reach the client, since it is not in the list
// yet. Once built, the client takes the next report.
func TestNetworkReportsWhileAClientIsBuiltDoNotReachIt(t *testing.T) {
	held := make(chan struct{})
	release := make(chan struct{})
	settings := newNetworkQualityBuildTestSettings()
	settings.beforeNetworkQualityListenForTest = func() {
		close(held)
		<-release
	}
	clients := make(chan *Client, 1)
	go func() {
		clients <- NewClient(context.Background(), NewId(), NewNoContractClientOob(), settings)
	}()
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		// only bounds a failure: construction reaches its last step at once
		t.Fatal("construction never reached its last step")
	}

	NetworkQualityChanged()
	NetworkChanged()
	close(release)
	client := <-clients
	defer closeNetworkQualityBuildTestClient(t, client)

	localGeneration := func() uint64 {
		client.networkQuality.stateLock.Lock()
		defer client.networkQuality.stateLock.Unlock()
		return client.networkQuality.localGeneration
	}
	if generation := localGeneration(); generation != 0 {
		t.Fatalf("%d host reports reached the client while it was being built", generation)
	}
	NetworkQualityChanged()
	if generation := localGeneration(); generation != 1 {
		t.Fatalf("the built client took %d reports, want 1", generation)
	}
}
