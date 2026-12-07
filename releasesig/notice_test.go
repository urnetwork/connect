package releasesig

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"strings"
	"testing"
)

// test spare keys, and a new set of keys a notice hands out
type noticeFixture struct {
	spareEd ed25519.PrivateKey
	spareMl *mldsa.PrivateKey
	spares  Keys
	newKeys Keys
	notice  []byte
}

func newNoticeFixture(t *testing.T, number uint64) noticeFixture {
	t.Helper()
	keys := newVectorKeys()
	f := noticeFixture{spareEd: keys.otherEd, spareMl: keys.offline}
	f.spares = Keys{Ed25519: []ed25519.PublicKey{f.spareEd.Public().(ed25519.PublicKey)}, MlDsa87: []*mldsa.PublicKey{f.spareMl.PublicKey()}}
	// the new daily keys: what replaces a lost or stolen pair
	f.newKeys = Keys{Ed25519: []ed25519.PublicKey{keys.ed.Public().(ed25519.PublicKey)}, MlDsa87: []*mldsa.PublicKey{keys.daily.PublicKey(), keys.offline.PublicKey()}}
	f.notice = RenderKeyNotice(number, f.newKeys)
	return f
}

func (self noticeFixture) sigs(t *testing.T, lines ...SigLine) []byte {
	t.Helper()
	return RenderSigs(lines)
}

func (self noticeFixture) both(t *testing.T) []byte {
	t.Helper()
	ml, err := SignNoticeMlDsa87(self.spareMl, self.notice)
	if err != nil {
		t.Fatal(err)
	}
	return self.sigs(t, SignNoticeEd25519(self.spareEd, self.notice), ml)
}

func TestKeyNoticeSignedByBothSparesIsTaken(t *testing.T) {
	f := newNoticeFixture(t, 2)
	notice, err := CheckKeyNotice(f.spares, f.notice, f.both(t), BuiltInKeysNumber)
	if err != nil {
		t.Fatal(err)
	}
	if notice.Number != 2 || len(notice.Keys.Ed25519) != 1 || len(notice.Keys.MlDsa87) != 2 ||
		!bytes.Equal(notice.Keys.MlDsa87[0].Bytes(), f.newKeys.MlDsa87[0].Bytes()) {
		t.Fatalf("%+v", notice)
	}
	if !bytes.Equal(RenderKeyNotice(notice.Number, notice.Keys), f.notice) {
		t.Fatal("render and parse do not round-trip")
	}
}

func TestKeyNoticeRefused(t *testing.T) {
	keys := newVectorKeys()
	f := newNoticeFixture(t, 2)
	ml, _ := SignNoticeMlDsa87(f.spareMl, f.notice)
	ed := SignNoticeEd25519(f.spareEd, f.notice)
	// the same keys, but the signatures of a release, not of a notice
	releaseEd := SigLine{Name: Ed25519Name, KeyId: ed.KeyId, Signature: ed25519.Sign(f.spareEd, f.notice)}
	releaseMl := mlLine(f.spareMl, f.notice, ReleaseContext)
	// signed by the daily keys instead of the spares
	dailyEd := SignNoticeEd25519(keys.ed, f.notice)
	dailyMl, _ := SignNoticeMlDsa87(keys.daily, f.notice)
	badEd := ed
	badEd.Signature = bytes.Clone(ed.Signature)
	badEd.Signature[0] ^= 1
	older := newNoticeFixture(t, 1)
	altered := bytes.Replace(f.notice, []byte("number 2"), []byte("number 9"), 1)

	for _, c := range []struct {
		name   string
		notice []byte
		sigs   []byte
		last   uint64
		want   string
	}{
		{"only the Ed25519 spare signed", f.notice, f.sigs(t, ed), 1, "ml-dsa-87 missing"},
		{"only the ML-DSA-87 spare signed", f.notice, f.sigs(t, ml), 1, "ed25519 missing"},
		{"a bad Ed25519 signature", f.notice, f.sigs(t, badEd, ml), 1, "ed25519 bad"},
		{"release signatures, not notice signatures", f.notice, f.sigs(t, releaseEd, releaseMl), 1, "ed25519 bad, ml-dsa-87 bad"},
		{"signed by the daily keys", f.notice, f.sigs(t, dailyEd, dailyMl), 1, "ed25519 missing, ml-dsa-87 missing"},
		{"the notice changed after signing", altered, f.sigs(t, ed, ml), 1, "ed25519 bad, ml-dsa-87 bad"},
		{"not newer than the one kept", f.notice, f.both(t), 2, "number 2 is not newer than 2"},
		{"not newer than the built-in keys", older.notice, older.both(t), 0, "number 1 is not newer than 1"},
		{"no signature file", f.notice, nil, 1, "KEY-NOTICE.sigs: missing"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := CheckKeyNotice(f.spares, c.notice, c.sigs, c.last); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v, want %q", err, c.want)
			}
		})
	}
}

func TestKeyNoticeFormat(t *testing.T) {
	f := newNoticeFixture(t, 3)
	onlyEd := RenderKeyNotice(3, Keys{Ed25519: f.newKeys.Ed25519})
	wrongId := bytes.Replace(f.notice, []byte(KeyId(Ed25519Name, f.newKeys.Ed25519[0])), []byte("0000000000000000"), 1)
	for name, notice := range map[string][]byte{
		"one kind only":      onlyEd,
		"a wrong key id":     wrongId,
		"another first line": append([]byte("urnetwork-key-notice 2"), f.notice[len(NoticeHeader):]...),
		"no number":          []byte(NoticeHeader + "\n"),
		"a padded number":    bytes.Replace(f.notice, []byte("number 3"), []byte("number 03"), 1),
		"no newline at end":  bytes.TrimSuffix(f.notice, []byte("\n")),
		"a key twice":        append(bytes.Clone(f.notice), f.notice[bytes.Index(f.notice, []byte("ed25519 ")):]...),
	} {
		if _, err := ParseKeyNotice(notice); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}
