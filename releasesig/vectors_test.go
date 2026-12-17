package releasesig

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// testdata/vectors.json is the one set of cases every implementation of these
// rules runs: this package, the release program's copy, and the Windows
// updater's C++ check. It is made with throwaway keys from fixed seeds, so it
// is the same on every run; TestVectorsFileIsCurrent keeps it equal to
// makeVectors, and `go test -run TestVectorsFileIsCurrent -update` rewrites it.

var update = flag.Bool("update", false, "rewrite testdata/vectors.json")

const vectorsPath = "testdata/vectors.json"

type vectorFile struct {
	Format string              `json:"format"`
	Keys   map[string][]string `json:"keys"`
	Cases  []vectorCase        `json:"cases"`
}

// vectorCase is one release as an updater sees it. Want maps each state
// ("0".."3") to accept, accept-unsigned or refuse; RequireBothFrom applies to
// every state.
type vectorCase struct {
	Name            string            `json:"name"`
	Version         string            `json:"version"`
	File            string            `json:"file"`
	RequireBothFrom string            `json:"require_both_from,omitempty"`
	Sha256Sums      *string           `json:"sha256sums"`
	Sig             *string           `json:"sig"`
	Sigs            *string           `json:"sigs"`
	Want            map[string]string `json:"want"`
	Sha256          string            `json:"sha256,omitempty"`
}

func seed(label string) []byte {
	return bytes.Repeat([]byte(label), 32)[:32]
}

type vectorKeys struct {
	ed, otherEd    ed25519.PrivateKey
	daily, offline *mldsa.PrivateKey
	otherMl        *mldsa.PrivateKey
}

func newVectorKeys() vectorKeys {
	ml := func(label string) *mldsa.PrivateKey {
		key, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed(label))
		if err != nil {
			panic(err)
		}
		return key
	}
	return vectorKeys{
		ed:      ed25519.NewKeyFromSeed(seed("ed25519-daily")),
		otherEd: ed25519.NewKeyFromSeed(seed("ed25519-other")),
		daily:   ml("ml-dsa-87-daily"),
		offline: ml("ml-dsa-87-offline"),
		otherMl: ml("ml-dsa-87-other"),
	}
}

// trusted: the keys a test updater has built in (not otherEd, not otherMl)
func (self vectorKeys) trusted() Keys {
	return Keys{
		Ed25519: []ed25519.PublicKey{self.ed.Public().(ed25519.PublicKey)},
		MlDsa87: []*mldsa.PublicKey{self.daily.PublicKey(), self.offline.PublicKey()},
	}
}

func edLine(key ed25519.PrivateKey, sums []byte) SigLine {
	return SigLine{Name: Ed25519Name, KeyId: KeyId(Ed25519Name, key.Public().(ed25519.PublicKey)), Signature: ed25519.Sign(key, sums)}
}

func mlLine(key *mldsa.PrivateKey, sums []byte, context string) SigLine {
	sig, err := key.SignDeterministic(sums, &mldsa.Options{Context: context})
	if err != nil {
		panic(err)
	}
	return SigLine{Name: MlDsa87Name, KeyId: KeyId(MlDsa87Name, key.PublicKey().Bytes()), Signature: sig}
}

func sigFile(key ed25519.PrivateKey, sums []byte) []byte {
	return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, sums)) + "\n")
}

func b64(b []byte) *string {
	if b == nil {
		return nil
	}
	s := base64.StdEncoding.EncodeToString(b)
	return &s
}

func sumLine(content, name string) string {
	return fmt.Sprintf("%x  %s\n", sha256Of(content), name)
}

func sha256Of(content string) [32]byte {
	return sha256.Sum256([]byte(content))
}

func makeVectors() vectorFile {
	keys := newVectorKeys()
	const version = "2026.12.4-1112000000"
	const file = "urnetwork-provider-2026.12.4-1112000000-linux-amd64.tar.gz"
	other := "urnetwork-provider-2026.12.4-1112000000-darwin-arm64.tar.gz"
	sums := []byte(sumLine("darwin build", other) + sumLine("linux build", file))
	want := fmt.Sprintf("%x", sha256Of("linux build"))

	oldVersion := "2026.11.28-1111314070"
	oldSums := []byte(sumLine("old linux build", "urnetwork-provider-2026.11.28-1111314070-linux-amd64.tar.gz"))
	productSums := []byte(sumLine("app", "URnetwork-2026.12.4-1112000000-macos.zip"))
	altered := bytes.Replace(sums, []byte("linux-amd64"), []byte("linux-amd65"), 1)
	twice := append(bytes.Clone(sums), []byte(sumLine("linux build", file))...)

	both := func(s []byte) []byte {
		return RenderSigs([]SigLine{edLine(keys.ed, s), mlLine(keys.daily, s, ReleaseContext)})
	}
	sigsOnly := func(lines ...SigLine) []byte { return RenderSigs(lines) }
	good := both(sums)

	shortMl := mlLine(keys.daily, sums, ReleaseContext)
	shortMl.Signature = shortMl.Signature[:len(shortMl.Signature)-1]
	ourIdOtherKey := mlLine(keys.otherMl, sums, ReleaseContext)
	ourIdOtherKey.KeyId = KeyId(MlDsa87Name, keys.daily.PublicKey().Bytes())
	swappedEd, swappedMl := edLine(keys.ed, sums), mlLine(keys.daily, sums, ReleaseContext)
	swappedEd.Signature, swappedMl.Signature = swappedMl.Signature, swappedEd.Signature
	huge := append([]byte(SigsHeader+"\n"), bytes.Repeat([]byte("x"), SigsMaxSize)...)
	huge = append(huge, '\n')
	unknownKind := append(bytes.Clone(good), []byte("slh-dsa-256s 0011223344556677 "+base64.StdEncoding.EncodeToString([]byte("a future kind"))+"\n")...)

	accept, unsigned, refuse := "accept", "accept-unsigned", "refuse"
	states := func(s0, s1, s2, s3 string) map[string]string {
		return map[string]string{"0": s0, "1": s1, "2": s2, "3": s3}
	}
	c := func(name string, sums, sig, sigs []byte, want map[string]string) vectorCase {
		return vectorCase{Name: name, Version: version, File: file, Sha256Sums: b64(sums), Sig: b64(sig), Sigs: b64(sigs), Want: want}
	}
	cases := []vectorCase{
		c("both signatures right", sums, sigFile(keys.ed, sums), good, states(accept, accept, accept, accept)),
		c("both, offline ml-dsa key instead of the daily one", sums, sigFile(keys.ed, sums),
			sigsOnly(edLine(keys.ed, sums), mlLine(keys.offline, sums, ReleaseContext)), states(accept, accept, accept, accept)),
		c("ml-dsa stripped from the .sigs file", sums, sigFile(keys.ed, sums), sigsOnly(edLine(keys.ed, sums)), states(accept, accept, refuse, refuse)),
		c(".sigs file missing (an old release)", sums, sigFile(keys.ed, sums), nil, states(accept, accept, refuse, refuse)),
		c("ed25519 stripped everywhere", sums, nil, sigsOnly(mlLine(keys.daily, sums, ReleaseContext)), states(accept, refuse, refuse, accept)),
		c(".sig missing, .sigs has both", sums, nil, good, states(accept, accept, accept, accept)),
		c("no signatures at all", sums, nil, nil, states(unsigned, refuse, refuse, refuse)),
		c("no files at all", nil, nil, nil, states(unsigned, refuse, refuse, refuse)),
		c("signatures but no SHA256SUMS", nil, sigFile(keys.ed, sums), good, states(refuse, refuse, refuse, refuse)),
		c("list altered", altered, sigFile(keys.ed, sums), good, states(refuse, refuse, refuse, refuse)),
		c("older release replayed whole", oldSums, sigFile(keys.ed, oldSums), both(oldSums), states(refuse, refuse, refuse, refuse)),
		c("older signatures on this list", sums, sigFile(keys.ed, oldSums), both(oldSums), states(refuse, refuse, refuse, refuse)),
		c("another product's list and signatures", productSums, sigFile(keys.ed, productSums), both(productSums), states(refuse, refuse, refuse, refuse)),
		c("ml-dsa from another key under our id", sums, sigFile(keys.ed, sums), sigsOnly(edLine(keys.ed, sums), ourIdOtherKey), states(accept, accept, refuse, refuse)),
		c("ml-dsa from another key under its own id", sums, sigFile(keys.ed, sums),
			sigsOnly(edLine(keys.ed, sums), mlLine(keys.otherMl, sums, ReleaseContext)), states(accept, accept, refuse, refuse)),
		c("ed25519 .sig from another key", sums, sigFile(keys.otherEd, sums), good, states(refuse, refuse, refuse, accept)),
		c("signatures swapped between lines", sums, sigFile(keys.ed, sums), sigsOnly(swappedEd, swappedMl), states(refuse, refuse, refuse, refuse)),
		c("ml-dsa signature cut short", sums, sigFile(keys.ed, sums), sigsOnly(edLine(keys.ed, sums), shortMl), states(accept, accept, refuse, refuse)),
		c("repeated line", sums, sigFile(keys.ed, sums), append(bytes.Clone(good), good[len(SigsHeader)+1:]...), states(accept, accept, refuse, refuse)),
		c("empty .sigs file", sums, sigFile(keys.ed, sums), []byte{}, states(accept, accept, refuse, refuse)),
		c(".sigs file over 64 KiB", sums, sigFile(keys.ed, sums), huge, states(accept, accept, refuse, refuse)),
		c("another first line", sums, sigFile(keys.ed, sums), append([]byte("urnetwork-signatures 2\n"), good[len(SigsHeader)+1:]...), states(accept, accept, refuse, refuse)),
		c("right key, label of another purpose", sums, sigFile(keys.ed, sums),
			sigsOnly(edLine(keys.ed, sums), mlLine(keys.daily, sums, "urnetwork-keys-1")), states(accept, accept, refuse, refuse)),
		c("right key, no label", sums, sigFile(keys.ed, sums), sigsOnly(edLine(keys.ed, sums), mlLine(keys.daily, sums, "")), states(accept, accept, refuse, refuse)),
		c("a third, unknown kind added", sums, sigFile(keys.ed, sums), unknownKind, states(accept, accept, accept, accept)),
		c("the list names the file twice", twice, sigFile(keys.ed, twice), both(twice), states(refuse, refuse, refuse, refuse)),
	}
	pinned := c("ml-dsa stripped, release at or above RequireBothFrom", sums, sigFile(keys.ed, sums), sigsOnly(edLine(keys.ed, sums)), states(refuse, refuse, refuse, refuse))
	pinned.RequireBothFrom = "2026.12.4"
	notYet := c("ml-dsa stripped, release below RequireBothFrom", sums, sigFile(keys.ed, sums), sigsOnly(edLine(keys.ed, sums)), states(accept, accept, refuse, refuse))
	notYet.RequireBothFrom = "2026.12.5"
	pinnedGood := c("both right, release at or above RequireBothFrom", sums, sigFile(keys.ed, sums), good, states(accept, accept, accept, accept))
	pinnedGood.RequireBothFrom = "2026.1.1"
	noVersion := c("file name without the release version", sums, sigFile(keys.ed, sums), good, states(refuse, refuse, refuse, refuse))
	noVersion.Version = oldVersion
	cases = append(cases, pinned, notYet, pinnedGood, noVersion)
	for i := range cases {
		for _, w := range cases[i].Want {
			if w == accept {
				cases[i].Sha256 = want
			}
		}
	}

	return vectorFile{
		Format: "urnetwork-releasesig-vectors 1",
		Keys: map[string][]string{
			Ed25519Name: {base64.StdEncoding.EncodeToString(keys.ed.Public().(ed25519.PublicKey))},
			MlDsa87Name: {base64.StdEncoding.EncodeToString(keys.daily.PublicKey().Bytes()), base64.StdEncoding.EncodeToString(keys.offline.PublicKey().Bytes())},
		},
		Cases: cases,
	}
}

func encodeVectors(v vectorFile) []byte {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		panic(err)
	}
	return append(b, '\n')
}

func TestVectorsFileIsCurrent(t *testing.T) {
	want := encodeVectors(makeVectors())
	if *update {
		if err := os.MkdirAll(filepath.Dir(vectorsPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(vectorsPath, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is not what makeVectors makes; run go test -run TestVectorsFileIsCurrent -update", vectorsPath)
	}
}

func decodeOptional(t *testing.T, s *string) []byte {
	t.Helper()
	if s == nil {
		return nil
	}
	b, err := base64.StdEncoding.DecodeString(*s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestVectors runs every case of the shared file in every state.
func TestVectors(t *testing.T) {
	raw, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var v vectorFile
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	keys := Keys{}
	for _, k := range v.Keys[Ed25519Name] {
		b, _ := base64.StdEncoding.DecodeString(k)
		keys.Ed25519 = append(keys.Ed25519, ed25519.PublicKey(b))
	}
	for _, k := range v.Keys[MlDsa87Name] {
		b, _ := base64.StdEncoding.DecodeString(k)
		key, err := mldsa.NewPublicKey(mldsa.MLDSA87(), b)
		if err != nil {
			t.Fatal(err)
		}
		keys.MlDsa87 = append(keys.MlDsa87, key)
	}
	if len(v.Cases) < 25 {
		t.Fatalf("only %d cases", len(v.Cases))
	}
	for _, vc := range v.Cases {
		release := Release{Version: vc.Version, Sha256Sums: decodeOptional(t, vc.Sha256Sums), Sig: decodeOptional(t, vc.Sig), Sigs: decodeOptional(t, vc.Sigs)}
		for _, state := range []State{State0, State1, State2, State3} {
			want := vc.Want[fmt.Sprint(int(state))]
			verdict, err := Check(Policy{State: state, RequireBothFrom: vc.RequireBothFrom}, keys, release, vc.File)
			got := "refuse"
			switch {
			case err != nil:
			case verdict.Sha256 == "":
				got = "accept-unsigned"
			default:
				got = "accept"
				if verdict.Sha256 != vc.Sha256 {
					t.Errorf("%s, state %d: sha256 %s, want %s", vc.Name, state, verdict.Sha256, vc.Sha256)
				}
			}
			if got != want {
				t.Errorf("%s, state %d: %s (%v), want %s", vc.Name, state, got, err, want)
			}
		}
	}
}

// The log is the only place State0 and State1 show a missing or bad ML-DSA-87.
func TestLogSaysWhatWasChecked(t *testing.T) {
	keys := newVectorKeys()
	sums := []byte(sumLine("x", "a-2026.12.4-1.zip"))
	verdict, err := Check(Policy{State: State0}, keys.trusted(), Release{Version: "2026.12.4-1", Sha256Sums: sums, Sig: sigFile(keys.ed, sums), Sigs: RenderSigs([]SigLine{edLine(keys.ed, sums)})}, "a-2026.12.4-1.zip")
	if err != nil {
		t.Fatal(err)
	}
	if verdict.Ed25519 != Good || verdict.MlDsa87 != Missing || !strings.Contains(strings.Join(verdict.Log, "\n"), "ed25519 good, ml-dsa-87 missing (state 0)") {
		t.Fatalf("%+v", verdict)
	}
}

func TestRenderParseRoundTrip(t *testing.T) {
	keys := newVectorKeys()
	sums := []byte("x")
	lines := []SigLine{edLine(keys.ed, sums), mlLine(keys.daily, sums, ReleaseContext)}
	rendered := RenderSigs(lines)
	if len(rendered) > 6400 {
		t.Fatalf("SHA256SUMS.sigs is %d bytes", len(rendered))
	}
	parsed, err := ParseSigs(rendered)
	if err != nil || len(parsed) != 2 || parsed[1].KeyId != lines[1].KeyId || !bytes.Equal(parsed[1].Signature, lines[1].Signature) {
		t.Fatalf("%v %+v", err, parsed)
	}
	for _, bad := range []string{"", "urnetwork-signatures 1", "urnetwork-signatures 1\n\n", "urnetwork-signatures 1\r\n",
		"urnetwork-signatures 1\ned25519 00112233445566 AAAA\n", "urnetwork-signatures 1\nED25519 0011223344556677 AAAA\n",
		"urnetwork-signatures 1\ned25519 0011223344556677 AA AA\n", "urnetwork-signatures 1\ned25519 0011223344556677 A\n"} {
		if _, err := ParseSigs([]byte(bad)); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

// builtInReleaseA is ReleaseA, or the test stops: release A+1 merges only once
// release A has landed and its day is filled in (owner 2026-12-17: "A + 28
// days, from A's real date").
func builtInReleaseA(t *testing.T) string {
	t.Helper()
	if ReleaseA == "" {
		t.Fatal("ReleaseA is empty: fill in the day release A landed (App Store approval and Play 100%, factury release/STORE-PLAN-1217.md section 3) before release A+1 merges")
	}
	return ReleaseA
}

// TestBuiltInPolicy holds what updaters built from this code demand.
func TestBuiltInPolicy(t *testing.T) {
	if DefaultPolicy.State != State1 {
		t.Fatalf("state %d: from release A+1 updaters demand Ed25519 (State1); moving to State2 is a release of its own (design H4, section 4)", DefaultPolicy.State)
	}
	if len(ReleaseKeys.Ed25519) == 0 || base64.StdEncoding.EncodeToString(ReleaseKeys.Ed25519[0]) != "Qm4V/UTZcuIRMFJuAzDhxf2CK6ycwxF0HFOcFhXBIYQ=" {
		t.Fatal("the Ed25519 key older updaters know must stay built in, first")
	}
	// without a built-in ML-DSA-87 key, demanding it would refuse every release
	if len(ReleaseKeys.MlDsa87) < 2 {
		t.Fatal("demanding ML-DSA-87 needs the daily and the spare key built in")
	}
	if BothAfterReleaseADays != 28 {
		t.Fatalf("both signatures %d days after release A; the owner's rule is 28", BothAfterReleaseADays)
	}
	releaseA := builtInReleaseA(t)
	// release A is the 2026.12.16 store release, so it landed no earlier
	if versionDate(t, releaseA).Before(versionDate(t, "2026.12.16")) {
		t.Fatalf("ReleaseA %s is before release A's build, 2026.12.16", releaseA)
	}
	// both are demanded from exactly release A's day plus 28 days
	want := dateVersion(versionDate(t, releaseA).AddDate(0, 0, 28))
	if DefaultPolicy.RequireBothFrom != want {
		t.Fatalf("RequireBothFrom %q: release A+1 demands both signatures from release A's day %s plus 28 days, %s", DefaultPolicy.RequireBothFrom, releaseA, want)
	}
}

// requireBothFrom adds 28 days to the day it is given, across months, years
// and leap days, and gives nothing for anything that is not a day written
// yyyy.m.d.
func TestRequireBothFromIsReleaseAPlus28Days(t *testing.T) {
	// years far from release A, so no row can be the built-in day
	for releaseA, want := range map[string]string{
		"2030.12.16": "2031.1.13",
		"2030.12.23": "2031.1.20",
		"2030.12.31": "2031.1.28",
		"2031.1.4":   "2031.2.1",
		"2031.2.1":   "2031.3.1",
		"2032.2.1":   "2032.2.29",
		"2032.2.10":  "2032.3.9",
		// not a day written yyyy.m.d
		"":                      "",
		"2030.12":               "",
		"2030.12.23.1":          "",
		"v2030.12.23":           "",
		"2030.12.23-1127000000": "",
		"2030.12.03":            "",
		"2030.2.30":             "",
		"2030.13.1":             "",
		"2030.0.1":              "",
		"2030.12.+3":            "",
		"30.12.23":              "",
		"2030.12.a":             "",
	} {
		if got := requireBothFrom(releaseA); got != want {
			t.Errorf("requireBothFrom(%q) = %q, want %q", releaseA, got, want)
		}
	}
}

// The policy names one date, ReleaseA; RequireBothFrom and every test date
// follow from it. Nothing else in the module writes the built-in date by hand:
//   - this package's sources hold no release-day literal but ReleaseA's;
//   - no source in the module sets a Policy's RequireBothFrom to a literal;
//   - no Go file in the module names the both-signatures day the 12-10 plan
//     assumed (release A on 12-10), ReleaseA's day outside its constant, or
//     the day ReleaseA gives.
func TestNoOtherHardCodedReleaseDate(t *testing.T) {
	day := regexp.MustCompile(`"v?\d{4}\.\d{1,2}\.\d{1,2}`)
	literal := regexp.MustCompile(`RequireBothFrom:\s*"`)
	stale := []string{"2027.1.7"}
	if ReleaseA != "" {
		stale = append(stale, `"`+ReleaseA+`"`, `"`+DefaultPolicy.RequireBothFrom+`"`)
	}
	var checked int
	err := filepath.WalkDir("..", func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name := entry.Name(); path != ".." && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		checked++
		source := string(data)
		isTest := strings.HasSuffix(path, "_test.go")
		inPackage := filepath.Dir(path) == filepath.Join("..", "releasesig")
		for i, line := range strings.Split(source, "\n") {
			where := fmt.Sprintf("%s:%d", path, i+1)
			if inPackage && !isTest && day.MatchString(line) && !strings.HasPrefix(line, "const ReleaseA = ") {
				t.Errorf("%s: a release day other than ReleaseA's: %s", where, strings.TrimSpace(line))
			}
			if !isTest && literal.MatchString(line) {
				t.Errorf("%s: RequireBothFrom set by hand; it follows from ReleaseA: %s", where, strings.TrimSpace(line))
			}
			for _, date := range stale {
				if strings.Contains(line, date) && !strings.Contains(line, "stale := ") && !strings.HasPrefix(line, "const ReleaseA = ") {
					t.Errorf("%s: names %s; derive it from ReleaseA", where, date)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 100 {
		t.Fatalf("checked %d Go files; the walk did not reach the module", checked)
	}
}

// versionDate is the date of a release version (yyyy.m.d, with a build
// number or not).
func versionDate(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := parseVersion(s)
	if err != nil {
		t.Fatal(err)
	}
	return time.Date(int(v.parts[0]), time.Month(v.parts[1]), int(v.parts[2]), 0, 0, 0, 0, time.UTC)
}

// dateVersion is the release version of a date, unpadded as warpctl writes
// it.
func dateVersion(date time.Time) string {
	return fmt.Sprintf("%d.%d.%d", date.Year(), int(date.Month()), date.Day())
}

// builtInPolicyRelease is a release of version whose SHA256SUMS names one
// file, signed by the vector keys: Ed25519 (.sig and a .sigs line) when ed,
// the daily ML-DSA-87 key when ml.
func builtInPolicyRelease(keys vectorKeys, version string, ed bool, ml bool) (Release, string) {
	file := "urnetwork-provider-" + version + "-linux-amd64.tar.gz"
	sums := []byte(sumLine("linux build", file))
	release := Release{Version: version, Sha256Sums: sums}
	var lines []SigLine
	if ed {
		release.Sig = sigFile(keys.ed, sums)
		lines = append(lines, edLine(keys.ed, sums))
	}
	if ml {
		lines = append(lines, mlLine(keys.daily, sums, ReleaseContext))
	}
	if lines != nil {
		release.Sigs = RenderSigs(lines)
	}
	return release, file
}

// The built-in policy demands a good Ed25519 signature (State1): a release
// without one is refused, even with a good ML-DSA-87 signature, where State0
// let it through. With one it installs, and a missing ML-DSA-87 signature is
// only logged until RequireBothFrom.
func TestBuiltInPolicyDemandsEd25519(t *testing.T) {
	keys := newVectorKeys()
	// a release the day after release A
	version := dateVersion(versionDate(t, builtInReleaseA(t)).AddDate(0, 0, 1)) + "-1121000000"
	unsigned, file := builtInPolicyRelease(keys, version, false, false)
	mlOnly, _ := builtInPolicyRelease(keys, version, false, true)
	for name, release := range map[string]Release{
		"no signatures at all":       unsigned,
		"no files at all":            {Version: version},
		"ml-dsa-87 only, no ed25519": mlOnly,
	} {
		if verdict, err := Check(DefaultPolicy, keys.trusted(), release, file); err == nil {
			t.Errorf("%s: accepted (state %d, sha256 %q)", name, verdict.State, verdict.Sha256)
		} else if !strings.Contains(err.Error(), "Ed25519 signature of SHA256SUMS is missing") {
			t.Errorf("%s: %v", name, err)
		}
	}
	edOnly, _ := builtInPolicyRelease(keys, version, true, false)
	verdict, err := Check(DefaultPolicy, keys.trusted(), edOnly, file)
	if err != nil || verdict.State != State1 || verdict.Sha256 != fmt.Sprintf("%x", sha256Of("linux build")) ||
		!strings.Contains(strings.Join(verdict.Log, "\n"), "ed25519 good, ml-dsa-87 missing (state 1)") {
		t.Fatalf("ed25519 alone, before RequireBothFrom: %+v %v", verdict, err)
	}
}

// From RequireBothFrom on, the built-in policy demands both signatures: a
// release of that date or later without ML-DSA-87 is refused, and one of the
// day before is not. The date is the release's version, build number or not.
func TestBuiltInPolicyDemandsBothFromItsDate(t *testing.T) {
	keys := newVectorKeys()
	builtInReleaseA(t)
	from := DefaultPolicy.RequireBothFrom
	dayBefore := dateVersion(versionDate(t, from).AddDate(0, 0, -1))
	later := dateVersion(versionDate(t, from).AddDate(0, 1, 0))
	for _, c := range []struct {
		version string
		ml      bool
		// the state applied; State0 means refused
		wantState State
	}{
		{version: dayBefore + "-1130000000", ml: false, wantState: State1},
		{version: from, ml: false, wantState: State0},
		{version: from + "-1130100000", ml: false, wantState: State0},
		{version: later + "-1133000000", ml: false, wantState: State0},
		{version: dayBefore + "-1130000000", ml: true, wantState: State1},
		{version: from + "-1130100000", ml: true, wantState: State2},
		{version: later + "-1133000000", ml: true, wantState: State2},
	} {
		release, file := builtInPolicyRelease(keys, c.version, true, c.ml)
		verdict, err := Check(DefaultPolicy, keys.trusted(), release, file)
		if c.wantState == State0 {
			if err == nil || !strings.Contains(err.Error(), "both signatures are demanded: ed25519 good, ml-dsa-87 missing") {
				t.Errorf("%s without ml-dsa-87: %+v %v", c.version, verdict, err)
			}
			continue
		}
		if err != nil || verdict.State != c.wantState || verdict.Sha256 != fmt.Sprintf("%x", sha256Of("linux build")) {
			t.Errorf("%s, ml-dsa-87 %v: %+v %v, want state %d", c.version, c.ml, verdict, err, c.wantState)
		}
	}
}

// The built-in keys are the key ceremony's public lines: testdata/public-keys.txt
// is a copy of the file the ceremony saved. Each line is "role kind keyid
// publickey", and each key id must be its key's.
func TestBuiltInKeysMatchCeremony(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "public-keys.txt"))
	if err != nil {
		t.Fatal(err)
	}
	lines := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 4 {
			t.Fatalf("not a public line: %q", line)
		}
		raw, err := base64.StdEncoding.DecodeString(fields[3])
		if err != nil {
			t.Fatal(err)
		}
		if KeyId(fields[1], raw) != fields[2] {
			t.Fatalf("%s %s: the key id is not the key's", fields[0], fields[1])
		}
		lines[fields[0]+" "+fields[1]] = fields[3]
	}
	b64 := base64.StdEncoding.EncodeToString
	if len(ReleaseKeys.Ed25519) != 2 || b64(ReleaseKeys.Ed25519[1]) != lines["spare ed25519"] {
		t.Fatal("ReleaseKeys.Ed25519 must be today's key, then the spare of testdata/public-keys.txt")
	}
	if len(ReleaseKeys.MlDsa87) != 2 || b64(ReleaseKeys.MlDsa87[0].Bytes()) != lines["daily ml-dsa-87"] || b64(ReleaseKeys.MlDsa87[1].Bytes()) != lines["spare ml-dsa-87"] {
		t.Fatal("ReleaseKeys.MlDsa87 must be the daily, then the spare key of testdata/public-keys.txt")
	}
	// notices are signed by the two spares, and only by them
	if len(NoticeKeys.Ed25519) != 1 || b64(NoticeKeys.Ed25519[0]) != lines["spare ed25519"] ||
		len(NoticeKeys.MlDsa87) != 1 || b64(NoticeKeys.MlDsa87[0].Bytes()) != lines["spare ml-dsa-87"] {
		t.Fatal("NoticeKeys must be the spare Ed25519 and the spare ML-DSA-87 key of testdata/public-keys.txt")
	}
	// the build machine's key signs only the builder's own list, never a
	// release: updaters must not trust it
	if lines["build ml-dsa-87"] == "" {
		t.Fatal("testdata/public-keys.txt has no build ml-dsa-87 line")
	}
	for _, key := range append(append([]*mldsa.PublicKey{}, ReleaseKeys.MlDsa87...), NoticeKeys.MlDsa87...) {
		if b64(key.Bytes()) == lines["build ml-dsa-87"] {
			t.Fatal("the build machine's key must not be a release or notice key")
		}
	}
	// the build key made in the nightly's launchd context (2026-12-04); the
	// one made before it in a terminal could not sign there and is retired
	if !strings.Contains(string(data), "\nbuild ml-dsa-87 f16e7e1d7bd53451 ") || strings.Contains(string(data), "dffce3700fc77f9b") {
		t.Fatal("testdata/public-keys.txt must have the launchd-made build key f16e7e1d7bd53451, and not the retired dffce3700fc77f9b")
	}
}
