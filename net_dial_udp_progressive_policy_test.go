// The translated H3 modes dial every family on every port, as they come, while
// pins, custom resolvers and injected endpoints retain their existing policy
// rather than joining DNS races.
package connect

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// One translated carrier's plan while the family its host's other address is
// of is still pending: the first family's address on each port at once, and
// the late family's on the same ports after it. The plan kept the first
// family alone, so a carrier whose first family the network blackholes never
// dialed the other.
func checkH3DohTranslatedCarrier(t *testing.T, mode TransportMode, readyIpv6 bool, alt bool) {
	t.Helper()
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		cache, readyAddr := newDohFirstAnswerCache(readyIpv6)
		defer cache.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		transport := newH3DohProgressTransport(ctx, cache)
		transport.settings.DnsPumpHost = "first-answer.example"
		ports := []int{DefaultDnsPort}
		if alt {
			transport.settings.AltUrl = "https://first-answer.example"
			ports = []int{DefaultDnsPort, DefaultWhodisPort}
		}
		type outcome struct {
			addrs   []*net.UDPAddr
			pending *udpDialCandidateSource
			err     error
		}
		done := make(chan outcome, 1)
		go func() {
			addrs, _, source, err := transport.h3DialCandidatesProgressive(ctx, mode, "first-answer.example")
			done <- outcome{addrs: addrs, pending: source, err: err}
		}()
		started := time.Now()
		synctest.Wait()
		var result outcome
		select {
		case result = <-done:
		default:
			t.Error("translated H3 waited for a pending DNS family")
			cancel()
			result = <-done
		}
		defer result.pending.close()
		if result.err != nil || result.pending == nil || len(result.addrs) != len(ports) {
			t.Errorf("translated H3 first family: addrs=%v late family kept=%t error=%v", result.addrs, result.pending != nil, result.err)
			return
		}
		if !time.Now().Equal(started) {
			t.Errorf("translated H3 consumed a timer: %s", time.Since(started))
		}
		lateType, lateAddr := "AAAA", netip.MustParseAddr("2001:db8::93")
		if readyIpv6 {
			lateType, lateAddr = "A", netip.MustParseAddr("192.0.2.93")
		}
		cache.stateLock.Lock()
		flight := cache.inflight[NewDohKey(lateType, "first-answer.example")]
		cache.stateLock.Unlock()
		flight.addrs = []netip.Addr{lateAddr}
		flight.authoritative = true
		close(flight.done)
		all := result.pending.appendReady(result.addrs, <-result.pending.resultChannel())
		want := []*net.UDPAddr{}
		for _, addr := range []netip.Addr{readyAddr, lateAddr} {
			for _, port := range ports {
				want = append(want, &net.UDPAddr{IP: net.IP(addr.AsSlice()), Port: port})
			}
		}
		if len(all) != len(want) {
			t.Fatalf("translated H3 dials %v, want %v", all, want)
		}
		for i := range want {
			if all[i].String() != want[i].String() {
				t.Errorf("translated H3 candidate %d is %s, want %s", i, all[i], want[i])
			}
		}
	})
}

func TestH3DohTranslatedDnsIpv4(t *testing.T) {
	checkH3DohTranslatedCarrier(t, TransportModeH3Dns, false, false)
}

func TestH3DohTranslatedDnsIpv6(t *testing.T) {
	checkH3DohTranslatedCarrier(t, TransportModeH3Dns, true, false)
}

func TestH3DohTranslatedDnsPumpIpv4(t *testing.T) {
	checkH3DohTranslatedCarrier(t, TransportModeH3DnsPump, false, false)
}

func TestH3DohTranslatedDnsPumpIpv6(t *testing.T) {
	checkH3DohTranslatedCarrier(t, TransportModeH3DnsPump, true, false)
}

func TestH3DohTranslatedAltIpv4(t *testing.T) {
	checkH3DohTranslatedCarrier(t, TransportModeH3Dns, false, true)
}

func TestH3DohTranslatedAltIpv6(t *testing.T) {
	checkH3DohTranslatedCarrier(t, TransportModeH3Dns, true, true)
}

// An injected endpoint is one socket with its own routing: its translated
// carrier dials one address, on each of its ports, and waits for no family.
func TestH3DohTranslatedInjectedEndpointDialsOneAddress(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		cache, readyAddr := newDohFirstAnswerCache(false)
		defer cache.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		transport := newH3DohProgressTransport(ctx, cache)
		transport.settings.AltUrl = "https://first-answer.example"
		transport.settings.H3PacketConnFactory = func(context.Context) (net.PacketConn, error) {
			return nil, errors.New("synthetic endpoint refusal")
		}
		addrs, _, pending, err := transport.h3DialCandidatesProgressive(ctx, TransportModeH3Dns, "first-answer.example")
		if err != nil || pending != nil || len(addrs) != 2 {
			pending.close()
			t.Fatalf("injected endpoint: addrs=%v late family kept=%t error=%v", addrs, pending != nil, err)
		}
		for i, port := range []int{DefaultDnsPort, DefaultWhodisPort} {
			if addrs[i].Port != port || !addrs[i].IP.Equal(net.IP(readyAddr.AsSlice())) {
				t.Errorf("injected endpoint candidate %d is %s", i, addrs[i])
			}
		}
	})
}

// A pinned carrier resolves only its configured family; a pending sibling
// is neither needed nor inherited as a streaming fallback.
func TestUdpProgressivePinnedPolicyRetainsSingleFamily(t *testing.T) {
	cache, readyAddr := newDohFirstAnswerCache(false)
	defer cache.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	transport := newH3DohProgressTransport(ctx, cache)
	addrs, pending, err := transport.clientStrategy.startControlUdpCandidates(ctx, "first-answer.example:1443", 4)
	defer pending.close()
	if err != nil || len(addrs) != 1 || !addrs[0].IP.Equal(net.IP(readyAddr.AsSlice())) || pending != nil {
		t.Fatalf("pinned policy changed: addrs=%v pending=%v error=%v", addrs, pending != nil, err)
	}
	if _, source, err := transport.clientStrategy.startControlUdpCandidates(ctx, "192.0.2.140:1443", 6); err == nil || source != nil {
		source.close()
		t.Fatal("pinned policy accepted a contradictory literal")
	}
}

// An explicitly installed ordinary resolver remains authoritative. Its dial
// is intercepted, so this test cannot query any configured or public server.
func TestUdpProgressiveCustomResolverRetainsAuthority(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var calls atomic.Int64
	settings := DefaultClientStrategySettings()
	settings.ConnectSettings.Resolver = &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			calls.Add(1)
			return nil, errors.New("synthetic custom resolver refusal")
		},
	}
	strategy := &ClientStrategy{ctx: ctx, settings: settings}
	addrs, pending, err := strategy.startControlUdpCandidates(ctx, "custom-resolver.example.:1443", 0)
	defer pending.close()
	if err == nil || len(addrs) != 0 || pending != nil || calls.Load() == 0 {
		t.Fatalf("custom resolver policy bypassed: calls=%d addresses=%d pending=%v error=%v", calls.Load(), len(addrs), pending != nil, err)
	}
}
