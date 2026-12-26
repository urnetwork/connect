package connect

// TLS exporter derivation, authenticated record bytes and their pooled wire envelope.
import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"sync/atomic"

	"github.com/urnetwork/connect/protocol"
)

const (
	sequenceTlsKeyLabel      = "urnetwork-connect-aead"
	sequenceTlsKeyLength     = 32
	sequenceTlsAeadNonceSize = 12
	// sequenceTlsIdentityProofLabel is the exporter label both peers use to
	// derive the 32-byte payload signed with the long-lived client identity
	// key. Distinct from `sequenceTlsKeyLabel` so the two derivations are
	// cryptographically separated (per RFC 5705 exporter rules).
	sequenceTlsIdentityProofLabel  = "urnetwork-connect-identity-proof"
	sequenceTlsIdentityProofLength = 32
)

// sequenceCipher is the AEAD used to outer-wrap a whole TransferFrame after
// the per-peer TLS handshake completes. Nonce is random per-message and
// prepended to the ciphertext.
type sequenceCipher struct {
	aead cipher.AEAD
	// The two generations its session gave this cipher's epoch as it
	// established, each 1 to 255 and cycling, so that a send item records in
	// one byte what it was last sealed under (`sendItem.sealGeneration`): a
	// write sealed before the peer is seen sealing under the epoch records
	// sealGeneration, which also names the epoch, and one sealed after records
	// peerSealedGeneration (`writeGeneration`). A peer that seals under the
	// epoch has verified this side's identity proof for it and opens what is
	// sealed under it; one written before that can have reached the peer ahead
	// of the proof and been dropped, so a reseal writes it again
	// (`SendSequence.resealUnreadable`). Zero before. Written once, under the
	// session's stateLock, before `Cipher` or `decryptCiphers` hands the
	// cipher out.
	sealGeneration       uint8
	peerSealedGeneration uint8
	// A wrap of the peer's has opened under this cipher (`observePeerSealed`).
	// Set once and never cleared.
	peerSealed atomic.Bool
	// The latest sequence of each lane that this cipher opened a Pack of, nil
	// for a cipher that no TLS epoch derived. Not the cipher's own lock's, the
	// receive buffer's.
	receivedLanes *sealedLanes
}

// The seal generation a write sealed under this cipher now records
// (`sendItem.sealGeneration`): peerSealedGeneration once the peer has been seen
// sealing under the epoch, sealGeneration before. Read as the write seals, so a
// write that seals before the peer is seen sealing records the earlier one
// however late its write completes.
func (c *sequenceCipher) writeGeneration() uint8 {
	if c.peerSealed.Load() {
		return c.peerSealedGeneration
	}
	return c.sealGeneration
}

// Derive both secrets from the same completed TLS state. Publish neither
// when one export fails. The labels and record format are wire commitments.
func deriveSequenceSecrets(state tls.ConnectionState) (*sequenceCipher, []byte, error) {
	if !state.HandshakeComplete {
		return nil, nil, errors.New("sequence secrets require a completed TLS handshake")
	}
	key, err := state.ExportKeyingMaterial(sequenceTlsKeyLabel, nil, sequenceTlsKeyLength)
	if err != nil {
		return nil, nil, err
	}
	defer clear(key)
	proof, err := state.ExportKeyingMaterial(sequenceTlsIdentityProofLabel, nil, sequenceTlsIdentityProofLength)
	if err != nil {
		return nil, nil, err
	}
	record, err := newSequenceRecordCipher(key)
	if err != nil {
		return nil, nil, err
	}
	record.receivedLanes.receiptsSealed = state.NegotiatedProtocol == sequenceTlsProtocolSealedReceipts
	return record, proof, nil
}

// Construct the wire record primitive independently of TLS or a peer session.
func newSequenceRecordCipher(key []byte) (*sequenceCipher, error) {
	if len(key) != sequenceTlsKeyLength {
		return nil, errors.New("sequence records require an AES-256 key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &sequenceCipher{aead: aead, receivedLanes: &sealedLanes{}}, nil
}

// Seal one record using the nonce already appended at the end of dst.
func (self *sequenceCipher) sealRecord(dst, plaintext []byte) []byte {
	return self.aead.Seal(dst, dst[len(dst)-sequenceTlsAeadNonceSize:], plaintext, nil)
}

// Produce an independent wire record using a fresh nonce.
func (self *sequenceCipher) Seal(plaintext []byte) ([]byte, error) {
	out := make([]byte, sequenceTlsAeadNonceSize, sequenceTlsAeadNonceSize+len(plaintext)+self.aead.Overhead())
	if _, err := rand.Read(out); err != nil {
		return nil, err
	}
	return self.sealRecord(out, plaintext), nil
}

// Return authenticated plaintext in a pooled buffer owned by the caller.
func (self *sequenceCipher) Open(ciphertext []byte) ([]byte, error) {
	if len(ciphertext) < sequenceTlsAeadNonceSize+self.aead.Overhead() {
		return nil, errors.New("sequence cipher: ciphertext too short")
	}
	nonce := ciphertext[:sequenceTlsAeadNonceSize]
	sealed := ciphertext[sequenceTlsAeadNonceSize:]
	plaintextLen := len(sealed) - self.aead.Overhead()
	buf := MessagePoolGet(plaintextLen)
	out, err := self.aead.Open(buf[:0], nonce, sealed, nil)
	if err != nil {
		MessagePoolReturn(buf)
		return nil, err
	}
	if cap(out) != cap(buf) {
		MessagePoolReturn(buf)
	}
	return out, nil
}

// SealOuterFrame writes the complete encrypted outer TransferFrame directly
// into one pooled buffer. AEAD.Seal appends to dst, so placing the random nonce
// at the end of the protobuf header and sealing from there avoids both the
// standalone ciphertext allocation and the subsequent ciphertext copy that
// buildEncryptedOuterFrameBytes would otherwise require.
func (self *sequenceCipher) SealOuterFrame(
	path TransferPath,
	plaintext []byte,
	sessionRole protocol.SequenceRole,
	sessionCompanion bool,
) ([]byte, error) {
	ciphertextLen := sequenceTlsAeadNonceSize + len(plaintext) + self.aead.Overhead()
	size := sizeEncryptedOuterTransferFrame(path, ciphertextLen, sessionRole)
	buf := MessagePoolGet(size)
	out := appendEncryptedOuterTransferFrameHeader(buf[:0], path, ciphertextLen)

	nonceStart := len(out)
	out = out[:nonceStart+sequenceTlsAeadNonceSize]
	nonce := out[nonceStart:]
	if _, err := rand.Read(nonce); err != nil {
		MessagePoolReturn(buf)
		return nil, err
	}
	out = self.sealRecord(out, plaintext)
	out = appendEncryptedOuterTransferFrameFooter(out, sessionRole, sessionCompanion)
	if cap(out) != cap(buf) {
		MessagePoolReturn(buf)
	}
	return out, nil
}
