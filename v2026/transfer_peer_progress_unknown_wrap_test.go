package connect

// An exit that cannot open what a window client seals to it says so. Such a
// report shows no delivery, so it renews neither the client's send lifetime
// nor its no-send-ack verdict. Every other frame of the exit still does.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The sends of a window client end one short lifetime after the exit's last
// other frame, however often it reports that it cannot open them.
func TestUnknownWrapReportsDoNotRenewTheSendLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// an app's window client while its link delivers
		const ackTimeout = 30 * time.Second
		const warmAckTimeout = 12 * time.Second
		p := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(side int, s *ClientSettings) {
			s.EncryptionSettings.TlsTimeout = 60 * time.Second
			if side == 0 {
				warmSince := time.Now()
				s.linkEvidence = func(time.Time) linkEvidence {
					return linkEvidence{warm: true, warmSince: warmSince}
				}
				s.SendBufferSettings.AckTimeout = ackTimeout
				s.SendBufferSettings.WarmAckTimeout = warmAckTimeout
			} else {
				// a report for each frame, however the resends fall
				s.EncryptionSettings.UnknownWrapNackMinInterval = time.Millisecond
			}
		})
		defer p.close()
		// the provider never gets the proof, so it opens nothing; its own
		// handshake is over at once, and its reports are all that follows
		sealed, reports := 0, 0
		p.setWirePolicy(func(side int, wire []byte) bool {
			if side == 0 {
				if _, record := tlsWireContents(wire); 0 < len(record) {
					sealed += 1
				}
				return tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlIdentityProof) == nil
			}
			if tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlUnknownWrapNack) != nil {
				reports += 1
			}
			return true
		})
		start := time.Now()
		receipt := p.send("sealed")
		var err error
		select {
		case err = <-receipt:
		case <-time.After(5 * time.Minute):
			t.Fatal("the send did not end")
		}
		took := time.Since(start)
		synctest.Wait()
		if err == nil {
			t.Fatal("the provider acknowledged what it cannot open")
		}
		p.wireLock.Lock()
		defer p.wireLock.Unlock()
		if reports < 5 || reports != sealed {
			t.Fatalf("%d reports, want one for each of %d frames and at least 5", reports, sealed)
		}
		if warmAckTimeout+3*time.Second < took {
			t.Fatalf("the send ended after %s and %d reports, want %s", took, reports, warmAckTimeout)
		}
	})
}

// Client settings that require encryption between the exits of a harness and
// its window clients. A peer's key is read by its id, as the platform's key
// listing serves it.
func reraceRequiredEncryption(harness **reraceHarness) func(*ClientSettings) {
	return func(settings *ClientSettings) {
		settings.EncryptionSettings.Mode = EncryptionModeRequired
		settings.EncryptionSettings.EncryptionControlUseCompanion = false
		settings.EncryptionSettings.NewPeerClientPublicKeyFetcher = func(peer Id) func(context.Context) ([]byte, error) {
			return func(context.Context) ([]byte, error) {
				clients := (*harness).generator.clientList()
				for _, exit := range (*harness).generator.exitList() {
					clients = append(clients, exit.provider)
				}
				for _, client := range clients {
					if client.ClientId() == peer {
						return client.ClientKeyManager().PublicKey(), nil
					}
				}
				return nil, errors.New("no such peer")
			}
		}
	}
}

// What 11 December's rule is for, with a report among it: a healthy exit's
// acknowledgements queue behind its download on a very slow downlink, and
// during a normal key change it reports once that it could not open a frame.
// The download's frames still renew the lifetime, so the exit stays.
func TestAppWindowExitThatReportsOnceDuringItsDownloadStays(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		link := newReraceDeviceLink(queuedAckTestRtt)
		link.downlinkByteRate = queuedAckTestDownlinkByteRate
		var harness *reraceHarness
		encrypted := reraceRequiredEncryption(&harness)
		required := func(settings *ClientSettings) {
			encrypted(settings)
			// the key change may wait behind the whole download
			settings.EncryptionSettings.TlsTimeout = 5 * time.Minute
		}
		harness = newReraceHarnessWithLink(t, nil, linkOutageTestAppWindowSettings(), nil, link)
		for _, name := range []string{"a", "b", "c"} {
			spec := reraceExitSpec{
				name:             name,
				tier:             3,
				clientSettings:   func(settings *ClientSettings) { linkOutageTestAppGapTimeouts(settings); required(settings) },
				providerSettings: required,
			}
			if name == "a" {
				spec.tier, spec.respond = 0, queuedAckTestRespond
			}
			harness.addExit(spec)
		}
		harness.waitForExits(3)
		tcp := exitStallFlow(1, 47301, 443)
		if _, _, ok := harness.connect(tcp); !ok {
			t.Fatal("the tcp flow never connected")
		}
		a := harness.channel("a")
		if harness.boundTo(tcp) != a {
			t.Fatalf("the flow is on %s, want the best-ranked exit", exitStallName(harness, harness.boundTo(tcp)))
		}
		device := a.client
		provider := harness.exit("a").provider
		sealing := device.EncryptionSessionManager().Lookup(provider.ClientId(), sequenceTlsRoleClient, false)
		opening := provider.EncryptionSessionManager().Lookup(device.ClientId(), sequenceTlsRoleServer, false)
		if sealing == nil || opening == nil || sessionEstablishedEpochId(sealing) == (Id{}) {
			t.Fatal("the flow is not sealed")
		}

		start := time.Now()
		harness.send(reraceSegment(tcp, 0, queuedAckTestRequest))
		offset := uint32(len(queuedAckTestRequest))
		var reports atomic.Int32
		synctest.Wait()
		opening.unknownWrapNackForTest = func(*protocol.EncryptedControl) { reports.Add(1) }
		before := sessionEstablishedEpochId(sealing)
		// a normal key change begins with the download, and one frame arrives
		// that the provider could not open yet
		sealing.restartHandshake()
		provider.EncryptionSessionManager().NotifyUndecryptableWrap(device.ClientId(), sequenceTlsRoleClient, false, true)
		for time.Since(start) < 75*time.Second {
			harness.sleep(time.Second)
			harness.send(reraceSegment(tcp, offset, []byte("more")))
			offset += uint32(len("more"))
		}
		harness.sleep(15 * time.Second)
		for deadline := time.Now().Add(2 * time.Minute); sessionEstablishedEpochId(sealing) == before && time.Now().Before(deadline); {
			harness.sleep(time.Second)
		}

		if count := reports.Load(); count != 1 {
			t.Fatalf("the provider reported %d times, want 1", count)
		}
		if after := sessionEstablishedEpochId(sealing); after == before {
			t.Error("the key did not change")
		}
		if exitStallChannel(harness, "a") != a || a.IsDone() {
			_, err := a.WindowStats()
			t.Errorf("the healthy exit left its window: %v", err)
		}
		if exitStallResetDelivered(harness, tcp) {
			t.Error("the app got a reset for the flow while it received the download")
		}
		if count := queuedAckTestDownloadCount(harness, tcp); count != queuedAckTestResponsePacketCount {
			t.Errorf("%d of the download's %d packets reached the app", count, queuedAckTestResponsePacketCount)
		}
	})
}

// Only a Pack of nothing but reports is left out.
func TestUnknownWrapReport(t *testing.T) {
	control := func(controlType protocol.EncryptedControlType) *protocol.Frame {
		message, err := ProtoMarshal(&protocol.EncryptedControl{ControlType: controlType})
		if err != nil {
			t.Fatal(err)
		}
		return &protocol.Frame{MessageType: protocol.MessageType_TransferEncryptedControl, MessageBytes: message}
	}
	report := control(protocol.EncryptedControlType_EncryptedControlUnknownWrapNack)
	proof := control(protocol.EncryptedControlType_EncryptedControlIdentityProof)
	data := &protocol.Frame{MessageType: protocol.MessageType_TestSimpleMessage}
	for _, c := range []struct {
		name string
		pack *protocol.Pack
		want bool
	}{
		{"an acknowledgement", nil, false},
		{"no frames", &protocol.Pack{}, false},
		{"a report", &protocol.Pack{Frames: []*protocol.Frame{report}}, true},
		{"two reports", &protocol.Pack{Frames: []*protocol.Frame{report, report}}, true},
		{"a proof", &protocol.Pack{Frames: []*protocol.Frame{proof}}, false},
		{"a report and a proof", &protocol.Pack{Frames: []*protocol.Frame{report, proof}}, false},
		{"a report and data", &protocol.Pack{Frames: []*protocol.Frame{report, data}}, false},
		{"data", &protocol.Pack{Frames: []*protocol.Frame{data}}, false},
	} {
		if got := unknownWrapReport(c.pack); got != c.want {
			t.Errorf("%s: %t, want %t", c.name, got, c.want)
		}
	}
}
