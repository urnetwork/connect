package connect

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestProbeStopsSendingOnRetiredResolverAnchor(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		name := "owner"
		if foreign {
			name = "foreign"
		}
		t.Run(name, func(t *testing.T) {
			ownedTestWireSynctest(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				parent, channel, _ := probeTestParent(t)
				parent.ctx, channel.ctx = ctx, ctx
				channel.stalled.Store(false)
				destination := NewId()
				channel.args = &multiClientChannelArgs{Destination: RequireMultiHopId(destination)}
				settings := DefaultClientSettings()
				settings.Log = NewNoopLogger()
				settings.EncryptionSettings.Mode = EncryptionModeOff
				settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
				secondStarted, resume := make(chan struct{}), make(chan struct{})
				var starts atomic.Int32
				settings.SendBufferSettings.SendPackLifecycleObserver = func(event SendPackLifecycleObservation) {
					if event.HealthProbe && event.Phase == SendPackLifecyclePhaseStarted && starts.Add(1) == 2 {
						close(secondStarted)
						select {
						case <-resume:
						case <-ctx.Done():
						}
					}
				}
				client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
				channel.client = client
				client.ContractManager().AddNoContractPeer(destination)
				route := make(Route, 64)
				client.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(destination)), []Route{route})
				var wireQuestions atomic.Int32
				routeDone := make(chan struct{})
				go func() {
					defer close(routeDone)
					for {
						select {
						case <-ctx.Done():
							return
						case wire := <-route:
							pack := decodeSendPackLifecycleWirePack(t, wire)
							wireQuestions.Add(int32(len(pack.Frames)))
							acknowledgeSendPackLifecycleWirePack(t, client, destination, pack)
							MessagePoolReturn(wire)
						}
					}
				}()
				defer func() {
					cancel()
					<-routeDone
					if err := client.CloseAndWait(context.Background()); err != nil {
						t.Errorf("client cleanup: %v", err)
					}
					drainFlightGateRoute(route)
					synctest.Wait()
				}()
				names := make([]string, sendPackH1GroupMaxFrames*3)
				for i := range names {
					names[i] = fmt.Sprintf("name%d.example", i)
				}
				done := make(chan struct{})
				type resolution struct {
					addresses map[string][]net.IP
					answered  bool
				}
				var result resolution
				go func() {
					defer close(done)
					result.addresses, result.answered = parent.probeResolveNames(channel, net.IPv4(192, 0, 2, 10), names, time.Second)
				}()
				select {
				case <-secondStarted:
				case <-time.After(time.Second):
					t.Fatal("second DNS probe did not reach the sender")
				}
				synctest.Wait()
				var anchor *probeFlow
				parent.stateLock.Lock()
				for _, update := range parent.ip4PathUpdates {
					if update.isProbe() {
						anchor = update.probe
					}
				}
				parent.stateLock.Unlock()
				if anchor == nil {
					t.Fatal("shared DNS anchor was not registered")
				}
				answerIp := net.IPv4(203, 0, 113, 30)
				payload := dnsTestAnswer(t, uint16(anchor.synSequence), names[0], 0x8180, []dnsTestRecord{dnsTestARecord(answerIp)})
				answer := ipOosUdpPacket(anchor.ipPath.Reverse(), payload)
				ingress, err := ParseIpPath(answer)
				if err != nil {
					t.Fatal(err)
				}
				parent.clientReceivePacket(channel, TransferPath{}, 0, TransportTypeUnknown, ingress, answer)
				source := channel
				expected := int32(2)
				if foreign {
					source = probeTestChannel(parent.settings)
					source.args.Destination = RequireMultiHopId(NewId())
					expected = 3
				}
				if !parent.probeDialFailure(source, anchor.ipPath) {
					t.Fatal("resolver refusal did not reach the probe path")
				}
				parent.stateLock.Lock()
				current := parent.ip4PathUpdates[anchor.ipPath.ToIp4Path()]
				parent.stateLock.Unlock()
				select {
				case <-anchor.done:
					if foreign || current != nil {
						t.Fatal("resolver anchor retirement did not match the reporting owner")
					}
				default:
					if !foreign || current == nil || current.probe != anchor {
						t.Fatal("resolver anchor did not survive only the foreign refusal")
					}
				}
				close(resume)
				<-done
				synctest.Wait()
				expectedQuestions := sendPackH1GroupMaxFrames
				if foreign {
					expectedQuestions = len(names)
				}
				if actual := wireQuestions.Load(); actual != int32(expectedQuestions) {
					t.Errorf("DNS_WIRE_AFTER_OWNER_RETIREMENT: got %d wire questions, want %d", actual, expectedQuestions)
				}
				answers := result.addresses[names[0]]
				if !result.answered || len(answers) != 1 || !answers[0].Equal(answerIp) {
					t.Fatal("discarded the answer received before the resolver refusal")
				}
				if count := starts.Load(); count != expected {
					t.Fatalf("DNS_PROBE_SENT_AFTER_ANCHOR_RETIREMENT: started %d DNS groups, want %d", count, expected)
				}
			})
		})
	}
}
