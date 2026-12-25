package connect

import (
	"context"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

func TestProberSkipsTcpAfterSameProviderConnectDuringDns(t *testing.T) {
	checkProberConnectDuringDns(t, true, true)
}

func TestProberKeepsTcpAfterOtherProviderConnectDuringDns(t *testing.T) {
	checkProberConnectDuringDns(t, true, false)
}

func TestProberKeepsTcpAfterOnlyItsOwnDnsAnswers(t *testing.T) {
	checkProberConnectDuringDns(t, false, false)
}

// Observe real outgoing H1 Transfer packs. Replies enter the same channel
// decoder as ordinary provider traffic, including the DNS receive refresh.
func checkProberConnectDuringDns(t *testing.T, appConnect, sameProvider bool) {
	t.Helper()
	MessagePoolReturn(MessagePoolGet(1))
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		parent, channel, forwarded := probeTestParent(t)
		log := newRecordingLogger()
		parent.ctx, parent.log = ctx, log
		parent.config.Store(&multiClientConfig{})
		parent.proberWake = make(chan struct{}, 1)
		parent.settings.ProviderProbe = true
		parent.settings.ProbeSampleHostCount = 8
		parent.settings.ProberJoinDelay = time.Millisecond
		parent.settings.ProberScanMaxInterval = time.Hour
		clientSettings := DefaultClientSettings()
		clientSettings.Log = NewNoopLogger()
		clientSettings.ProtocolVersion, clientSettings.SendBufferSettings.ProtocolVersion = 2, 2
		clientSettings.EncryptionSettings.Mode = EncryptionModeOff
		clientSettings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
		sender := NewClient(ctx, NewId(), NewNoContractClientOob(), clientSettings)

		destination := NewId()
		channel.ctx, channel.log, channel.client = ctx, NewNoopLogger(), sender
		channel.args.ClientId = sender.ClientId()
		channel.args.Destination = RequireMultiHopId(destination)
		channel.settings.ProtocolVersion = 2
		channel.stalled.Store(false)
		channel.qualificationRefreshFunc = parent.recordProbePass
		channel.clientReceivePacketCallback = parent.clientReceivePacket
		parent.windows = map[WindowType]*multiClientWindow{
			WindowTypeQuality: {clients: map[Id]*multiClientChannel{channel.args.ClientId: channel}},
		}
		sender.ContractManager().AddNoContractPeer(destination)
		route := make(Route, 32)
		transport := &h1SendClientTransportForGroupTest{sendClientTransport: NewSendClientTransport(DestinationId(destination))}
		sender.RouteManager().UpdateTransport(transport, []Route{route})
		stop := startProberForTest(parent, cancel)
		defer func() {
			stop()
			synctest.Wait()
			if err := sender.CloseAndWait(context.Background()); err != nil {
				t.Error(err)
			}
			for len(route) != 0 {
				MessagePoolReturn(<-route)
			}
		}()

		// Consume each actual provider-bound packet once and acknowledge the
		// enclosing Transfer ordinal; the synthetic upstream replies are below.
		drain := func() (dns, tcp int) {
			synctest.Wait()
			for len(route) != 0 {
				wire := <-route
				pack := decodeSendPackLifecycleWirePack(t, wire)
				for _, frame := range pack.Frames {
					packet, err := ipPacketToProviderBytes(frame)
					if err != nil {
						t.Fatal(err)
					}
					path, err := ParseIpPath(packet)
					if err != nil {
						t.Fatal(err)
					}
					if path.Protocol == IpProtocolUdp && path.DestinationPort == 53 {
						dns++
					}
					if path.Protocol == IpProtocolTcp && path.Syn && !path.Ack {
						tcp++
					}
				}
				acknowledgeSendPackLifecycleWirePack(t, sender, destination, pack)
				MessagePoolReturn(wire)
				synctest.Wait()
			}
			return
		}
		receive := func(exit *multiClientChannel, packet []byte) {
			frame, err := ipPacketFromProviderFrame(packet, 2)
			if err != nil {
				t.Fatal(err)
			}
			exit.clientReceive(SourceId(exit.probeDestination().Tail()), []*protocol.Frame{frame}, Peer{})
		}

		parent.wakeProber()
		time.Sleep(parent.settings.ProberJoinDelay)
		dnsSent, earlyTcp := drain()
		dns := probeFlowsOfProtocol(parent, IpProtocolUdp)
		if dnsSent == 0 || len(dns) != dnsSent || earlyTcp != 0 || parent.providerQualified(channel.probeDestination()) {
			t.Fatalf("DNS opening: wire=%d registered=%d early_tcp=%d", dnsSent, len(dns), earlyTcp)
		}
		// Advance the virtual clock with the DNS questions still outstanding.
		// This makes the real connect strictly newer than the start of the pass.
		time.Sleep(time.Millisecond)
		var appExit *multiClientChannel
		if appConnect {
			appExit = channel
			if !sameProvider {
				appExit = probeTestChannel(parent.settings)
				appExit.ctx = ctx
				appExit.args.Destination = RequireMultiHopId(NewId())
				appExit.qualificationRefreshFunc = parent.recordProbePass
				appExit.clientReceivePacketCallback = parent.clientReceivePacket
			}
			path := &IpPath{Version: 4, Protocol: IpProtocolTcp,
				SourceIp: net.IPv4(192, 0, 2, 18), DestinationIp: net.IPv4(198, 51, 100, 30),
				SourcePort: 18047, DestinationPort: 443}
			update, _, _ := parent.sendUpdate(path, flowPin{})
			update.client.Store(appExit)
			parent.bindClientFlow(update, appExit)
			_, reply := probeTestSynAck(t, path, 205)
			receive(appExit, reply)
			if len(*forwarded) != 1 || !update.receivedInbound.Load() || !parent.providerQualified(appExit.probeDestination()) {
				t.Fatal("ordinary first return did not establish and qualify its owning application flow")
			}
		}
		for i, probe := range dns {
			payload := dnsTestAnswer(t, uint16(probe.synSequence), probe.target.QueryName, 0x8180,
				[]dnsTestRecord{dnsTestARecord(net.IPv4(203, 0, 113, byte(10+i)))})
			receive(channel, ipOosUdpPacket(probe.ipPath.Reverse(), payload))
		}
		if appConnect {
			// the check steps aside for the app's connection first
			time.Sleep(parent.settings.ProberAppQuietTimeout)
		}
		moreDns, tcpSent := drain()
		tcp := probeFlowsOfProtocol(parent, IpProtocolTcp)
		if moreDns != 0 || len(tcp) != tcpSent || !parent.providerQualified(channel.probeDestination()) {
			t.Fatalf("DNS completion: extra_dns=%d TCP wire=%d registered=%d qualified=%t",
				moreDns, tcpSent, len(tcp), parent.providerQualified(channel.probeDestination()))
		}
		for _, probe := range tcp {
			_, reply := probeTestSynAck(t, probe.ipPath, probe.synSequence)
			receive(channel, reply)
		}
		drain()
		lines := log.linesWith("event=probe_sweep_result ")
		if len(lines) != 1 {
			t.Fatalf("got %d completed sweep tallies; %v", len(lines), log.lines())
		}
		sent, answered := parent.reliabilityMetrics.probesSent.Load(), parent.reliabilityMetrics.probesAnswered.Load()
		if sent != uint64(dnsSent+tcpSent) || answered != sent {
			t.Fatalf("wire DNS=%d TCP=%d accounted sent=%d answered=%d", dnsSent, tcpSent, sent, answered)
		}
		if sameProvider && tcpSent != 0 {
			t.Fatalf("MIDPASS_TCP_AFTER_OWNED_CONNECT: DNS=%d TCP=%d %s", dnsSent, tcpSent, lines[0])
		}
		want := "passed=1 failed=0 silent=0 skipped=0 scheduled=1"
		if sameProvider {
			want = "passed=0 failed=0 silent=0 skipped=1 scheduled=1"
		}
		if !strings.Contains(lines[0], want) || (!sameProvider && tcpSent != parent.settings.ProbeSampleHostCount) {
			t.Fatalf("scope same=%t app=%t wire DNS=%d TCP=%d %s", sameProvider, appConnect, dnsSent, tcpSent, lines[0])
		}
		t.Logf("MIDPASS_QUALIFICATION same=%t app=%t DNS=%d TCP=%d %s", sameProvider, appConnect, dnsSent, tcpSent, lines[0])
	})
}
