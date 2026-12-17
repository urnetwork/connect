package releasesig

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"encoding/base64"
	"strconv"
	"strings"
	"time"
)

// What every updater built from this code trusts and demands. One constant per
// release; TestBuiltInPolicy holds them, so a change is always on purpose.
//
// Roll-out (design H4, section 4): release A is the first store release whose
// updaters check ML-DSA-87, and they only log it (State0). It is
// v2026.12.16-1126789500 (the 12-10 build never shipped). From the release
// after it, A+1, updaters demand a good Ed25519 signature (State1) and still
// only log ML-DSA-87, and a release dated RequireBothFrom or later needs both.
// RequireBothFrom is never written by hand: it is ReleaseA plus
// BothAfterReleaseADays (owner 2026-12-17: "A + 28 days, from A's real
// date"). Only an updater from A+1 on applies the date, and it installs only
// releases newer than itself, so the first release that must carry both is at
// least the second after A ("after 4 weeks and 2 releases"). A later release
// moves to State2.

// The built-in keys: for each kind a daily key and a spare. Today's Ed25519
// key is the daily one, the only key older updaters know. The other three
// came from the key ceremony of 2026-12-04; TestBuiltInKeysMatchCeremony
// holds them to its public file (testdata/public-keys.txt).
var (
	ed25519Daily = mustEd25519("Qm4V/UTZcuIRMFJuAzDhxf2CK6ycwxF0HFOcFhXBIYQ=")
	// key id 43c1edbd544356b7
	ed25519Spare = mustEd25519("ivegkIUuhT+0ozGXw876jPYIIpchOgVhWgED+e4AmBE=")
	// key id 82f01731c84c8e10
	mlDsa87Daily = mustMlDsa87s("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")[0]
	// key id b2c6d071a849bbf5
	mlDsa87Spare = mustMlDsa87s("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")[0]
)

// ReleaseKeys are the public keys our releases are signed with.
var ReleaseKeys = Keys{
	Ed25519: []ed25519.PublicKey{ed25519Daily, ed25519Spare},
	MlDsa87: []*mldsa.PublicKey{mlDsa87Daily, mlDsa87Spare},
}

// NoticeKeys sign key notices (notice.go): the two spares, together.
var NoticeKeys = Keys{
	Ed25519: []ed25519.PublicKey{ed25519Spare},
	MlDsa87: []*mldsa.PublicKey{mlDsa87Spare},
}

// ReleaseA is the day release A landed, as yyyy.m.d (UTC, unpadded): the
// later of the App Store's approval of 2026.12.16 (iOS and macOS) and Play
// production reaching 100%. It is the only date the policy names. Fill it in
// when A lands, before this release (A+1) merges; while it is empty
// TestBuiltInPolicy fails, so A+1 cannot merge without it. factury
// release/STORE-PLAN-1217.md (section 3) says where to read the day.
const ReleaseA = ""

// BothAfterReleaseADays is how long after release A both signatures are
// demanded.
const BothAfterReleaseADays = 28

// DefaultPolicy is what updaters demand now.
var DefaultPolicy = Policy{
	State:           State1,
	RequireBothFrom: requireBothFrom(ReleaseA),
}

// requireBothFrom is the day releaseA names plus BothAfterReleaseADays, as a
// release version (yyyy.m.d, unpadded, as warpctl writes it). It is "" when
// releaseA is not a day written that way. It reads the digits by hand rather
// than with versionPattern, so nothing compiles at init (lazy_init_test.go).
func requireBothFrom(releaseA string) string {
	parts := strings.Split(releaseA, ".")
	if len(parts) != 3 {
		return ""
	}
	var numbers [3]int
	for i, part := range parts {
		if part == "" || len(part) > 4 || (i > 0 && (len(part) > 2 || part[0] == '0')) {
			return ""
		}
		for _, c := range part {
			if c < '0' || '9' < c {
				return ""
			}
		}
		numbers[i], _ = strconv.Atoi(part)
	}
	day := time.Date(numbers[0], time.Month(numbers[1]), numbers[2], 0, 0, 0, 0, time.UTC)
	if day.Year() != numbers[0] || int(day.Month()) != numbers[1] || day.Day() != numbers[2] || len(parts[0]) != 4 {
		// not a calendar day (2026.2.30, 2026.13.1)
		return ""
	}
	both := day.AddDate(0, 0, BothAfterReleaseADays)
	return strconv.Itoa(both.Year()) + "." + strconv.Itoa(int(both.Month())) + "." + strconv.Itoa(both.Day())
}

func mustEd25519(encoded string) ed25519.PublicKey {
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(key) != ed25519.PublicKeySize {
		panic("bad built-in ed25519 key")
	}
	return ed25519.PublicKey(key)
}

func mustMlDsa87s(encodeds ...string) []*mldsa.PublicKey {
	var keys []*mldsa.PublicKey
	for _, encoded := range encodeds {
		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			panic("bad built-in ml-dsa-87 key")
		}
		key, err := mldsa.NewPublicKey(mldsa.MLDSA87(), raw)
		if err != nil {
			panic("bad built-in ml-dsa-87 key")
		}
		keys = append(keys, key)
	}
	return keys
}
