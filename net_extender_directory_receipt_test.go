package connect

// Release receipts (owner, 2026-12-12): sealed by the operator to one device,
// readable and makeable by the operator alone, holding a record over the client
// window and a ticket to it for its epoch. Every clock is the fake one.

import (
	"bytes"
	"encoding/base64"
	"errors"
	"testing"
	"time"
)

var testReceiptSecret = bytes.Repeat([]byte{0x3c}, 32)

func testReceiptSealer(t *testing.T, secrets ...[]byte) *ExtenderReleaseReceiptSealer {
	t.Helper()
	if len(secrets) == 0 {
		secrets = [][]byte{testReceiptSecret}
	}
	sealer, err := NewExtenderReleaseReceiptSealer(secrets...)
	if err != nil {
		t.Fatal(err)
	}
	return sealer
}

func testReceipt(t *testing.T, clock *testClock) *ExtenderReleaseReceipt {
	t.Helper()
	return &ExtenderReleaseReceipt{
		KeyHex:     testGatedKeyHexes(t, 1)[0],
		Epoch:      ExtenderEpoch(clock.Now(), ExtenderReleaseEpochTimeout),
		CountedDay: ExtenderReleaseReceiptDay(clock.Now()),
	}
}

// A receipt opens for its device as it was sealed, is short enough to send
// sixteen with every request, and two seals of it differ.
func TestExtenderReleaseReceiptOpensAsSealed(t *testing.T) {
	clock := newTestClock()
	sealer := testReceiptSealer(t)
	receipt := testReceipt(t, clock)
	sealed, err := sealer.Seal([]byte("device-a"), receipt)
	if err != nil {
		t.Fatal(err)
	}
	if 120 < len(sealed) {
		t.Fatalf("a receipt is %d characters, want at most 120", len(sealed))
	}
	opened, err := sealer.Open([]byte("device-a"), sealed, clock.Now(), ExtenderReleaseClientWindow, receipt.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if *opened != *receipt {
		t.Fatalf("opened %+v, sealed %+v", opened, receipt)
	}
	again, err := sealer.Seal([]byte("device-a"), receipt)
	if err != nil {
		t.Fatal(err)
	}
	if again == sealed {
		t.Fatal("two seals of one receipt are the same")
	}
}

// Root cause guarded: a receipt another device could use would let one
// device's records serve every device it shares them with, past the cap and
// the epoch's count. A receipt opens only for the device it was sealed to,
// another account's or the same account's, and only under the operator's key.
func TestExtenderReleaseReceiptOpensOnlyForItsDevice(t *testing.T) {
	clock := newTestClock()
	sealer := testReceiptSealer(t)
	receipt := testReceipt(t, clock)
	sealed, err := sealer.Seal([]byte("network-1/device-a"), receipt)
	if err != nil {
		t.Fatal(err)
	}
	for _, identity := range []string{"network-1/device-b", "network-2/device-a", "network-1/device-a "} {
		if _, err := sealer.Open([]byte(identity), sealed, clock.Now(), ExtenderReleaseClientWindow, receipt.Epoch); !errors.Is(err, ErrExtenderReleaseReceiptInvalid) {
			t.Fatalf("a receipt opened for %q: %v", identity, err)
		}
	}
	other := testReceiptSealer(t, bytes.Repeat([]byte{0x7e}, 32))
	if _, err := other.Open([]byte("network-1/device-a"), sealed, clock.Now(), ExtenderReleaseClientWindow, receipt.Epoch); !errors.Is(err, ErrExtenderReleaseReceiptUnknownKey) {
		t.Fatalf("a receipt opened under another key: %v", err)
	}
	if _, err := NewExtenderReleaseReceiptSealer(bytes.Repeat([]byte{1}, ExtenderReleaseReceiptMinSecretSize-1)); err == nil {
		t.Fatal("a short secret made a sealer")
	}
}

// Every byte of a receipt is checked: altering any refuses it, as does
// anything that is not a whole receipt.
func TestExtenderReleaseReceiptRefusesAlteration(t *testing.T) {
	clock := newTestClock()
	sealer := testReceiptSealer(t)
	receipt := testReceipt(t, clock)
	identity := []byte("device-a")
	sealed, err := sealer.Seal(identity, receipt)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		t.Fatal(err)
	}
	for i := range envelope {
		altered := bytes.Clone(envelope)
		altered[i] ^= 0x01
		if _, err := sealer.Open(identity, base64.StdEncoding.EncodeToString(altered), clock.Now(), ExtenderReleaseClientWindow, receipt.Epoch); err == nil {
			t.Fatalf("a receipt with byte %d altered opened", i)
		}
	}
	for _, sealed := range []string{
		"",
		"not a receipt",
		base64.StdEncoding.EncodeToString(envelope[:len(envelope)-1]),
		base64.StdEncoding.EncodeToString(append(bytes.Clone(envelope), 0)),
		base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 400)),
	} {
		if _, err := sealer.Open(identity, sealed, clock.Now(), ExtenderReleaseClientWindow, receipt.Epoch); err == nil {
			t.Fatalf("%q opened", sealed)
		}
	}
}

// A receipt holds its record to the end of the day the client window after the
// day it was counted, as a country's count does, and is a ticket to the record
// for the rest of its epoch even past that.
func TestExtenderReleaseReceiptWindow(t *testing.T) {
	clock := newTestClock()
	sealer := testReceiptSealer(t)
	identity := []byte("device-a")
	receipt := testReceipt(t, clock)
	sealed, err := sealer.Seal(identity, receipt)
	if err != nil {
		t.Fatal(err)
	}
	open := func(now time.Time) error {
		_, err := sealer.Open(identity, sealed, now, ExtenderReleaseClientWindow, ExtenderEpoch(now, ExtenderReleaseEpochTimeout))
		return err
	}
	lastHeld := time.Unix((receipt.CountedDay+31)*86400-1, 0)
	if err := open(lastHeld); err != nil {
		t.Fatalf("the receipt did not open on the last day of its window: %v", err)
	}
	if !ExtenderReleaseReceiptHolds(receipt.CountedDay, lastHeld, ExtenderReleaseClientWindow) {
		t.Fatal("the receipt did not hold on the last day of its window")
	}
	if err := open(lastHeld.Add(time.Second)); !errors.Is(err, ErrExtenderReleaseReceiptExpired) {
		t.Fatalf("the receipt opened a day past its window: %v", err)
	}
	if ExtenderReleaseReceiptHolds(receipt.CountedDay+1, clock.Now(), ExtenderReleaseClientWindow) {
		t.Fatal("a day not yet come holds")
	}

	// counted 40 days ago and dealt again this epoch: a ticket, not a hold
	stale := &ExtenderReleaseReceipt{KeyHex: receipt.KeyHex, Epoch: receipt.Epoch, CountedDay: receipt.CountedDay - 40}
	staleSealed, err := sealer.Seal(identity, stale)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := sealer.Open(identity, staleSealed, clock.Now(), ExtenderReleaseClientWindow, receipt.Epoch)
	if err != nil || *opened != *stale {
		t.Fatalf("this epoch's receipt did not open past its window: %+v, %v", opened, err)
	}
	if ExtenderReleaseReceiptHolds(opened.CountedDay, clock.Now(), ExtenderReleaseClientWindow) {
		t.Fatal("a receipt counted 40 days ago holds its record")
	}
}

// A replaced secret still opens what it sealed while the operator keeps it,
// and the new one seals; a secret no longer kept opens nothing.
func TestExtenderReleaseReceiptKeyRotation(t *testing.T) {
	clock := newTestClock()
	receipt := testReceipt(t, clock)
	identity := []byte("device-a")
	newSecret := bytes.Repeat([]byte{0x11}, 32)
	sealedOld, err := testReceiptSealer(t).Seal(identity, receipt)
	if err != nil {
		t.Fatal(err)
	}
	both := testReceiptSealer(t, newSecret, testReceiptSecret)
	if _, err := both.Open(identity, sealedOld, clock.Now(), ExtenderReleaseClientWindow, receipt.Epoch); err != nil {
		t.Fatalf("the kept secret's receipt did not open: %v", err)
	}
	sealedNew, err := both.Seal(identity, receipt)
	if err != nil {
		t.Fatal(err)
	}
	onlyNew := testReceiptSealer(t, newSecret)
	if _, err := onlyNew.Open(identity, sealedNew, clock.Now(), ExtenderReleaseClientWindow, receipt.Epoch); err != nil {
		t.Fatalf("the new secret does not seal: %v", err)
	}
	if _, err := onlyNew.Open(identity, sealedOld, clock.Now(), ExtenderReleaseClientWindow, receipt.Epoch); !errors.Is(err, ErrExtenderReleaseReceiptUnknownKey) {
		t.Fatalf("a dropped secret's receipt opened: %v", err)
	}
}

// Of the receipts sent, one opens for each record, the latest; at most the most
// a request carries are read, and the rest are counted by why they did not
// open.
func TestExtenderReleaseReceiptOpenAll(t *testing.T) {
	clock := newTestClock()
	sealer := testReceiptSealer(t)
	identity := []byte("device-a")
	keyHexes := testGatedKeyHexes(t, 2)
	epoch := ExtenderEpoch(clock.Now(), ExtenderReleaseEpochTimeout)
	today := ExtenderReleaseReceiptDay(clock.Now())
	seal := func(receipt *ExtenderReleaseReceipt, identity []byte) string {
		t.Helper()
		sealed, err := sealer.Seal(identity, receipt)
		if err != nil {
			t.Fatal(err)
		}
		return sealed
	}
	older := seal(&ExtenderReleaseReceipt{KeyHex: keyHexes[0], Epoch: epoch - 1, CountedDay: today - 8}, identity)
	newer := seal(&ExtenderReleaseReceipt{KeyHex: keyHexes[0], Epoch: epoch, CountedDay: today - 8}, identity)
	another := seal(&ExtenderReleaseReceipt{KeyHex: keyHexes[1], Epoch: epoch, CountedDay: today}, identity)
	foreign := seal(&ExtenderReleaseReceipt{KeyHex: keyHexes[1], Epoch: epoch, CountedDay: today}, []byte("device-b"))
	sent := []string{older, newer, another, foreign, "not a receipt"}
	for len(sent) < ExtenderReleaseReceiptMaxCount+3 {
		sent = append(sent, older)
	}
	opened, refused := sealer.OpenAll(identity, sent, clock.Now(), ExtenderReleaseClientWindow, epoch)
	if len(opened) != 2 || opened[0].Sealed != newer || opened[0].Receipt.Epoch != epoch || opened[1].Sealed != another {
		t.Fatalf("opened %v, want the newer receipt of the first record and the second's", opened)
	}
	if refused[ErrExtenderReleaseReceiptInvalid] != 2 {
		t.Fatalf("refused %v, want the other device's and the garbage invalid", refused)
	}
	excess := 0
	for err, count := range refused {
		if IsExtenderReleaseReceiptExcess(err) {
			excess += count
		}
	}
	if excess != 3 {
		t.Fatalf("%d receipts past the most read were counted, want 3", excess)
	}
}
