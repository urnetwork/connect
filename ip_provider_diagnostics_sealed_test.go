//go:build !js

package connect

// Pins for how a provider's diagnostics leave (`withholdReadableOption`): sealed
// while the peer's session forms or once it has formed, never readable then, and
// readable to a peer that forms no session. Each test reads the provider's wire.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A provider on b of a sticky rig, and what a got from it.
type sealedDiagnosticsRig struct {
	*stickyRig
	provider *RemoteUserNatProvider
	// the transfer key of each Pack the provider has finished with
	providedB chan TransferKey
	// the diagnostics a received
	diagnosticsA chan *protocol.IpProviderDiagnostics
}

func newSealedDiagnosticsRig(t *testing.T, ctx context.Context, rigSettings stickyRigSettings) *sealedDiagnosticsRig {
	t.Helper()
	rig := &sealedDiagnosticsRig{
		stickyRig:    newStickyRig(t, ctx, rigSettings),
		providedB:    make(chan TransferKey, 1024),
		diagnosticsA: make(chan *protocol.IpProviderDiagnostics, 1024),
	}
	rig.a.AddReceiveCallback(func(source TransferPath, frames []*protocol.Frame, _ Peer) {
		for _, frame := range frames {
			if frame.MessageType != protocol.MessageType_IpIpProviderDiagnostics {
				continue
			}
			message := &protocol.IpProviderDiagnostics{}
			if err := ProtoUnmarshal(frame.MessageBytes, message); err == nil {
				rig.diagnosticsA <- message
			}
		}
	})
	return rig
}

// Starts the provider, whose diagnostics answer the next Pack from a.
func (self *sealedDiagnosticsRig) provide(t *testing.T) {
	t.Helper()
	local := NewLocalUserNatWithDefaults(self.ctx, "sealed-diagnostics")
	t.Cleanup(local.Close)
	provider, err := TryNewRemoteUserNatProvider(self.b, local, DefaultRemoteUserNatProviderSettings())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	self.provider = provider
	// callbacks run in the order they were added, so this one follows the provider's
	self.b.AddReceiveCallback(func(source TransferPath, frames []*protocol.Frame, peer Peer) {
		self.providedB <- peer.TransferKey
	})
}

// Sends the provider a ping that asks for no echo, so that nothing but its
// diagnostics answers, and waits until the provider has handled it.
func (self *sealedDiagnosticsRig) ping(t *testing.T) TransferKey {
	t.Helper()
	marker := MessagePoolCopy([]byte{0x08, 0x01})
	frame := &protocol.Frame{MessageType: protocol.MessageType_IpIpPing, MessageBytes: marker}
	if admitted, err := self.a.SendWithTimeoutDetailed(frame, self.bClientId, func(error) {}, 60*time.Second); !admitted {
		MessagePoolReturn(marker)
		t.Fatalf("the ping was refused: %v", err)
	}
	select {
	case transferKey := <-self.providedB:
		return transferKey
	case <-self.ctx.Done():
		t.Fatal("the ping never reached the provider")
		return TransferKey{}
	}
}

// Whether the provider counts its diagnostics to a as published.
func (self *sealedDiagnosticsRig) published() bool {
	self.provider.stateLock.Lock()
	defer self.provider.stateLock.Unlock()
	state := self.provider.sourceDiagnostics[self.aClientId]
	return state != nil && state.publishedSequence == state.sequence
}

func (self *sealedDiagnosticsRig) receiveDiagnostics(t *testing.T) {
	t.Helper()
	select {
	case message := <-self.diagnosticsA:
		if message.SecurityPolicyHash == "" {
			t.Fatal("the diagnostics arrived without their policy")
		}
	case <-self.ctx.Done():
		t.Fatal("the diagnostics never arrived")
	}
}

// Diagnostics frames b wrote readable so far.
func (self *sealedDiagnosticsRig) readableDiagnostics() int {
	count := 0
	for _, message := range self.bWire.snapshot() {
		count += message.telemetry
	}
	return count
}

// b's session for what a sends, and its answers.
func (self *sealedDiagnosticsRig) bSession(t *testing.T) *peerEncryptionSession {
	t.Helper()
	session := self.b.encryptionSessionManager.Lookup(self.aClientId, sequenceTlsRoleServer, false)
	if session == nil {
		t.Fatal("b has no session for a")
	}
	return session
}

// The provider's responder session has established, at the client's identity
// proof, and does not seal yet: its own proof is on the wire, and the send path
// has not reported that back. The client holds that proof, so it seals, and its
// first Pack makes the provider publish. Nothing goes then, and the next Pack
// brings the diagnostics, sealed. The twin, an ordinary send of the same moment,
// goes readable, as Opportunistic lets it (TOOL-4).
func TestProviderDiagnosticsWaitForTheProofHandOff(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	handedOff := make(chan struct{})
	rig := newSealedDiagnosticsRig(t, ctx, stickyRigSettings{
		aMode: EncryptionModeRequired,
		bMode: EncryptionModeOpportunistic,
		mutateB: func(settings *ClientSettings) {
			settings.EncryptionSettings.beforeIdentityProofHandedOffForTest = func(_ Id, role sequenceTlsRole) {
				if role == sequenceTlsRoleServer {
					select {
					case <-handedOff:
					case <-ctx.Done():
					}
				}
			}
		},
	})
	rig.provide(t)

	transferKey := rig.ping(t)
	session := rig.bSession(t)
	func() {
		session.stateLock.Lock()
		defer session.stateLock.Unlock()
		if session.establishedEpoch == nil || session.sealingEpochWithLock() != nil {
			t.Fatal("the session is not established without sealing, so nothing here meets the moment")
		}
	}()
	if rig.published() {
		t.Error("the diagnostics were published while nothing could seal them")
	}
	if admitted, err := stickySend(t, rig.b, rig.aClientId, "twin", 0, transferKey); !admitted {
		t.Fatalf("the twin was refused: %v", err)
	}
	pollUntil(t, 60*time.Second, "the twin on the wire", func() bool {
		return rig.bWire.readable() == 1
	})
	if n := rig.readableDiagnostics(); n != 0 {
		t.Errorf("%d diagnostics frames left readable while the session formed, want 0", n)
	}

	close(handedOff)
	pollUntil(t, 60*time.Second, "the responder seals", func() bool {
		return session.Cipher() != nil
	})
	rig.ping(t)
	rig.receiveDiagnostics(t)
	if !rig.published() {
		t.Error("the diagnostics that arrived are not counted as published")
	}
	if n := rig.readableDiagnostics(); n != 0 {
		t.Errorf("%d diagnostics frames left readable, want 0", n)
	}
}

// While a handshake is under way the diagnostics wait. Once the attempt has
// failed, and none follows it, the peer has them readable, as before.
func TestProviderDiagnosticsWaitOnlyForAnAttemptUnderWay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	rig := newSealedDiagnosticsRig(t, ctx, stickyRigSettings{
		aMode: EncryptionModeOpportunistic,
		bMode: EncryptionModeOpportunistic,
	})
	// b's answers to the handshake never reach a
	rig.bWire.dropControl.Store(true)
	if admitted, err := stickySend(t, rig.a, rig.bClientId, "opening", 60*time.Second); !admitted {
		t.Fatalf("the opening send was refused: %v", err)
	}
	pollUntil(t, 60*time.Second, "b answers the handshake", func() bool {
		return 0 < rig.bWire.control()
	})
	rig.provide(t)

	rig.ping(t)
	if rig.published() {
		t.Error("the diagnostics were published during the handshake")
	}
	session := rig.bSession(t)
	session.completeHandshake(session.currentEpoch(), errors.New("synthetic handshake failure"))
	if n := rig.readableDiagnostics(); n != 0 {
		t.Errorf("%d diagnostics frames left readable during the handshake, want 0", n)
	}

	rig.ping(t)
	rig.receiveDiagnostics(t)
	if n := rig.readableDiagnostics(); n == 0 {
		t.Error("the diagnostics arrived, but no readable frame carried them")
	}
}

// A peer that starts no handshake, as an older one, has the diagnostics at its
// first Pack.
func TestProviderDiagnosticsReachAPeerWithNoSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	rig := newSealedDiagnosticsRig(t, ctx, stickyRigSettings{
		aMode: EncryptionModeOff,
		bMode: EncryptionModeOpportunistic,
	})
	rig.provide(t)
	rig.ping(t)
	if !rig.published() {
		t.Error("the first Pack did not publish the diagnostics")
	}
	rig.receiveDiagnostics(t)
	if n := rig.readableDiagnostics(); n == 0 {
		t.Error("the diagnostics arrived, but no readable frame carried them")
	}
}

// A Pack admitted before the session formed, or sealed under an epoch the session
// has lost since, meets the writer with nothing to seal it. The write keeps its
// place in the sequence and leaves its frames out, and the acknowledgement says
// so. With a cipher again the same item goes whole and sealed. The twin, without
// the option, goes readable.
func TestWithheldPackIsWrittenWithoutItsFrames(t *testing.T) {
	for _, withhold := range []bool{true, false} {
		sequence, session, route := newContractRekeyWriteFixture(t)
		session.settings = &EncryptionSettings{Mode: EncryptionModeOpportunistic}
		session.sealGeneration = 1
		ackErrs := []error{}
		var acks sendAckSet
		acks.add(sendAckRecord{
			callback:         func(err error) { ackErrs = append(ackErrs, err) },
			withholdReadable: withhold,
		})
		sequence.sendWithSetContractRecords(
			[]*protocol.Frame{requiredGateFrame(t, "telemetry")},
			acks, noAckSendSet{}, true, true, false, sendSchedulingKey{}, nil,
		)
		requireContractRekeyWireWrapped(t, route, true)
		item := sequence.resendQueue.PeekFirst()
		if item == nil || item.forceUnwrapped {
			t.Fatal("the frame has no wrapped retained item")
		}
		path := sendTransferPath(sequence.client.ClientId(), DestinationId(sequence.destination))
		write := func() {
			t.Helper()
			if _, err := sequence.writeMaybeWrappedBytes(item.transferFrameBytes, path, item.forceUnwrapped, item, true, false); err != nil {
				t.Fatal(err)
			}
		}

		epoch := session.establishedEpoch
		session.stateLock.Lock()
		session.establishedEpoch = nil
		session.stateLock.Unlock()
		write()
		var written protocol.TransferFrame
		message := <-route
		if err := ProtoUnmarshal(message, &written); err != nil {
			t.Fatal(err)
		}
		pack := written.GetPack()
		if pack == nil || len(written.EncryptedTransferFrame) != 0 {
			t.Fatal("the write with no cipher is not a readable pack")
		}
		want := 1
		if withhold {
			want = 0
		}
		if n := len(pack.Frames); n != want {
			t.Errorf("withhold=%t: %d frames written readable, want %d", withhold, n, want)
		}
		if pack.SequenceNumber != item.sequenceNumber || pack.ContractFrame == nil {
			t.Errorf("withhold=%t: the pack lost its place or its contract", withhold)
		}
		MessagePoolReturn(message)

		session.stateLock.Lock()
		session.establishedEpoch = epoch
		session.stateLock.Unlock()
		write()
		requireContractRekeyWireWrapped(t, route, true)

		item.acks.invoke(nil)
		if len(ackErrs) != 1 || errors.Is(ackErrs[0], errSendPackReadableWithheld) != withhold {
			t.Errorf("withhold=%t: acknowledged with %v", withhold, ackErrs)
		}
		item.acks = sendAckSet{}
	}
}
