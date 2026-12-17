package releasesig

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// A key notice replaces the keys updaters trust, without a new app version:
// for example after the daily key is lost or stolen (design H4, section 3.5).
//
//	KEY-NOTICE       urnetwork-key-notice 1
//	                 number <n>
//	                 <kind> <key id> <public key, base64>   (one line per key)
//	KEY-NOTICE.sigs  the signature file format of SHA256SUMS.sigs, label
//	                 urnetwork-keys-1
//
// The rules:
//   - It counts only when both spare keys sign it: the Ed25519 spare and the
//     ML-DSA-87 spare (NoticeKeys). One alone is not enough, and a bad
//     signature from either refuses it.
//   - The number only goes up. An updater keeps the highest-numbered notice it
//     has checked and refuses one that is not newer; its own built-in keys
//     count as number BuiltInKeysNumber.
//   - It lists the whole set of keys to trust from then on, with at least one
//     of each kind. It changes keys only: it cannot lower what an updater
//     demands (Policy), and it cannot change the spare keys themselves.
//
// Its limit: someone who controls the download can hide a notice, but cannot
// fake one.
const (
	NoticeName     = "KEY-NOTICE"
	NoticeSigsName = "KEY-NOTICE.sigs"
	NoticeHeader   = "urnetwork-key-notice 1"
	// NoticeContext is the label every notice signature covers, so a release
	// signature can never stand for a notice, or the other way round.
	NoticeContext = "urnetwork-keys-1"
	// BuiltInKeysNumber is the number of the keys built into this code. A
	// notice must have a higher one.
	BuiltInKeysNumber uint64 = 1
)

// KeyNotice is a checked key notice.
type KeyNotice struct {
	Number uint64
	Keys   Keys
}

// noticeMessage is what an Ed25519 notice signature covers: Ed25519 has no
// context of its own, so the label goes in front.
func noticeMessage(notice []byte) []byte {
	return append([]byte(NoticeContext+"\x00"), notice...)
}

// ParseKeyNotice reads a notice strictly. It does not check signatures.
func ParseKeyNotice(notice []byte) (*KeyNotice, error) {
	if SigsMaxSize < len(notice) {
		return nil, fmt.Errorf("over %d bytes", SigsMaxSize)
	}
	text, ok := strings.CutSuffix(string(notice), "\n")
	if !ok {
		return nil, errors.New("no newline at the end")
	}
	lines := strings.Split(text, "\n")
	if lines[0] != NoticeHeader {
		return nil, fmt.Errorf("the first line is not %q", NoticeHeader)
	}
	if len(lines) < 2 {
		return nil, errors.New("no number")
	}
	numberText, ok := strings.CutPrefix(lines[1], "number ")
	number, err := strconv.ParseUint(numberText, 10, 64)
	if !ok || err != nil || strconv.FormatUint(number, 10) != numberText {
		return nil, fmt.Errorf("bad number line %q", truncate(lines[1], 40))
	}
	parsed := &KeyNotice{Number: number}
	seen := map[string]bool{}
	for _, line := range lines[2:] {
		match := sigLinePattern().FindStringSubmatch(line)
		if match == nil {
			return nil, fmt.Errorf("bad key line %q", truncate(line, 40))
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(match[3])
		if err != nil {
			return nil, fmt.Errorf("bad base64 in a %s line", match[1])
		}
		if KeyId(match[1], raw) != match[2] {
			return nil, fmt.Errorf("the key id %s is not its key's", match[2])
		}
		if seen[match[1]+" "+match[2]] {
			return nil, fmt.Errorf("key %s listed twice", match[2])
		}
		seen[match[1]+" "+match[2]] = true
		switch match[1] {
		case Ed25519Name:
			if len(raw) != ed25519.PublicKeySize {
				return nil, fmt.Errorf("%s is not an Ed25519 key", match[2])
			}
			parsed.Keys.Ed25519 = append(parsed.Keys.Ed25519, ed25519.PublicKey(raw))
		case MlDsa87Name:
			key, err := mldsa.NewPublicKey(mldsa.MLDSA87(), raw)
			if err != nil {
				return nil, fmt.Errorf("%s is not an ML-DSA-87 key", match[2])
			}
			parsed.Keys.MlDsa87 = append(parsed.Keys.MlDsa87, key)
		default:
			return nil, fmt.Errorf("unknown kind %s", match[1])
		}
	}
	if len(parsed.Keys.Ed25519) == 0 || len(parsed.Keys.MlDsa87) == 0 {
		return nil, errors.New("a notice must list at least one key of each kind")
	}
	return parsed, nil
}

// RenderKeyNotice writes a notice for number with keys.
func RenderKeyNotice(number uint64, keys Keys) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s\nnumber %d\n", NoticeHeader, number)
	for _, key := range keys.Ed25519 {
		fmt.Fprintf(&b, "%s %s %s\n", Ed25519Name, KeyId(Ed25519Name, key), base64.StdEncoding.EncodeToString(key))
	}
	for _, key := range keys.MlDsa87 {
		fmt.Fprintf(&b, "%s %s %s\n", MlDsa87Name, KeyId(MlDsa87Name, key.Bytes()), base64.StdEncoding.EncodeToString(key.Bytes()))
	}
	return b.Bytes()
}

// CheckKeyNotice checks a notice and its signature file against the spare keys
// (noticeKeys) and the highest number this updater has (lastNumber; at least
// BuiltInKeysNumber). It returns the notice when it is good and newer; the
// updater then keeps it and trusts its keys from then on.
func CheckKeyNotice(noticeKeys Keys, notice []byte, sigs []byte, lastNumber uint64) (*KeyNotice, error) {
	parsed, err := ParseKeyNotice(notice)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", NoticeName, err)
	}
	lines, err := ParseSigs(sigs)
	if sigs == nil || err != nil {
		if sigs == nil {
			err = errors.New("missing")
		}
		return nil, fmt.Errorf("%s: %w", NoticeSigsName, err)
	}
	var ed, ml []Outcome
	for _, line := range lines {
		switch line.Name {
		case Ed25519Name:
			for _, key := range noticeKeys.Ed25519 {
				if KeyId(Ed25519Name, key) != line.KeyId {
					continue
				}
				if len(line.Signature) == ed25519.SignatureSize && ed25519.Verify(key, noticeMessage(notice), line.Signature) {
					ed = append(ed, Good)
				} else {
					ed = append(ed, Bad)
				}
			}
		case MlDsa87Name:
			for _, key := range noticeKeys.MlDsa87 {
				if KeyId(MlDsa87Name, key.Bytes()) != line.KeyId {
					continue
				}
				if len(line.Signature) == mldsa.MLDSA87SignatureSize && mldsa.Verify(key, notice, line.Signature, &mldsa.Options{Context: NoticeContext}) == nil {
					ml = append(ml, Good)
				} else {
					ml = append(ml, Bad)
				}
			}
		}
	}
	if e, m := combine(ed), combine(ml); e != Good || m != Good {
		return nil, fmt.Errorf("%s needs both spare keys' signatures: ed25519 %s, ml-dsa-87 %s", NoticeName, e, m)
	}
	floor := max(lastNumber, BuiltInKeysNumber)
	if parsed.Number <= floor {
		return nil, fmt.Errorf("%s number %d is not newer than %d", NoticeName, parsed.Number, floor)
	}
	return parsed, nil
}

// SignNoticeEd25519 and SignNoticeMlDsa87 make a notice's two signature
// lines with the spare keys' private halves (keytool, at a key ceremony).
func SignNoticeEd25519(private ed25519.PrivateKey, notice []byte) SigLine {
	public := private.Public().(ed25519.PublicKey)
	return SigLine{Name: Ed25519Name, KeyId: KeyId(Ed25519Name, public), Signature: ed25519.Sign(private, noticeMessage(notice))}
}

func SignNoticeMlDsa87(private *mldsa.PrivateKey, notice []byte) (SigLine, error) {
	signature, err := private.Sign(nil, notice, &mldsa.Options{Context: NoticeContext})
	if err != nil {
		return SigLine{}, err
	}
	return SigLine{Name: MlDsa87Name, KeyId: KeyId(MlDsa87Name, private.PublicKey().Bytes()), Signature: signature}, nil
}
