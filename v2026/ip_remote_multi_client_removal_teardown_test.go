package connect

// ip_remote_multi_client_removal_teardown_test.go -- the teardown packets a
// removal hands to the removal receive worker (enqueueRemovalReceive), against
// the Pixel trace of 2026-12-16: two removals tore down 23 and 59 tcp flows,
// and 56 of their resets were dropped because the removal queue was full. The
// sdk's mobile memory policy sizes that queue to the sequence buffers, 16
// slots, and a removal offers one reset per flow at once, wait-free, so every
// reset past the free slots was dropped while the worker was delivering.
// Every id and address is synthetic.

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// An ended exit carrying flowCount tcp flows of the parent, each to port 443
// from its own source port.
func removalTeardownTestExit(ctx context.Context, parent *RemoteUserNatMultiClient, flowCount int) (*multiClientChannel, []*multiClientChannelUpdate) {
	clientCtx, cancelClient := context.WithCancel(ctx)
	cancelClient()
	client := &multiClientChannel{ctx: clientCtx}
	updates := make([]*multiClientChannelUpdate, 0, flowCount)
	flows := make(map[*multiClientChannelUpdate]bool, flowCount)
	for i := range flowCount {
		update := newMultiClientChannelUpdate(ctx, &IpPath{
			Version:         4,
			Protocol:        IpProtocolTcp,
			SourceIp:        net.IPv4(198, 51, 100, 1).To4(),
			SourcePort:      20_000 + i,
			DestinationIp:   net.IPv4(192, 0, 2, 1).To4(),
			DestinationPort: 443,
		})
		update.client.Store(client)
		updates = append(updates, update)
		flows[update] = true
	}
	parent.stateLock.Lock()
	defer parent.stateLock.Unlock()
	if parent.clientUpdates == nil {
		parent.clientUpdates = map[*multiClientChannel]map[*multiClientChannelUpdate]bool{}
	}
	parent.clientUpdates[client] = flows
	return client, updates
}

// The trace's removal on a real multi client with the mobile policy's 16-slot
// queue: an exit carrying 59 tcp flows is removed while the app's consumer
// holds the worker on the first reset. The removal does not wait, drops no
// reset, and once the consumer lets go every flow gets its reset.
// Before, every reset past the queue's free slots was dropped: 42 of 59.
func TestMultiClientRemovalTeardownUnderAFullQueueDropsNoReset(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const flowCount = 59
	settings := DefaultMultiClientSettings()
	settings.Log = NewNoopLogger()
	// the sdk's mobile memory policy sizes the queue to the sequence buffers
	settings.RemovalReceiveQueueSize = 16
	settings.ProviderProbe = false
	settings.HeartbeatInterval = 0

	consumerHeld := make(chan struct{})
	release := make(chan struct{})
	resets := make(chan *IpPath, 2*flowCount)
	held := false
	multi := NewRemoteUserNatMultiClient(
		ctx,
		&testingEmptyMultiClientGenerator{},
		func(source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte) {
			// the app's consumer is busy with the first reset until released
			if !held {
				held = true
				close(consumerHeld)
				<-release
			}
			if path, err := ParseIpPath(packet); err == nil && path.Rst {
				resets <- path
			}
		},
		protocol.ProvideMode_Network,
		settings,
	)
	defer multi.Close()

	client, updates := removalTeardownTestExit(ctx, multi, flowCount)
	removed := make(chan struct{})
	go func() {
		defer close(removed)
		multi.removeClient(client)
	}()
	select {
	case <-removed:
	case <-time.After(30 * time.Second):
		t.Fatal("the removal waited on the app's consumer")
	}
	select {
	case <-consumerHeld:
	case <-time.After(30 * time.Second):
		t.Fatal("the removal receive worker delivered nothing")
	}
	if drops := multi.removalReceiveDropCount.Load(); drops != 0 {
		t.Fatalf("the removal dropped %d of %d resets while the worker was delivering", drops, flowCount)
	}

	close(release)
	unreset := map[int]bool{}
	for _, update := range updates {
		unreset[update.ipPath.SourcePort] = true
	}
	for i := range flowCount {
		select {
		case path := <-resets:
			// a reset toward the source of one of the flows, once
			if !unreset[path.DestinationPort] || path.SourcePort != 443 {
				t.Fatalf("reset %d is for %d->%d, which is no flow still waiting for one", i, path.SourcePort, path.DestinationPort)
			}
			delete(unreset, path.DestinationPort)
		case <-time.After(30 * time.Second):
			t.Fatalf("%d of %d resets reached the app", i, flowCount)
		}
	}
	if drops := multi.removalReceiveDropCount.Load(); drops != 0 {
		t.Errorf("%d resets were dropped", drops)
	}
	multi.removalTeardownLock.Lock()
	backlog, backlogCap := len(multi.removalTeardownBacklog), cap(multi.removalTeardownBacklog)
	multi.removalTeardownLock.Unlock()
	if backlog != 0 || backlogCap != 0 {
		t.Errorf("the drained backlog holds %d packets in an array of %d", backlog, backlogCap)
	}
}

// The bound. With nothing draining the queue, a removal of a large flow table
// keeps the queue's capacity and the backlog's, drops every reset past them and
// counts each, and lets no fake time pass: it never waits.
func TestMultiClientRemovalTeardownBacklogIsBoundedAndCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const queueSize = 2
		const backlogSize = 5
		const flowCount = 4096
		settings := DefaultMultiClientSettings()
		settings.RemovalTeardownBacklogSize = backlogSize
		multi := &RemoteUserNatMultiClient{
			ctx:                 ctx,
			log:                 NewNoopLogger(),
			settings:            settings,
			removalReceiveQueue: make(chan receivePacket, queueSize),
			removalTeardownWake: make(chan struct{}, 1),
		}
		client, updates := removalTeardownTestExit(ctx, multi, flowCount)

		start := time.Now()
		multi.removeClient(client)
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("the removal let %s of fake time pass, want none: it waited for the worker", waited)
		}
		for _, update := range updates {
			if update.client.Load() != nil {
				t.Fatal("the removal did not clear every flow association")
			}
		}
		AssertEqual(t, len(multi.removalReceiveQueue), queueSize)
		multi.removalTeardownLock.Lock()
		backlog := len(multi.removalTeardownBacklog)
		multi.removalTeardownLock.Unlock()
		AssertEqual(t, backlog, backlogSize)
		AssertEqual(t, multi.removalReceiveDropCount.Load(), uint64(flowCount-queueSize-backlogSize))

		// a non-positive size turns the backlog off: a full queue drops
		settings.RemovalTeardownBacklogSize = 0
		off := &RemoteUserNatMultiClient{
			ctx:                 ctx,
			log:                 NewNoopLogger(),
			settings:            settings,
			removalReceiveQueue: make(chan receivePacket, queueSize),
			removalTeardownWake: make(chan struct{}, 1),
		}
		offClient, _ := removalTeardownTestExit(ctx, off, 16)
		off.removeClient(offClient)
		AssertEqual(t, len(off.removalTeardownBacklog), 0)
		AssertEqual(t, off.removalReceiveDropCount.Load(), uint64(16-queueSize))
	})
}

// The default holds the trace's bursts beside the mobile policy's 16 slots.
func TestMultiClientRemovalTeardownBacklogDefault(t *testing.T) {
	settings := DefaultMultiClientSettings()
	if settings.RemovalTeardownBacklogSize < 59 {
		t.Errorf("RemovalTeardownBacklogSize = %d, want room for a 59-flow teardown", settings.RemovalTeardownBacklogSize)
	}
}
