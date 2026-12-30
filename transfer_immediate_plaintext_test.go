package connect

import (
	"slices"
	"testing"
	"testing/synctest"
)

// Packs that ask to be delivered ahead of their order and come in plaintext where the peer must seal. They are dropped and
// acknowledged in their place, as any other plaintext is there, so that what follows them in the sequence is read.

// The buffer acknowledges such a Pack and delivers nothing of it, whether it is the next one of its sequence or waits for
// one before it, and the sealed Packs around it are delivered.
func TestReceiveBufferAcknowledgesAnImmediatePackInPlaintext(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t, func(s *ClientSettings) {
			s.EncryptionSettings.Mode = EncryptionModeRequired
		})
		key, sequenceId := &sealedLanes{}, NewId()
		inPlaintext := func(number uint64, payload string) {
			t.Helper()
			f.sealedUnder = nil
			if got := f.offeredImmediately(sequenceId, number, payload); len(got) != 0 {
				t.Fatalf("a Pack in plaintext delivered %q", got)
			}
			f.sealedUnder = key
		}
		acknowledged := func(number uint64) bool {
			t.Helper()
			messageId := immediateMessageId(f.source.SourceId, sequenceId, number)
			return slices.ContainsFunc(f.takeAcks(), func(ack replacementFixtureAck) bool {
				return ack.messageId == messageId && !ack.selective && !ack.contractMissing
			})
		}
		inPlaintext(0, "plaintext-0")
		if !acknowledged(0) {
			t.Fatal("the next Pack of the sequence was not acknowledged")
		}
		f.requireOffered("the sealed Pack after it", sequenceId, 1, "sealed-1", "sealed-1")
		inPlaintext(3, "plaintext-3")
		if acknowledged(3) {
			t.Fatal("a Pack that waits for the one before it was acknowledged with it")
		}
		f.requireOffered("the sealed Pack before it", sequenceId, 2, "sealed-2", "sealed-2")
		f.requireOffered("the sealed Pack after both", sequenceId, 4, "sealed-4", "sealed-4")
	})
}

// Two clients that seal once they can, and from then on hold each other to it. One restarts, and its first message asks to be
// delivered ahead of its order. It goes out in plaintext before the ClientHello of the new process. The peer drops it as it
// drops any other, reads the ClientHello behind it, and the next message is delivered, sealed.
func TestRestartedClientHandshakesBehindAnImmediatePackInPlaintext(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
			settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
			settings.EncryptionSettings.StickyRequired = true
		})
		defer pair.close()
		pair.sendFrom(1, "opens the session")
		pair.await("the first process's key", func() bool { return pair.sharesKey(1) })
		pair.requireReaches(1, "sealed by the first process")
		if err := pair.clients[1].CloseAndWait(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		pair.start(1)
		dropped := pair.sendFrom(1, "in plaintext", DeliverImmediately())
		// long before the attempt runs out
		pair.await("the next process's key", func() bool { return pair.sharesKey(1) })
		if err := pair.waitResult("the receipt of what came in plaintext", dropped); err != nil {
			t.Fatalf("what came in plaintext ended with %v", err)
		}
		pair.requireReaches(1, "sealed by the next process")
		if got := pair.deliveries(0); slices.Contains(got, "in plaintext") {
			t.Fatalf("a client that must seal was delivered plaintext: %q", got)
		}
	})
}
