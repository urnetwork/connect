package connect

import (
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// Release receipts (owner, 2026-12-12): the gated tier's ledger keeps no link
// from a device to the records it was released. The device keeps a receipt of
// each record instead, and sends its receipts back with each release request
// (ExtenderReleasePolicy.ReleaseWithReceipts).
//
// A receipt names a record, the epoch the record was last released to the
// device in, and the day the device was last counted for it in a country's cap.
// It names no country and no identity. The operator seals it with
// XChaCha20-Poly1305 under a key only it holds, with the device's identity (its
// network and client ids) as associated data, so a receipt opens only for the
// device it was made for: no other device, of the same account or another, can
// use it, and nobody but the operator can read or make one. A receipt is
// symmetric, so it needs no public key and proves nothing to a third party.
//
// The envelope, base64 in the release route:
//
//	version (1) || key id (4) || nonce (24) || sealed body
//
// and the body, sealed:
//
//	key length (1) || public key || epoch (8) || counted day (4)
//
// big endian, the counted day in days since 1970-01-01 UTC. A receipt holds its
// record from the day it was counted to the end of the day the client window
// after it, as a country's count of it is counted, and is a ticket to the
// record again for the rest of the epoch it names. It opens while it is either.

const (
	// The most receipts a request carries and an answer returns. A trusted
	// identity is dealt at most three records an epoch, so the receipts of
	// the records it holds over the client window are at most fifteen.
	ExtenderReleaseReceiptMaxCount = 16

	extenderReleaseReceiptVersion   = 1
	extenderReleaseReceiptDomain    = "ur-extender-release-receipt-v1"
	extenderReleaseReceiptKeyIdSize = 4
	// a sealed receipt in base64, at most: the header, the nonce, a body with
	// the longest key, and the tag
	extenderReleaseReceiptMaxEncodedSize = 4 * (1 + extenderReleaseReceiptKeyIdSize + chacha20poly1305.NonceSizeX + 1 + 255 + 8 + 4 + chacha20poly1305.Overhead + 2) / 3
	// the least secret a receipt key is derived from
	ExtenderReleaseReceiptMinSecretSize = 32
)

var (
	// The receipt is not one the operator sealed for this identity: another
	// device's, altered, or not a receipt.
	ErrExtenderReleaseReceiptInvalid = errors.New("the receipt does not open for this device")
	// The receipt was sealed under a key the operator no longer holds.
	ErrExtenderReleaseReceiptUnknownKey = errors.New("the receipt was sealed under a key no longer held")
	// The receipt's window has ended.
	ErrExtenderReleaseReceiptExpired = errors.New("the receipt is past its window")
)

// What a receipt says.
type ExtenderReleaseReceipt struct {
	// the record's public key, hex, lower case
	KeyHex string
	// the epoch the record was last released to the device in
	Epoch uint64
	// the day the device was last counted for the record, in days since
	// 1970-01-01 UTC (ExtenderReleaseReceiptDay)
	CountedDay int64
}

// The day of `t`, in days since 1970-01-01 UTC: the unit a receipt counts its
// day in, which is a count row's day.
func ExtenderReleaseReceiptDay(t time.Time) int64 {
	seconds := t.UTC().Unix()
	day := seconds / 86400
	if seconds < 0 && seconds%86400 != 0 {
		day -= 1
	}
	return day
}

// Whether a device counted for a record on `countedDay` holds the record at
// `now`: the day is on or after the day the window that ends at `now` starts,
// and not after `now`. A country's count lasts the same days.
func ExtenderReleaseReceiptHolds(countedDay int64, now time.Time, window time.Duration) bool {
	return ExtenderReleaseReceiptDay(now.Add(-window)) <= countedDay && countedDay <= ExtenderReleaseReceiptDay(now)
}

type extenderReleaseReceiptKey struct {
	id   [extenderReleaseReceiptKeyIdSize]byte
	aead cipher.AEAD
}

// Seals and opens receipts under the operator's receipt keys: the first seals,
// and every one opens, so a key that is replaced opens the receipts sealed
// under it for as long as it is kept.
type ExtenderReleaseReceiptSealer struct {
	keys []*extenderReleaseReceiptKey
}

// A sealer over `secrets`, each at least ExtenderReleaseReceiptMinSecretSize
// bytes. A key is derived from each under a fixed domain, and named by the
// first bytes of its own hash, which say nothing of the secret.
func NewExtenderReleaseReceiptSealer(secrets ...[]byte) (*ExtenderReleaseReceiptSealer, error) {
	if len(secrets) == 0 {
		return nil, errors.New("a receipt sealer needs a secret")
	}
	sealer := &ExtenderReleaseReceiptSealer{}
	for _, secret := range secrets {
		if len(secret) < ExtenderReleaseReceiptMinSecretSize {
			return nil, fmt.Errorf("a receipt secret has %d bytes, fewer than %d", len(secret), ExtenderReleaseReceiptMinSecretSize)
		}
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte(extenderReleaseReceiptDomain))
		keyBytes := mac.Sum(nil)
		aead, err := chacha20poly1305.NewX(keyBytes)
		if err != nil {
			return nil, err
		}
		key := &extenderReleaseReceiptKey{aead: aead}
		idSum := sha256.Sum256(keyBytes)
		copy(key.id[:], idSum[:extenderReleaseReceiptKeyIdSize])
		sealer.keys = append(sealer.keys, key)
	}
	return sealer, nil
}

// The associated data of a receipt: the domain, the envelope's header and the
// identity it is sealed to.
func extenderReleaseReceiptAssociatedData(header []byte, identity []byte) []byte {
	data := make([]byte, 0, len(extenderReleaseReceiptDomain)+len(header)+2+len(identity))
	data = append(data, extenderReleaseReceiptDomain...)
	data = append(data, header...)
	data = binary.BigEndian.AppendUint16(data, uint16(len(identity)))
	return append(data, identity...)
}

// Seals `receipt` to `identity`, base64.
func (self *ExtenderReleaseReceiptSealer) Seal(identity []byte, receipt *ExtenderReleaseReceipt) (string, error) {
	if len(identity) == 0 || 0xffff < len(identity) {
		return "", errors.New("a receipt needs an identity")
	}
	publicKey, err := hex.DecodeString(receipt.KeyHex)
	if err != nil {
		return "", err
	}
	if len(publicKey) == 0 || 255 < len(publicKey) {
		return "", fmt.Errorf("a receipt's key has %d bytes", len(publicKey))
	}
	if receipt.CountedDay < 0 || 0xffffffff < receipt.CountedDay {
		return "", fmt.Errorf("a receipt's day %d is out of range", receipt.CountedDay)
	}
	body := make([]byte, 0, 1+len(publicKey)+8+4)
	body = append(body, byte(len(publicKey)))
	body = append(body, publicKey...)
	body = binary.BigEndian.AppendUint64(body, receipt.Epoch)
	body = binary.BigEndian.AppendUint32(body, uint32(receipt.CountedDay))

	key := self.keys[0]
	header := append([]byte{extenderReleaseReceiptVersion}, key.id[:]...)
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	envelope := make([]byte, 0, len(header)+len(nonce)+len(body)+key.aead.Overhead())
	envelope = append(envelope, header...)
	envelope = append(envelope, nonce...)
	envelope = key.aead.Seal(envelope, nonce, body, extenderReleaseReceiptAssociatedData(header, identity))
	return base64.StdEncoding.EncodeToString(envelope), nil
}

// Opens a receipt sealed to `identity`, and checks that at `now` it still
// holds its record over `window` (ExtenderReleaseReceiptHolds) or names the
// current `epoch` or a later one. A receipt that does not open is
// ErrExtenderReleaseReceiptInvalid, or ErrExtenderReleaseReceiptUnknownKey,
// and one that is neither ErrExtenderReleaseReceiptExpired.
func (self *ExtenderReleaseReceiptSealer) Open(identity []byte, sealed string, now time.Time, window time.Duration, epoch uint64) (*ExtenderReleaseReceipt, error) {
	if len(identity) == 0 || 0xffff < len(identity) || extenderReleaseReceiptMaxEncodedSize < len(sealed) {
		return nil, ErrExtenderReleaseReceiptInvalid
	}
	envelope, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return nil, ErrExtenderReleaseReceiptInvalid
	}
	headerSize := 1 + extenderReleaseReceiptKeyIdSize
	if len(envelope) < headerSize+chacha20poly1305.NonceSizeX+chacha20poly1305.Overhead || envelope[0] != extenderReleaseReceiptVersion {
		return nil, ErrExtenderReleaseReceiptInvalid
	}
	header := envelope[:headerSize]
	var key *extenderReleaseReceiptKey
	for _, candidate := range self.keys {
		if hmac.Equal(candidate.id[:], header[1:]) {
			key = candidate
			break
		}
	}
	if key == nil {
		return nil, ErrExtenderReleaseReceiptUnknownKey
	}
	nonce := envelope[headerSize : headerSize+chacha20poly1305.NonceSizeX]
	body, err := key.aead.Open(nil, nonce, envelope[headerSize+chacha20poly1305.NonceSizeX:], extenderReleaseReceiptAssociatedData(header, identity))
	if err != nil {
		return nil, ErrExtenderReleaseReceiptInvalid
	}
	if len(body) < 1 {
		return nil, ErrExtenderReleaseReceiptInvalid
	}
	keySize := int(body[0])
	if keySize == 0 || len(body) != 1+keySize+8+4 {
		return nil, ErrExtenderReleaseReceiptInvalid
	}
	receipt := &ExtenderReleaseReceipt{
		KeyHex:     hex.EncodeToString(body[1 : 1+keySize]),
		Epoch:      binary.BigEndian.Uint64(body[1+keySize : 1+keySize+8]),
		CountedDay: int64(binary.BigEndian.Uint32(body[1+keySize+8:])),
	}
	if receipt.Epoch < epoch && !ExtenderReleaseReceiptHolds(receipt.CountedDay, now, window) {
		return nil, ErrExtenderReleaseReceiptExpired
	}
	return receipt, nil
}

// A receipt that opened, with the form it was sent in.
type ExtenderReleaseOpenedReceipt struct {
	Receipt *ExtenderReleaseReceipt
	Sealed  string
}

// The receipts that open for `identity` at `now`, at most
// ExtenderReleaseReceiptMaxCount of them read, one for each record: of two for
// one record, the later epoch's, then the later day's. They are returned in
// the order sent, each with its sealed form, and those that did not open are
// counted by their error.
func (self *ExtenderReleaseReceiptSealer) OpenAll(
	identity []byte,
	sealed []string,
	now time.Time,
	window time.Duration,
	epoch uint64,
) (opened []*ExtenderReleaseOpenedReceipt, refused map[error]int) {
	refused = map[error]int{}
	byKey := map[string]int{}
	for i, s := range sealed {
		if ExtenderReleaseReceiptMaxCount <= i {
			refused[errExtenderReleaseReceiptExcess] += len(sealed) - i
			break
		}
		receipt, err := self.Open(identity, strings.TrimSpace(s), now, window, epoch)
		if err != nil {
			refused[err] += 1
			continue
		}
		entry := &ExtenderReleaseOpenedReceipt{Receipt: receipt, Sealed: strings.TrimSpace(s)}
		if j, ok := byKey[receipt.KeyHex]; ok {
			other := opened[j].Receipt
			if other.Epoch < receipt.Epoch || (other.Epoch == receipt.Epoch && other.CountedDay < receipt.CountedDay) {
				opened[j] = entry
			}
			continue
		}
		byKey[receipt.KeyHex] = len(opened)
		opened = append(opened, entry)
	}
	return
}

// The receipts past ExtenderReleaseReceiptMaxCount, which are not read.
var errExtenderReleaseReceiptExcess = errors.New("more receipts than are read")

// Whether `err` counts receipts that were sent past the most that are read.
func IsExtenderReleaseReceiptExcess(err error) bool {
	return errors.Is(err, errExtenderReleaseReceiptExcess)
}
