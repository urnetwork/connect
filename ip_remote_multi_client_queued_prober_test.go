package connect

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestProberSkipsQueuedProviderQualifiedByTraffic(t *testing.T) {
	// Initialize the process-wide pool worker outside the synctest bubble.
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		parent, _, _ := probeTestParent(t)
		parent.ctx = ctx
		parent.log = NewNoopLogger()
		parent.proberWake = make(chan struct{}, 1)
		parent.settings.ProviderProbe = true
		parent.settings.ProbeSampleHostCount = 4
		parent.settings.ProberJoinDelay = time.Millisecond
		parent.settings.ProberScanMaxInterval = time.Hour
		window := &multiClientWindow{clients: map[Id]*multiClientChannel{}}
		parent.windows = map[WindowType]*multiClientWindow{WindowTypeQuality: window}

		clientCancels := map[*multiClientChannel]context.CancelFunc{}
		for range parent.settings.ProberConcurrency + 2 {
			client := probeTestChannel(parent.settings)
			client.args.ClientId = NewId()
			client.args.Destination = RequireMultiHopId(NewId())
			client.qualificationRefreshFunc = parent.recordProbePass
			clientCtx, cancelClient := context.WithCancel(ctx)
			client.ctx = clientCtx
			clientCancels[client] = cancelClient
			window.clients[client.args.ClientId] = client
		}
		activeProbers := func() map[*multiClientChannel]bool {
			parent.stateLock.Lock()
			defer parent.stateLock.Unlock()
			active := map[*multiClientChannel]bool{}
			for _, update := range parent.ip4PathUpdates {
				if update.isProbe() && update.ipPath.Protocol == IpProtocolUdp {
					active[update.client.Load()] = true
				}
			}
			for _, update := range parent.ip6PathUpdates {
				if update.isProbe() && update.ipPath.Protocol == IpProtocolUdp {
					active[update.client.Load()] = true
				}
			}
			return active
		}

		stop := startProberForTest(parent, cancel)
		defer func() {
			stop()
			synctest.Wait()
		}()
		parent.wakeProber()
		time.Sleep(parent.settings.ProberJoinDelay)
		synctest.Wait()
		active := activeProbers()
		if len(active) != parent.settings.ProberConcurrency {
			t.Fatalf("probe workers held by %d providers, want %d", len(active), parent.settings.ProberConcurrency)
		}
		waiting := []*multiClientChannel{}
		for client := range clientCancels {
			if !active[client] {
				waiting = append(waiting, client)
			}
		}
		if len(waiting) != 2 {
			t.Fatalf("wanted two queued providers, got %d", len(waiting))
		}
		qualified, unqualified := waiting[0], waiting[1]
		qualified.addReceiveAck(1440)
		_, qualifiedAt, _ := parent.qualificationSnapshot(qualified.probeDestination())
		_, unqualifiedAt, _ := parent.qualificationSnapshot(unqualified.probeDestination())
		if qualifiedAt.IsZero() || !unqualifiedAt.IsZero() {
			t.Fatal("receive did not qualify only the selected waiting provider")
		}

		for client := range active {
			clientCancels[client]()
		}
		synctest.Wait()
		active = activeProbers()
		if !active[unqualified] {
			t.Fatal("queued provider that still needed a probe did not start")
		}
		if active[qualified] {
			t.Fatal("QUEUED_PROBE_STARTED_AFTER_TRAFFIC_QUALIFIED_PROVIDER")
		}
	})
}
