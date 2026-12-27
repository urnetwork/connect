// Held routing, native query ownership and the datagram wire limit.
package connect

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Both transports must be classified before an explicit or learned local route.
func TestSplitBypassHeldDnsBeforeLocalRoute(t *testing.T) {
	bypass := testingSplitBypass(t, newTestingNativeResolver())
	overrides := testingSplitBypassOverrides()
	overrides[0].Hosts = append(overrides[0].Hosts, "2001:db8:1::/64")
	bypass.SetBlockActionOverrides(overrides)
	for _, c := range []struct {
		version                   int
		source, explicit, learned string
		question                  dnsmessage.Type
	}{
		{version: 4, source: "203.0.113.1", explicit: "198.51.100.7", learned: "192.0.2.10", question: dnsmessage.TypeA},
		{version: 6, source: "2001:db8:2::1", explicit: "2001:db8:1::7", learned: "2001:db8::10", question: dnsmessage.TypeAAAA},
	} {
		for _, destination := range []string{c.explicit, c.learned} {
			path := &IpPath{Version: c.version, SourceIp: net.ParseIP(c.source), SourcePort: 40001, DestinationIp: net.ParseIP(destination), DestinationPort: 53, Protocol: IpProtocolTcp}
			delivered := make(chan []byte, 1)
			check := func(packet []byte, want SplitBypassHeldRoute) {
				t.Helper()
				got := bypass.ClassifyHeld(TransferPath{}, protocol.ProvideMode_Network, packet, func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, reply []byte) {
					delivered <- slices.Clone(reply)
				})
				if got != want {
					t.Fatalf("%s %v port %d route %v, want %v", destination, path.Protocol, path.DestinationPort, got, want)
				}
			}
			check(ipOosTcpPacketSequence(path, tcpFlagSyn, 1, nil), SplitBypassHeldDrop)
			path.DestinationPort = 443
			check(ipOosTcpPacketSequence(path, tcpFlagSyn, 1, nil), SplitBypassHeldLocal)
			path.Protocol, path.DestinationPort = IpProtocolUdp, 53
			check(ipOosPacket(path, testingDnsClientQuery(t, "tunnel.example.", c.question, 1, false)), SplitBypassHeldDrop)
			check(ipOosPacket(path, testingDnsClientQuery(t, "bypass.example.", c.question, 2, false)), SplitBypassHeldClaimed)
			_, addrs, _ := testingDnsReplyAddrs(t, <-delivered)
			if len(addrs) != 1 || addrs[0].String() != c.learned {
				t.Fatalf("unexpected native answer %v", addrs)
			}
		}
	}
}

// The last address must fit in full, including the question. Both reverse
// indexes must describe the exact answer sent to the client.
func TestSplitBypassNativeDatagramSize(t *testing.T) {
	for _, c := range []struct {
		question           dnsmessage.Type
		first              string
		count, recordBytes int
	}{
		{question: dnsmessage.TypeAAAA, first: "2001:db8::1", count: 16, recordBytes: 28},
		{question: dnsmessage.TypeA, first: "192.0.2.1", count: 28, recordBytes: 16},
	} {
		for _, extra := range []int{0, 1} {
			const suffix = ".bypass.example"
			// The root and label lengths cost two bytes beyond the dotted name.
			domain := strings.Repeat("a", 512-12-4-2-c.count*c.recordBytes-len(suffix)+extra) + suffix
			var addrs []netip.Addr
			addr := netip.MustParseAddr(c.first)
			for range c.count + 1 {
				addrs = append(addrs, addr)
				addr = addr.Next()
			}
			settings := DefaultSplitBypassSettings()
			settings.MaxNativeAnswerAddrs = c.count
			settings.NativeLookup = func(context.Context, string, string) ([]netip.Addr, error) { return addrs, nil }
			bypass := NewSplitBypass(t.Context(), settings)
			t.Cleanup(bypass.Close)
			bypass.SetBlockActionOverrides(testingSplitBypassOverrides())
			mux, rec := testingSplitBypassMux(t, bypass)
			query := testingDnsClientQuery(t, domain+".", c.question, 1, false)
			response := testingDnsUdpExchange(t, mux, rec, query)
			_, got, _ := testingDnsReplyAddrs(t, rec.receivedPackets()[0])
			want := addrs[:c.count-extra]
			if len(response) != 512+extra-extra*c.recordBytes || !slices.Equal(got, want) {
				t.Fatalf("%v extra %d got %d bytes and %v", c.question, extra, len(response), got)
			}
			for _, addr := range addrs {
				answered := slices.Contains(want, addr)
				if slices.Contains(mux.ServerNames(addr.String()), domain) != answered || bypass.routesLocally(addr) != answered {
					t.Fatalf("%v name learned inconsistently, answered=%v", addr, answered)
				}
			}
			// Stream answers retain their configured count.
			var message dnsmessage.Message
			if err := message.Unpack(mux.resolveDnsTcpQuery(query)); err != nil || len(message.Answers) != c.count {
				t.Fatalf("stream reply %+v, %v", message, err)
			}
		}
	}
}

// Occupy the device's sole slot with each transport in turn. Neither owner
// may finish its join until the resolver releases the canceled query.
func TestSplitBypassNativeSharedAdmissionAndJoin(t *testing.T) {
	for _, tcpFirst := range []bool{false, true} {
		for _, closeMux := range []bool{false, true} {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			entered := make(chan struct{})
			canceled := make(chan struct{})
			release := make(chan struct{})
			settings := DefaultSplitBypassSettings()
			settings.MaxInflightNativeLookups = 1
			settings.NativeLookupTimeout = 0
			settings.NativeLookup = func(lookupCtx context.Context, network, host string) ([]netip.Addr, error) {
				if host == "bypass.example" {
					close(entered)
					<-lookupCtx.Done()
					close(canceled)
					<-release
				}
				return []netip.Addr{netip.MustParseAddr("192.0.2.10")}, nil
			}
			bypass := NewSplitBypass(t.Context(), settings)
			t.Cleanup(bypass.Close)
			bypass.SetBlockActionOverrides(testingSplitBypassOverrides())
			mux, rec := testingSplitBypassMux(t, bypass)
			sendUdp := func(name string) {
				t.Helper()
				if !mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, dnsQueryPacketTyped(t, name, dnsmessage.TypeA, 1), 0) {
					t.Fatal("native datagram was not claimed")
				}
			}
			tcpResult := make(chan []byte, 1)
			if tcpFirst {
				query := testingDnsClientQuery(t, "bypass.example.", dnsmessage.TypeA, 2, false)
				go func() { tcpResult <- mux.resolveDnsTcpQuery(query) }()
			} else {
				sendUdp("bypass.example.")
			}
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("resolver did not start")
			}
			if tcpFirst {
				sendUdp("other.bypass.example.")
			} else if reply := mux.resolveDnsTcpQuery(testingDnsClientQuery(t, "other.bypass.example.", dnsmessage.TypeA, 2, false)); reply != nil {
				t.Fatal("stream query started with no slot")
			}
			if stats := bypass.Stats(); stats.NativeLookupCount != 1 || stats.NativeRefusedCount != 1 {
				t.Fatalf("tcp first %v, unexpected admission %+v", tcpFirst, stats)
			}
			join := bypass.CloseAndWait
			owner := bypass.lookups
			if closeMux {
				mux.Close()
				join = mux.WaitForPump
				owner = mux.nativeLookups
			} else {
				bypass.Close()
			}
			select {
			case <-canceled:
			case <-ctx.Done():
				t.Fatalf("resolver still live with tcp first %v, mux closed %v", tcpFirst, closeMux)
			}
			select {
			case <-owner.Done():
				t.Fatal("join finished before the resolver")
			default:
			}
			close(release)
			if err := join(ctx); err != nil {
				t.Fatal(err)
			}
			if tcpFirst && <-tcpResult != nil {
				t.Fatal("stream answer after cancellation")
			}
			if _, received := rec.counts(); received != 0 || bypass.routesLocally(netip.MustParseAddr("192.0.2.10")) {
				t.Fatal("learned or delivered a canceled answer")
			}
			if closeMux {
				if bypass.ctx.Err() != nil {
					t.Fatal("mux canceled shared bypass")
				}
			} else if mux.ctx.Err() != nil {
				t.Fatal("bypass canceled mux")
			}
			cancel()
		}
	}
}

// Closing between the initial context check and registration must win.
func TestSplitBypassNativeCloseBeforeRegistration(t *testing.T) {
	bypass := testingSplitBypass(t, newTestingNativeResolver())
	bypass.lookups.beforeStartLockForTest = func() {
		if err := bypass.CloseAndWait(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	question := dnsmessage.Question{Name: dnsmessage.MustNewName("bypass.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
	if bypass.AnswerNatively(1, question, "bypass.example", nil) || bypass.Stats().NativeLookupCount != 0 {
		t.Fatal("admitted after shutdown")
	}
}

// A reverse-index callback runs after resolution and before delivery. It
// can close either owner without waiting on the worker that invoked it.
func TestSplitBypassNativeCloseBeforeDelivery(t *testing.T) {
	for _, tcp := range []bool{false, true} {
		for _, closeMux := range []bool{false, true} {
			bypass := testingSplitBypass(t, newTestingNativeResolver())
			mux, rec := testingSplitBypassMux(t, bypass)
			learned := make(chan struct{})
			mux.AddServerNamesLearnedCallback(func([]netip.Addr) {
				if closeMux {
					mux.Close()
				} else {
					bypass.Close()
				}
				close(learned)
			})
			if tcp {
				query := testingDnsClientQuery(t, "bypass.example.", dnsmessage.TypeA, 1, false)
				if mux.resolveDnsTcpQuery(query) != nil {
					t.Fatal("stream delivered after callback close")
				}
			} else {
				query := dnsQueryPacketTyped(t, "bypass.example.", dnsmessage.TypeA, 1)
				if !mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, query, 0) {
					t.Fatal("native datagram was not claimed")
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			select {
			case <-learned:
			case <-ctx.Done():
				t.Fatal("learned-name callback did not finish")
			}
			join := bypass.CloseAndWait
			if closeMux {
				join = mux.WaitForPump
			}
			if err := join(ctx); err != nil {
				t.Fatal(err)
			}
			cancel()
			if _, received := rec.counts(); received != 0 {
				t.Fatal("datagram delivered after callback close")
			}
		}
	}
}
