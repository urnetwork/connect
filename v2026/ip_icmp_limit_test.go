package connect

// The echo limit (ip_icmp_limit.go) on its clock, then where it stands: in a
// provider's nat, per source over both families and every shard, and at the
// multi client's send, for a packet and a packet group.

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/urnetwork/connect/v2026/protocol"
)

// An echo backend that takes every request and never reads a reply.
type silentEcho struct {
	ctx context.Context
}

func (self *silentEcho) WriteEcho(time.Time, int, uint16, []byte) error { return nil }

func (self *silentEcho) ReadEcho(time.Time) (uint16, []byte, error) {
	<-self.ctx.Done()
	return 0, nil, net.ErrClosed
}

func (self *silentEcho) Close() {}

func icmpLimitTestTarget(i int) net.IP {
	return net.IPv4(8, 8, byte(i/256), byte(i%256))
}

// Pings count targets from first on once each, and returns how many left.
func icmpLimitTestWalk(limiter *icmpEchoLimiter, sourceId Id, first int, count int) int {
	allowedCount := 0
	for i := first; i < first+count; i += 1 {
		if limiter.allow(sourceId, icmpLimitTestTarget(i), 1) {
			allowedCount += 1
		}
	}
	return allowedCount
}

// A walk over a range gets the burst, then one target each interval, however
// fast it goes and however long it lasts.
func TestIcmpEchoLimitSlowsAWalk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultIcmpEchoLimitSettings()
		if settings.TargetBurst != 64 || settings.TargetInterval != 3*time.Second {
			t.Fatalf("burst %d, one more each %s", settings.TargetBurst, settings.TargetInterval)
		}
		limiter := newIcmpEchoLimiter(settings)
		sourceId := NewId()
		if count := icmpLimitTestWalk(limiter, sourceId, 0, 90); count != 64 {
			t.Fatalf("%d of 90 targets at once, want 64", count)
		}
		next := 90
		time.Sleep(settings.TargetInterval)
		if count := icmpLimitTestWalk(limiter, sourceId, next, 50); count != 1 {
			t.Fatalf("%d more targets after one interval, want 1", count)
		}
		next += 50
		// an hour at ten new targets a second
		allowedCount := 0
		for range 36000 {
			time.Sleep(100 * time.Millisecond)
			allowedCount += icmpLimitTestWalk(limiter, sourceId, next%65536, 1)
			next += 1
		}
		if allowedCount < 1190 || 1210 < allowedCount {
			t.Errorf("%d targets in an hour, want about 1200", allowedCount)
		}
		// after a rest the burst is whole again
		time.Sleep(time.Duration(settings.TargetBurst) * settings.TargetInterval)
		if count := icmpLimitTestWalk(limiter, sourceId, 40000, 90); count != 64 {
			t.Errorf("%d targets after a rest, want 64", count)
		}
	})
}

// What a person does with ping is never held up: a day of one ping command, a
// monitor over many hosts, a traceroute, a second identifier to the same host.
func TestIcmpEchoLimitLeavesOrdinaryPingsAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := newIcmpEchoLimiter(DefaultIcmpEchoLimitSettings())
		sourceId := NewId()
		for second := range 3600 {
			if !limiter.allow(sourceId, icmpLimitTestTarget(1), 1) {
				t.Fatalf("a ping each second was held up at second %d", second)
			}
			if second%60 == 0 {
				// 40 hosts each minute
				if count := icmpLimitTestWalk(limiter, sourceId, 100, 40); count != 40 {
					t.Fatalf("a monitor lost %d of 40 hosts at second %d", 40-count, second)
				}
			}
			if second%600 == 0 {
				for range 30 {
					if !limiter.allow(sourceId, icmpLimitTestTarget(2), 1) {
						t.Fatal("a traceroute was held up")
					}
				}
			}
			time.Sleep(time.Second)
		}
	})
}

// A flood at one target is held to the echo rate, and refused echoes cost the
// source nothing: a normal ping works right after.
func TestIcmpEchoLimitHoldsAFlood(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := newIcmpEchoLimiter(DefaultIcmpEchoLimitSettings())
		sourceId := NewId()
		allowedCount := 0
		for range 10000 {
			if limiter.allow(sourceId, icmpLimitTestTarget(1), 1) {
				allowedCount += 1
			}
			time.Sleep(time.Millisecond)
		}
		// 100 at once, then 50 a second for 10 seconds
		if allowedCount < 595 || 605 < allowedCount {
			t.Errorf("%d echoes in 10 seconds, want about 600", allowedCount)
		}
		time.Sleep(time.Second)
		if !limiter.allow(sourceId, icmpLimitTestTarget(1), 1) {
			t.Error("a second after the flood the target is still refused")
		}
	})
}

// Each source has its own allowance, over both families. Private targets are
// the user's own business, and nil settings limit nothing.
func TestIcmpEchoLimitCountsPublicTargetsPerSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := newIcmpEchoLimiter(DefaultIcmpEchoLimitSettings())
		walkerId := NewId()
		icmpLimitTestWalk(limiter, walkerId, 0, 100)
		if limiter.allow(walkerId, net.ParseIP("2606:4700:4700::1111"), 1) {
			t.Error("the other family has an allowance of its own")
		}
		if !limiter.allow(NewId(), icmpLimitTestTarget(1), 1) {
			t.Error("one source used up another's allowance")
		}
		for i := range 254 {
			if !limiter.allow(walkerId, net.IPv4(192, 168, 1, byte(i)), 1) {
				t.Fatalf("the user's own network was limited at host %d", i)
			}
		}
		if count := icmpLimitTestWalk(newIcmpEchoLimiter(nil), walkerId, 0, 1000); count != 1000 {
			t.Errorf("without a limit %d of 1000 left", count)
		}
	})
}

// The state is bounded: the sources and each one's targets, however many come.
// A quiet source is forgotten once its burst would be whole anyway.
func TestIcmpEchoLimitStateIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultIcmpEchoLimitSettings()
		settings.SourceMemoryCount = 16
		settings.TargetMemoryCount = 8
		limiter := newIcmpEchoLimiter(settings)
		for i := range 100 {
			sourceId := NewId()
			icmpLimitTestWalk(limiter, sourceId, i, 40)
			if count := len(limiter.sources[sourceId].targets); count != settings.TargetMemoryCount {
				t.Fatalf("%d targets remembered, want %d", count, settings.TargetMemoryCount)
			}
			if settings.SourceMemoryCount < len(limiter.sources) {
				t.Fatalf("%d sources remembered, want at most %d", len(limiter.sources), settings.SourceMemoryCount)
			}
			time.Sleep(time.Second)
		}
		time.Sleep(2 * time.Duration(settings.TargetBurst) * settings.TargetInterval)
		limiter.allow(NewId(), icmpLimitTestTarget(1), 1)
		if len(limiter.sources) != 1 {
			t.Errorf("%d sources remembered after a rest, want 1", len(limiter.sources))
		}
	})
}

// What the limit remembers stays small beside the memory target it is sized
// for, counted with every source it may hold at every target it may hold. A
// source still remembers well more targets than it may ping at once, so a
// monitor over that many hosts stays free.
func TestIcmpEchoLimitStateFitsItsMemoryTarget(t *testing.T) {
	for _, c := range []struct {
		memoryTargetByteCount ByteCount
		maxByteCount          ByteCount
	}{
		{memoryTargetByteCount: mib(16), maxByteCount: kib(256)},
		{memoryTargetByteCount: mib(32), maxByteCount: kib(256)},
		{memoryTargetByteCount: mib(64), maxByteCount: mib(1)},
		// no target
		{memoryTargetByteCount: 0, maxByteCount: mib(1)},
	} {
		t.Run(fmt.Sprintf("%d MiB", c.memoryTargetByteCount/mib(1)), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				settings := defaultIcmpEchoLimitSettingsWithMemoryTarget(c.memoryTargetByteCount)
				if settings.TargetMemoryCount < 2*settings.TargetBurst {
					t.Errorf("a source remembers %d targets, and may ping %d at once", settings.TargetMemoryCount, settings.TargetBurst)
				}
				limiter := newIcmpEchoLimiter(settings)
				sourceIds := make([]Id, settings.SourceMemoryCount)
				for i := range sourceIds {
					sourceIds[i] = NewId()
				}
				for i := range settings.TargetMemoryCount {
					for _, sourceId := range sourceIds {
						if !limiter.allow(sourceId, icmpLimitTestTarget(i), 1) {
							t.Fatalf("target %d was refused", i)
						}
					}
					time.Sleep(settings.TargetInterval)
				}
				byteCount := ByteCount(0)
				for _, source := range limiter.sources {
					byteCount += ByteCount(unsafe.Sizeof(Id{})) + ByteCount(unsafe.Sizeof(*source)) +
						ByteCount(cap(source.targets))*ByteCount(unsafe.Sizeof(icmpEchoTarget{}))
				}
				if len(limiter.sources) != settings.SourceMemoryCount || c.maxByteCount < byteCount {
					t.Errorf("at a target of %d MiB, %d sources of %d targets hold %d bytes, want at most %d",
						c.memoryTargetByteCount/mib(1), len(limiter.sources), settings.TargetMemoryCount, byteCount, c.maxByteCount)
				}
			})
		})
	}
}

// A provider's nat opens sockets for a walker's burst only, on every shard
// together, and still serves another client. It holds a flood at one target to
// the echo burst, and beside both it drops none of a person's pings. Every
// provider profile carries the limit.
func TestProviderNatHoldsASourceToTheEchoLimit(t *testing.T) {
	// the shared pools start their workers outside the bubble
	MessagePoolReturn(MessagePoolGet(1))
	for _, profile := range []struct {
		name     string
		settings func() *LocalUserNatSettings
	}{
		{"default", DefaultLocalUserNatSettings},
		{"provider", DefaultProviderLocalUserNatSettings},
		{"provider with a memory target", func() *LocalUserNatSettings {
			return DefaultProviderLocalUserNatSettingsWithMemoryTarget(mib(64))
		}},
	} {
		t.Run(profile.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				settings := profile.settings()
				settings.Log = NewNoopLogger()
				settings.SendShardCount = 4
				settings.IcmpBufferSettings.UserLimit = 0
				settings.IcmpBufferSettings.GlobalLimit = 0
				var egressCount atomic.Int64
				settings.IcmpBufferSettings.newEgressForTest = func(ctx context.Context, _ int, _ net.IP, _ *IcmpBufferSettings) (icmpEgress, error) {
					egressCount.Add(1)
					return &silentEcho{ctx: ctx}, nil
				}
				nat := NewLocalUserNat(ctx, "echo-limit", settings)
				defer nat.CloseAndWait(context.Background())
				defer cancel()

				ping := func(source TransferPath, target int, sequence int) {
					var packet []byte
					if target%2 == 0 {
						packet = testingIcmp4EchoPacket("10.0.0.1", icmpLimitTestTarget(target).String(), target+1, sequence, []byte("ping"))
					} else {
						packet = testingIcmp6EchoPacket("fd00::1", fmt.Sprintf("2606:4700:4700::%x", target+1), target+1, sequence, []byte("ping"))
					}
					packet = MessagePoolCopy(packet)
					if !nat.SendPacket(source, protocol.ProvideMode_Public, packet, -1) {
						MessagePoolReturn(packet)
						t.Fatal("the nat refused a packet at its queue")
					}
					synctest.Wait()
				}
				walk := func(source TransferPath, count int) {
					for i := range count {
						ping(source, i, 1)
					}
				}
				walker := SourceId(NewId())
				walk(walker, 254)
				if count := egressCount.Load(); count != 64 {
					t.Errorf("a walk over 254 targets opened %d echo sockets, want 64", count)
				}
				if count := nat.FlowStats().IcmpEchoLimitDropCount; count != 254-64 {
					t.Errorf("%d echoes counted as over the limit, want %d", count, 254-64)
				}
				walk(SourceId(NewId()), 10)
				if count := egressCount.Load(); count != 64+10 {
					t.Errorf("another client opened %d echo sockets, want 10", count-64)
				}

				flooder := SourceId(NewId())
				before := nat.FlowStats().IcmpEchoLimitDropCount
				for sequence := range 300 {
					ping(flooder, 1, sequence)
				}
				if count := nat.FlowStats().IcmpEchoLimitDropCount - before; count != 300-100 {
					t.Errorf("%d of 300 echoes at once were over the limit, want %d", count, 300-100)
				}

				// a person pings three hosts, one echo each second, while the
				// others are over their limits
				person := SourceId(NewId())
				before = nat.FlowStats().IcmpEchoLimitDropCount
				for second := range 120 {
					ping(person, second%3, second)
					time.Sleep(time.Second)
				}
				if count := nat.FlowStats().IcmpEchoLimitDropCount - before; count != 0 {
					t.Errorf("%d of a person's 120 pings were dropped, want none", count)
				}
			})
		})
	}
}

// The multi client holds itself to the limit before any provider sees the
// echo, for a packet and for a packet group: to the burst of new targets and
// to the burst of echoes. It drops none of a person's pings.
func TestMultiClientHoldsItselfToTheEchoLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultMultiClientSettings()
		settings.EnableIcmp = true
		client := &RemoteUserNatMultiClient{
			ctx:             t.Context(),
			log:             NewNoopLogger(),
			settings:        settings,
			icmpEchoLimiter: newIcmpEchoLimiter(settings.IcmpEchoLimit),
			securityPolicy:  &failingEgressSecurityPolicy{stats: DefaultSecurityPolicyStatsCollector()},
			// what a group needs on its way to the policy, with the states below
			blockActionCollector: newBlockActionCollector(16, NewNoopLogger()),
		}
		client.blockActionState.Store(&blockActionState{})
		client.blockActionIgnoreState.Store(&blockActionIgnoreState{})
		client.config.Store(&multiClientConfig{})
		for i := range 254 {
			packet := testingIcmp4EchoPacket("10.0.0.1", icmpLimitTestTarget(i).String(), 7, i, []byte("ping"))
			client.SendPacket(TransferPath{}, protocol.ProvideMode_Network, packet, 0)
		}
		// the policy fails, so what reaches it has passed the limit
		if count := client.sendPolicyDropCount.Load(); count != 64 {
			t.Errorf("%d of 254 targets passed the limit, want 64", count)
		}
		if count := client.sendIcmpLimitDropCount.Load(); count != 254-64 {
			t.Errorf("%d echoes counted as over the limit, want %d", count, 254-64)
		}
		group := requireGroupTestPacketGroup(t, testingIcmp4EchoPacket("10.0.0.1", icmpLimitTestTarget(300).String(), 7, 1, []byte("ping")))
		before := client.sendPolicyDropCount.Load()
		client.sendPacketGroup(TransferPath{}, protocol.ProvideMode_Network, group, 0)
		if client.sendPolicyDropCount.Load() != before {
			t.Error("a group to a new target passed the limit")
		}
		if count := client.sendIcmpLimitDropCount.Load(); count != 254-64+1 {
			t.Errorf("the group was not counted as over the limit: %d", count)
		}

		// the echoes that pass the limit of count to one target, one each
		// interval
		ping := func(target int, count int, interval time.Duration) int64 {
			before := client.sendPolicyDropCount.Load()
			for i := range count {
				packet := testingIcmp4EchoPacket("10.0.0.1", icmpLimitTestTarget(target).String(), 7, i, []byte("ping"))
				client.SendPacket(TransferPath{}, protocol.ProvideMode_Network, packet, 0)
				time.Sleep(interval)
			}
			return int64(client.sendPolicyDropCount.Load() - before)
		}
		rest := time.Duration(settings.IcmpEchoLimit.TargetBurst) * settings.IcmpEchoLimit.TargetInterval
		time.Sleep(rest)
		if count := ping(1, 300, 0); count != 100 {
			t.Errorf("%d of 300 echoes at once passed the limit, want 100", count)
		}
		time.Sleep(rest)
		for target := range 3 {
			if count := ping(target, 60, time.Second); count != 60 {
				t.Errorf("%d of a person's 60 pings to host %d passed the limit, want all", count, target)
			}
		}
	})
}

// Every default multi client has the limit, so nothing turns pings on without
// it.
func TestMultiClientDefaultsLimitEchoes(t *testing.T) {
	limit := DefaultMultiClientSettings().IcmpEchoLimit
	if limit == nil || limit.TargetBurst <= 0 || limit.TargetInterval <= 0 || limit.EchoBurst <= 0 || limit.EchoInterval <= 0 {
		t.Fatalf("the default echo limit is %+v", limit)
	}
}
