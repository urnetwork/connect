// Package releasesig checks the signatures on the list of file hashes that
// every release carries. Updaters use it before they install anything.
//
// A release has three small files:
//
//	SHA256SUMS       "<sha256 hex>  <file name>" lines, one per file
//	SHA256SUMS.sig   the Ed25519 signature of SHA256SUMS, base64; updaters
//	                 older than this package read only this file
//	SHA256SUMS.sigs  every signature of SHA256SUMS, one per line:
//
//	                 urnetwork-signatures 1
//	                 ed25519 <key id> <signature, base64>
//	                 ml-dsa-87 <key id> <signature, base64>
//
// Every signature covers the exact bytes of SHA256SUMS. An ML-DSA-87
// signature also covers the label urnetwork-release-1 (the FIPS 204 context),
// so the key cannot sign for another purpose. A key id is the first 8 bytes of
// SHA-256(kind name, a zero byte, public key), in hex. A line with an unknown
// kind or an unknown key is skipped, so a third kind can be added later. A
// repeated line, a bad line, another first line, or a file over 64 KiB makes
// the whole file unreadable.
//
// What an updater demands is built in (Policy). Nothing a download carries can
// lower it: there is no remote switch. Every file name carries the product,
// the version and the platform, and an updater looks up only its own exact
// name, so a list from another product or from an older release has no line
// for it.
package releasesig

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

const (
	Sha256SumsName = "SHA256SUMS"
	SigName        = "SHA256SUMS.sig"
	SigsName       = "SHA256SUMS.sigs"

	SigsHeader  = "urnetwork-signatures 1"
	SigsMaxSize = 64 << 10

	Ed25519Name = "ed25519"
	MlDsa87Name = "ml-dsa-87"

	// ReleaseContext is the label every ML-DSA-87 release signature covers.
	// A key notice uses another label, so neither can stand for the other.
	ReleaseContext = "urnetwork-release-1"
)

// State is how much an updater demands (design H4, section 3.3).
type State int

const (
	// An Ed25519 signature is checked when present (a release without one
	// installs on its digest alone, with a warning). ML-DSA-87 is checked when
	// present and only logged.
	State0 State = 0
	// Ed25519 is demanded. ML-DSA-87 is checked and only logged.
	State1 State = 1
	// Both are demanded.
	State2 State = 2
	// ML-DSA-87 is demanded and Ed25519 is not looked at (for when Ed25519
	// is broken).
	State3 State = 3
)

// Policy is what an updater demands. It is built in, one constant per
// release, and a test in each repository holds it.
type Policy struct {
	State State
	// RequireBothFrom is a release version (yyyy.m.d). A release at or above
	// it needs both signatures, whatever State says. Since it is built in, a
	// stripped signature cannot take an updater back to the log-only check
	// for those releases. "" means no such version yet.
	RequireBothFrom string
}

// Keys are the public keys an updater trusts.
type Keys struct {
	Ed25519 []ed25519.PublicKey
	MlDsa87 []*mldsa.PublicKey
}

// Outcome is what one kind of signature showed.
type Outcome int

const (
	// No signature from a built-in key.
	Missing Outcome = iota
	// A signature from a built-in key that verifies.
	Good
	// A signature from a built-in key that does not verify, or an unreadable
	// signature file.
	Bad
)

func (self Outcome) String() string {
	switch self {
	case Good:
		return "good"
	case Bad:
		return "bad"
	default:
		return "missing"
	}
}

// Release is what an updater fetched from one release.
type Release struct {
	// Version is the release's version as its file names carry it, such as
	// 2026.12.4-1112000000. The file being checked must carry it.
	Version string
	// nil when the release has no such file
	Sha256Sums []byte
	Sig        []byte
	Sigs       []byte
}

// Verdict is the result of a check that passed.
type Verdict struct {
	// the state that was applied: Policy.State, or State2 from RequireBothFrom
	State   State
	Ed25519 Outcome
	MlDsa87 Outcome
	// Sha256 is the hash (lower hex) the signed list gives for the file. It is
	// "" only for an unsigned release that State0 lets install on its digest.
	Sha256 string
	// Log says what was checked. An updater writes it to its log; in State0
	// and State1 it is the only place a missing or bad ML-DSA-87 shows.
	Log []string
}

// Check applies policy to a release and returns the hash the file must have.
// An error means: do not install, and delete the download.
func Check(policy Policy, keys Keys, release Release, fileName string) (*Verdict, error) {
	if release.Version == "" || !strings.Contains(fileName, release.Version) {
		return nil, fmt.Errorf("%s does not carry the release version %q", fileName, release.Version)
	}
	releaseVersion, err := parseVersion(release.Version)
	if err != nil {
		return nil, err
	}
	verdict := &Verdict{State: policy.State}
	if policy.RequireBothFrom != "" && policy.State < State2 {
		from, err := parseVersion(policy.RequireBothFrom)
		if err != nil {
			return nil, fmt.Errorf("built-in RequireBothFrom: %w", err)
		}
		if !releaseVersion.less(from) {
			verdict.State = State2
			verdict.Log = append(verdict.Log, fmt.Sprintf("release %s is at or above %s: both signatures are demanded", release.Version, policy.RequireBothFrom))
		}
	}

	if release.Sha256Sums == nil {
		if release.Sig != nil || release.Sigs != nil {
			return nil, fmt.Errorf("the release has signatures but no %s", Sha256SumsName)
		}
	}

	sigLines, sigsErr := ParseSigs(release.Sigs)
	if release.Sigs != nil && sigsErr != nil {
		verdict.Log = append(verdict.Log, fmt.Sprintf("%s is unreadable: %v", SigsName, sigsErr))
	}
	if release.Sha256Sums != nil {
		verdict.Ed25519 = checkEd25519(keys, release.Sha256Sums, release.Sig, sigLines)
		verdict.MlDsa87 = checkMlDsa87(keys, release.Sha256Sums, sigLines)
		if release.Sigs != nil && sigsErr != nil {
			// Ed25519 still has SHA256SUMS.sig
			verdict.MlDsa87 = Bad
		}
	}
	verdict.Log = append(verdict.Log, fmt.Sprintf("signatures of release %s: ed25519 %s, ml-dsa-87 %s (state %d)", release.Version, verdict.Ed25519, verdict.MlDsa87, verdict.State))

	switch verdict.State {
	case State0:
		if verdict.Ed25519 == Bad {
			return nil, errors.New("the Ed25519 signature of SHA256SUMS does not verify")
		}
	case State1:
		if verdict.Ed25519 != Good {
			return nil, fmt.Errorf("the Ed25519 signature of SHA256SUMS is %s", verdict.Ed25519)
		}
	case State2:
		if verdict.Ed25519 != Good || verdict.MlDsa87 != Good {
			return nil, fmt.Errorf("both signatures are demanded: ed25519 %s, ml-dsa-87 %s", verdict.Ed25519, verdict.MlDsa87)
		}
	case State3:
		if verdict.MlDsa87 != Good {
			return nil, fmt.Errorf("the ML-DSA-87 signature of SHA256SUMS is %s", verdict.MlDsa87)
		}
	default:
		return nil, fmt.Errorf("unknown state %d", verdict.State)
	}

	trusted := verdict.MlDsa87 == Good || (verdict.State != State3 && verdict.Ed25519 == Good)
	if !trusted {
		// only State0 gets here: no good signature and none demanded
		verdict.Log = append(verdict.Log, fmt.Sprintf("release %s is not signed; only its digest is checked", release.Version))
		return verdict, nil
	}
	sum, err := lookupSum(release.Sha256Sums, fileName)
	if err != nil {
		return nil, err
	}
	verdict.Sha256 = sum
	return verdict, nil
}

// SigLine is one signature in SHA256SUMS.sigs.
type SigLine struct {
	Name      string
	KeyId     string
	Signature []byte
}

// One signature line, compiled on first use: a process that never reads a
// signature file does not carry it from init (the ios network extension's
// memory budget).
var sigLinePattern = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^([a-z0-9][a-z0-9-]{0,31}) ([0-9a-f]{16}) ([A-Za-z0-9+/]+={0,2})$`)
})

// ParseSigs reads SHA256SUMS.sigs strictly. nil reads as no lines.
func ParseSigs(sigs []byte) ([]SigLine, error) {
	if sigs == nil {
		return nil, nil
	}
	if SigsMaxSize < len(sigs) {
		return nil, fmt.Errorf("over %d bytes", SigsMaxSize)
	}
	text, ok := strings.CutSuffix(string(sigs), "\n")
	if !ok {
		return nil, errors.New("no newline at the end")
	}
	lines := strings.Split(text, "\n")
	if lines[0] != SigsHeader {
		return nil, fmt.Errorf("the first line is not %q", SigsHeader)
	}
	seen := map[string]bool{}
	var sigLines []SigLine
	for _, line := range lines[1:] {
		match := sigLinePattern().FindStringSubmatch(line)
		if match == nil {
			return nil, fmt.Errorf("bad line %q", truncate(line, 40))
		}
		signature, err := base64.StdEncoding.Strict().DecodeString(match[3])
		if err != nil {
			return nil, fmt.Errorf("bad base64 in a %s line", match[1])
		}
		key := match[1] + " " + match[2]
		if seen[key] {
			return nil, fmt.Errorf("repeated %s line", key)
		}
		seen[key] = true
		sigLines = append(sigLines, SigLine{Name: match[1], KeyId: match[2], Signature: signature})
	}
	return sigLines, nil
}

// RenderSigs writes SHA256SUMS.sigs.
func RenderSigs(sigLines []SigLine) []byte {
	var b bytes.Buffer
	b.WriteString(SigsHeader + "\n")
	for _, line := range sigLines {
		fmt.Fprintf(&b, "%s %s %s\n", line.Name, line.KeyId, base64.StdEncoding.EncodeToString(line.Signature))
	}
	return b.Bytes()
}

// KeyId is the first 8 bytes of SHA-256(name, a zero byte, public key), hex.
func KeyId(name string, publicKey []byte) string {
	h := sha256.New()
	h.Write([]byte(name))
	h.Write([]byte{0})
	h.Write(publicKey)
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// combine: a bad signature from a built-in key wins, as it means the files
// were changed or our signing is broken
func combine(outcomes []Outcome) Outcome {
	result := Missing
	for _, outcome := range outcomes {
		switch outcome {
		case Bad:
			return Bad
		case Good:
			result = Good
		}
	}
	return result
}

func checkEd25519(keys Keys, sums []byte, sig []byte, sigLines []SigLine) Outcome {
	var outcomes []Outcome
	if sig != nil {
		// SHA256SUMS.sig names no key: it must verify with one of ours
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
		outcome := Bad
		if err == nil && len(raw) == ed25519.SignatureSize {
			for _, key := range keys.Ed25519 {
				if ed25519.Verify(key, sums, raw) {
					outcome = Good
					break
				}
			}
		}
		outcomes = append(outcomes, outcome)
	}
	for _, line := range sigLines {
		if line.Name != Ed25519Name {
			continue
		}
		for _, key := range keys.Ed25519 {
			if KeyId(Ed25519Name, key) != line.KeyId {
				continue
			}
			if len(line.Signature) == ed25519.SignatureSize && ed25519.Verify(key, sums, line.Signature) {
				outcomes = append(outcomes, Good)
			} else {
				outcomes = append(outcomes, Bad)
			}
		}
	}
	return combine(outcomes)
}

func checkMlDsa87(keys Keys, sums []byte, sigLines []SigLine) Outcome {
	var outcomes []Outcome
	for _, line := range sigLines {
		if line.Name != MlDsa87Name {
			continue
		}
		for _, key := range keys.MlDsa87 {
			if KeyId(MlDsa87Name, key.Bytes()) != line.KeyId {
				continue
			}
			if len(line.Signature) == mldsa.MLDSA87SignatureSize && mldsa.Verify(key, sums, line.Signature, &mldsa.Options{Context: ReleaseContext}) == nil {
				outcomes = append(outcomes, Good)
			} else {
				outcomes = append(outcomes, Bad)
			}
		}
	}
	return combine(outcomes)
}

// lookupSum finds the one line for fileName in a signed SHA256SUMS.
func lookupSum(sums []byte, fileName string) (string, error) {
	found := ""
	for _, line := range strings.Split(string(sums), "\n") {
		sum, name, ok := strings.Cut(strings.TrimSuffix(line, "\r"), "  ")
		if !ok || name != fileName {
			continue
		}
		if len(sum) != 64 {
			return "", fmt.Errorf("the signed %s has a bad line for %s", Sha256SumsName, fileName)
		}
		if _, err := hex.DecodeString(sum); err != nil {
			return "", fmt.Errorf("the signed %s has a bad line for %s", Sha256SumsName, fileName)
		}
		if found != "" {
			return "", fmt.Errorf("the signed %s lists %s twice", Sha256SumsName, fileName)
		}
		found = strings.ToLower(sum)
	}
	if found == "" {
		return "", fmt.Errorf("the signed %s has no line for %s", Sha256SumsName, fileName)
	}
	return found, nil
}

// version is yyyy.m.d with an optional build number.
type version struct {
	parts [4]uint64
}

// Compiled on first use, as sigLinePattern.
var versionPattern = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^v?(\d{4})\.(\d{1,2})\.(\d{1,2})(?:[-+](\d+))?$`)
})

func parseVersion(s string) (version, error) {
	match := versionPattern().FindStringSubmatch(s)
	if match == nil {
		return version{}, fmt.Errorf("%q is not a release version (yyyy.m.d)", s)
	}
	v := version{}
	for i := 0; i < 4; i++ {
		if match[i+1] == "" {
			continue
		}
		n, err := strconv.ParseUint(match[i+1], 10, 64)
		if err != nil {
			return version{}, fmt.Errorf("%q is not a release version", s)
		}
		v.parts[i] = n
	}
	return v, nil
}

func (self version) less(other version) bool {
	for i := range self.parts {
		if self.parts[i] != other.parts[i] {
			return self.parts[i] < other.parts[i]
		}
	}
	return false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
