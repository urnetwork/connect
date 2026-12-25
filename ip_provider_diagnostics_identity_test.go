package connect

// The policy identity streams into its digest through a fixed scratch
// (securityPolicyIdentityWriter) instead of io.WriteString, which copied the
// 400 KB of CFAA tables on every provider build. These hold the streamed
// identity byte for byte to the one io.WriteString wrote (kept verbatim below
// as the reference) on fixed inputs, every policy kind the identity spells,
// and hold what one hash allocates to a bound a copy of the tables cannot
// meet.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"net/netip"
	"reflect"
	"runtime"
	"testing"
)

// The identity as it was written before it streamed, verbatim: the reference
// the streamed identity must equal byte for byte.
func writeSecurityPolicyIdentityWriteString(digest io.Writer, policy SecurityPolicy) {
	io.WriteString(digest, "urnetwork-security-policy-v1\x00")
	switch concrete := policy.(type) {
	case *reverseSecurityPolicy:
		io.WriteString(digest, "reverse\x00")
		writeSecurityPolicyIdentityWriteString(digest, concrete.policy)
	case *securityPolicy:
		io.WriteString(digest, "builtin\x00")
		configuration := struct {
			Cfaa *CfaaSecurityPolicySettings `json:"cfaa"`
			Dmca *DmcaSecurityPolicySettings `json:"dmca"`
			Web  *WebStandardSettings        `json:"web"`
			// the provider role's guard; absent in the client role, whose
			// digest is unchanged by it
			Local *ProviderLocalSecurityPolicySettings `json:"local,omitempty"`
		}{
			Cfaa: concrete.cfaa.settings,
			Dmca: concrete.dmca.settings,
			Web:  concrete.dmca.web.settings,
		}
		if concrete.providerLocal != nil {
			configuration.Local = concrete.providerLocal.settings
		}
		encoded, err := json.Marshal(configuration)
		if err != nil {
			panic(err)
		}
		digest.Write(encoded)
		io.WriteString(digest, "\x00cfaa4\x00")
		io.WriteString(digest, cfaaBlockedPrefixData)
		io.WriteString(digest, "\x00cfaa6\x00")
		io.WriteString(digest, cfaaBlockedPrefix6Data)
		io.WriteString(digest, "\x00meta\x00")
		for _, prefix := range metaNetworkPrefixes {
			io.WriteString(digest, prefix.String())
			io.WriteString(digest, "\n")
		}
	case *disableSecurityPolicy:
		io.WriteString(digest, "disabled\x00")
	default:
		io.WriteString(digest, "opaque\x00")
		io.WriteString(digest, reflect.TypeOf(policy).String())
		io.WriteString(digest, "\x00")
		io.WriteString(digest, BuildVersion())
	}
}

// SecurityPolicyHash as it was before the identity streamed, verbatim.
func securityPolicyHashWriteString(policy SecurityPolicy) string {
	if identity, ok := policy.(SecurityPolicyIdentity); ok {
		if value := identity.SecurityPolicyHash(); value != "" {
			return value
		}
	}
	digest := sha256.New()
	writeSecurityPolicyIdentityWriteString(digest, policy)
	return hex.EncodeToString(digest.Sum(nil))
}

// Every kind of policy the identity spells: the built-in policy in the client
// and provider roles, memory-bounded and not, either direction, disabled in
// either direction, and a custom policy.
func securityPolicyIdentityTestPolicies(ctx context.Context) []SecurityPolicy {
	return []SecurityPolicy{
		DefaultSecurityPolicy(ctx),
		Reverse(DefaultSecurityPolicy(ctx)),
		DefaultProviderSecurityPolicy(ctx),
		newNatProviderSecurityPolicy(ctx, DefaultRemoteUserNatProviderSettings(), false),
		newNatProviderSecurityPolicy(ctx, DefaultRemoteUserNatProviderSettings(), true),
		DisableSecurityPolicy(),
		Reverse(DisableSecurityPolicy()),
		&olderProviderTestPolicy{stats: DefaultSecurityPolicyStatsCollector()},
	}
}

// The streamed identity is the bytes io.WriteString wrote, and its digest the
// digest SecurityPolicyHash answered, for every kind of policy.
func TestSecurityPolicyIdentityStreamsTheWriteStringBytes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for _, policy := range securityPolicyIdentityTestPolicies(ctx) {
		var streamed bytes.Buffer
		var reference bytes.Buffer
		writeSecurityPolicyIdentity(&streamed, policy)
		writeSecurityPolicyIdentityWriteString(&reference, policy)
		if !bytes.Equal(streamed.Bytes(), reference.Bytes()) {
			t.Fatalf("the %T identity streamed %d bytes unlike the %d io.WriteString wrote", policy, streamed.Len(), reference.Len())
		}
		AssertEqual(t, SecurityPolicyHash(policy), securityPolicyHashWriteString(policy))
	}
}

// The digests that depend on neither the build nor the feed tables, pinned:
// the disabled policy in either direction.
func TestSecurityPolicyHashOfTheDisabledPolicyIsPinned(t *testing.T) {
	AssertEqual(t, SecurityPolicyHash(DisableSecurityPolicy()), securityPolicyHashWriteString(DisableSecurityPolicy()))
	AssertEqual(t, SecurityPolicyHash(DisableSecurityPolicy()), "9793fc91a95eee87ad6744911fc4f7a863125f4c7f0e763263f0806cf63a02bc")
	AssertEqual(t, SecurityPolicyHash(Reverse(DisableSecurityPolicy())), securityPolicyHashWriteString(Reverse(DisableSecurityPolicy())))
	AssertEqual(t, SecurityPolicyHash(Reverse(DisableSecurityPolicy())), "8006265180f22a2b66d2fb2c207c3be970cc2ccf8e2adc7ba665a5a3915e0d27")
}

// A prefix line is the prefix as String spells it and a newline, for the zero
// prefix and an invalid one too, which AppendTo spells differently.
func TestSecurityPolicyIdentityPrefixLineIsTheStringLine(t *testing.T) {
	prefixes := []netip.Prefix{
		{},
		netip.PrefixFrom(netip.MustParseAddr("192.0.2.1"), 33),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.51.100.7/32"),
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("2001:db8:0:1::/64"),
		netip.MustParsePrefix("::ffff:192.0.2.0/120"),
		netip.MustParsePrefix("0.0.0.0/0"),
		netip.MustParsePrefix("::/0"),
	}
	for _, prefix := range prefixes {
		AssertEqual(t, string(appendSecurityPolicyIdentityPrefixLine(nil, prefix)), prefix.String()+"\n")
	}
}

// The most one SecurityPolicyHash of the built-in policy may allocate: 4 KiB,
// about 1% of the feed tables (cfaaBlockedPrefixData, cfaaBlockedPrefix6Data)
// the identity covers, so no copy of them fits. Streamed, a hash allocates 2.4 KB: the identity writer and
// its 1 KiB scratch, the settings' json (under 1 KB), and the digest, its sum
// and their hex. Copied by io.WriteString, the tables made a hash allocate
// 408 KB, all of it garbage, on every provider build.
const securityPolicyHashAllocationBound = 4 * 1024

// One hash of the provider policy, as each provider build computes it,
// allocates under the bound. A reading is the heap bytes allocated across
// one hash; the fewest any of 16 hashes allocated is held to the bound, since
// another goroutine's allocations (the policies' own scans) can only raise a
// reading.
func TestSecurityPolicyHashAllocatesUnderBound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if len(cfaaBlockedPrefixData)+len(cfaaBlockedPrefix6Data) < 32*securityPolicyHashAllocationBound {
		t.Fatalf("the feed tables are %d bytes, under 32 times the bound", len(cfaaBlockedPrefixData)+len(cfaaBlockedPrefix6Data))
	}
	policies := []SecurityPolicy{
		DefaultProviderSecurityPolicy(ctx),
		newNatProviderSecurityPolicy(ctx, DefaultRemoteUserNatProviderSettings(), true),
	}
	for _, policy := range policies {
		// the json encoder caches its encoders on the first use
		SecurityPolicyHash(policy)
		var fewest uint64 = math.MaxUint64
		for range 16 {
			var before runtime.MemStats
			var after runtime.MemStats
			runtime.ReadMemStats(&before)
			SecurityPolicyHash(policy)
			runtime.ReadMemStats(&after)
			fewest = min(fewest, after.TotalAlloc-before.TotalAlloc)
		}
		t.Logf("a hash of the %T allocates %d bytes", policy, fewest)
		if securityPolicyHashAllocationBound < fewest {
			t.Errorf("a hash of the %T allocates %d bytes, over the %d bound", policy, fewest, securityPolicyHashAllocationBound)
		}
	}
}
