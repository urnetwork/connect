package connect

// QD-1523, beside C6a: `CfaaSecurityPolicySettings.PublicUnicastPrefixes` names
// prefixes the public-unicast rule judges public unicast whatever IANA's tables
// say, as the sidecar names its network's overlay block, a /16 of
// 100.64.0.0/10. A destination inside one passes that rule alone: the shared
// address space drop still runs before it, the static rules and DPI after it,
// and the rest of 100.64.0.0/10 keeps the not-public Incident. Empty, the
// default, changes no verdict and no policy identity.

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"testing"

	"github.com/urnetwork/connect/protocol"
)

var (
	// an overlay block: a /16 inside 100.64.0.0/10
	publicPrefixBlock    = netip.MustParsePrefix("100.80.0.0/16")
	publicPrefixInsideIp = net.ParseIP("100.80.7.20").To4()
	// the shared address space past the block
	publicPrefixOutsideIp = net.ParseIP("100.81.0.1").To4()
)

func publicPrefixPolicy(ctx context.Context, drop bool, prefixes []netip.Prefix) (SecurityPolicy, *SecurityPolicyStatsCollector) {
	settings := DefaultCfaaSecurityPolicySettings()
	settings.DropSharedAddressSpace = drop
	settings.PublicUnicastPrefixes = prefixes
	stats := DefaultSecurityPolicyStatsCollector()
	policy := NewSecurityPolicy(ctx, settings, DefaultDmcaSecurityPolicySettings(), DefaultWebStandardSettings(), stats)
	return policy, stats
}

// Every public-rule path, the provider's view through Reverse among them, lets
// a destination inside a named prefix through the public-unicast rule, a
// v4-mapped one too, and still counts the shared-address reason beside the
// verdict, which is what the drop would decide instead. An address of the
// shared address space past the prefix keeps the not-public Incident.
func TestPublicUnicastPrefixesPassTheirDestinationsOnEveryPublicRulePath(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	prefixes := []netip.Prefix{publicPrefixBlock}
	destinations := []struct {
		ip      net.IP
		version int
	}{
		{ip: publicPrefixInsideIp, version: 4},
		{ip: net.ParseIP("::ffff:100.80.7.20"), version: 6},
	}
	for _, entry := range sharedAddressEntries() {
		for _, destination := range destinations {
			policy, stats := publicPrefixPolicy(ctx, false, prefixes)
			ipPath := sharedAddressPath(destination.ip, destination.version, IpProtocolUdp, 8080)
			result, err := entry.inspect(policy, protocol.ProvideMode_Public, ipPath)
			if err != nil {
				t.Fatal(err)
			}
			if result != SecurityPolicyResultAllow {
				t.Errorf("%s %s: result %s, want allow", entry.name, destination.ip, result)
			}
			port := newSecurityDestinationPort(ipPath)
			reasons := stats.Reasons(false)
			if count := reasons[SecurityPolicyReasonNotPublic][port]; count != 0 {
				t.Errorf("%s %s: not-public counted %d, want none", entry.name, destination.ip, count)
			}
			if count := reasons[SecurityPolicyReasonSharedAddressSpace][port]; count != entry.packetCount {
				t.Errorf("%s %s: shared-address count %d, want %d", entry.name, destination.ip, count, entry.packetCount)
			}
		}

		policy, stats := publicPrefixPolicy(ctx, false, prefixes)
		ipPath := sharedAddressPath(publicPrefixOutsideIp, 4, IpProtocolUdp, 8080)
		result, err := entry.inspect(policy, protocol.ProvideMode_Public, ipPath)
		if err != nil {
			t.Fatal(err)
		}
		if result != SecurityPolicyResultIncident {
			t.Errorf("%s past the prefix: result %s, want incident", entry.name, result)
		}
		if count := stats.Reasons(false)[SecurityPolicyReasonNotPublic][newSecurityDestinationPort(ipPath)]; count != entry.packetCount {
			t.Errorf("%s past the prefix: not-public counted %d, want %d", entry.name, count, entry.packetCount)
		}
	}
}

// With the drop on, a destination inside a named prefix is still dropped as
// shared address space on every public-rule path: the drop runs before the
// public-unicast rule the prefix speaks to.
func TestPublicUnicastPrefixesKeepTheSharedAddressDrop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for _, entry := range sharedAddressEntries() {
		policy, stats := publicPrefixPolicy(ctx, true, []netip.Prefix{publicPrefixBlock})
		ipPath := sharedAddressPath(publicPrefixInsideIp, 4, IpProtocolUdp, 8080)
		result, err := entry.inspect(policy, protocol.ProvideMode_Public, ipPath)
		if err != nil {
			t.Fatal(err)
		}
		if result != SecurityPolicyResultDrop {
			t.Errorf("%s: result %s, want drop", entry.name, result)
		}
		if count := stats.Reasons(false)[SecurityPolicyReasonSharedAddressSpace][newSecurityDestinationPort(ipPath)]; count != entry.packetCount {
			t.Errorf("%s: shared-address count %d, want %d", entry.name, count, entry.packetCount)
		}
	}
}

// Past the public-unicast rule the static rules still judge a destination inside
// a named prefix: a privileged port and a BitTorrent port drop by the port
// policy, as they would at a public address.
func TestPublicUnicastPrefixesKeepTheStaticRules(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for _, port := range []int{22, 6881} {
		policy, _ := publicPrefixPolicy(ctx, false, []netip.Prefix{publicPrefixBlock})
		result, decision, err := inspectEgressDetailed(
			policy,
			protocol.ProvideMode_Public,
			sharedAddressPath(publicPrefixInsideIp, 4, IpProtocolTcp, port),
			nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		AssertEqual(t, result, SecurityPolicyResultDrop)
		AssertEqual(t, decision.reason, SecurityPolicyReasonCfaaDropPort)
		AssertEqual(t, decision.shadowReason, SecurityPolicyReasonSharedAddressSpace)
	}
}

// A same-network relationship never reaches the public rules, so a prefix
// changes nothing there, and with none named the prefix's own addresses keep
// the not-public Incident, as connect's main decides them.
func TestPublicUnicastPrefixesChangeNothingUnnamed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for _, prefixes := range [][]netip.Prefix{nil, {}} {
		policy, _ := publicPrefixPolicy(ctx, false, prefixes)
		result, decision, err := inspectEgressDetailed(
			policy,
			protocol.ProvideMode_Public,
			sharedAddressPath(publicPrefixInsideIp, 4, IpProtocolUdp, 8080),
			nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		AssertEqual(t, result, SecurityPolicyResultIncident)
		AssertEqual(t, decision.reason, SecurityPolicyReasonNotPublic)
	}

	policy, _ := publicPrefixPolicy(ctx, false, []netip.Prefix{publicPrefixBlock})
	result, decision, err := inspectEgressDetailed(
		policy,
		protocol.ProvideMode_Network,
		sharedAddressPath(publicPrefixOutsideIp, 4, IpProtocolUdp, 8080),
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, result, SecurityPolicyResultAllow)
	AssertEqual(t, decision.reason, SecurityPolicyReasonNetwork)
}

// The setting defaults empty, and empty it is absent from the policy's identity,
// so a default policy publishes the hash and rules pin it would without the
// setting (TestSecurityPolicyRulesGenerationPin holds the pin). Named, the hash
// tells it apart in both directions, and the rules generation stays the build's.
func TestPublicUnicastPrefixesIdentity(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	settings := DefaultCfaaSecurityPolicySettings()
	if len(settings.PublicUnicastPrefixes) != 0 {
		t.Fatalf("the default names prefixes %v; that raises SecurityPolicyRulesGeneration", settings.PublicUnicastPrefixes)
	}
	encoded, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte("PublicUnicastPrefixes")) {
		t.Fatalf("the default settings encode the prefixes, which moves every default policy's hash: %s", encoded)
	}

	empty, _ := publicPrefixPolicy(ctx, false, []netip.Prefix{})
	named, _ := publicPrefixPolicy(ctx, false, []netip.Prefix{publicPrefixBlock})
	AssertEqual(t, SecurityPolicyHash(empty), SecurityPolicyHash(DefaultSecurityPolicy(ctx)))
	if SecurityPolicyHash(named) == SecurityPolicyHash(empty) {
		t.Fatal("the hash does not tell a policy with prefixes from one without")
	}
	if SecurityPolicyHash(Reverse(named)) == SecurityPolicyHash(Reverse(empty)) {
		t.Fatal("the reversed hash does not tell a policy with prefixes from one without")
	}
	AssertEqual(t, SecurityPolicyGeneration(named), SecurityPolicyRulesGeneration)
	AssertEqual(t, SecurityPolicyGeneration(Reverse(named)), SecurityPolicyRulesGeneration)
}

// A provider's `PublicUnicastPrefixes` reach the built-in policy it builds,
// memory-bounded or not, as a copy of the settings' slice; with none named its
// policy is the default one's. A custom generator's policy names its own, and
// the provider's prefixes are not read.
func TestNatProviderPolicyTakesItsPublicUnicastPrefixes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfaaOf := func(policy SecurityPolicy) *cfaaDetector {
		t.Helper()
		reverse, ok := policy.(*reverseSecurityPolicy)
		if !ok {
			t.Fatalf("provider policy %T is not reversed", policy)
		}
		builtin, ok := reverse.policy.(*securityPolicy)
		if !ok {
			t.Fatalf("provider policy wraps %T", reverse.policy)
		}
		return builtin.cfaa
	}
	for _, bounded := range []bool{false, true} {
		settings := DefaultRemoteUserNatProviderSettings()
		settings.PublicUnicastPrefixes = []netip.Prefix{publicPrefixBlock}
		cfaa := cfaaOf(newNatProviderSecurityPolicy(ctx, settings, bounded))
		settings.PublicUnicastPrefixes[0] = netip.MustParsePrefix("203.0.113.0/24")
		if !cfaa.publicUnicastPrefixesContain(publicPrefixInsideIp) {
			t.Errorf("bounded %t: the provider's policy does not hold its prefix", bounded)
		}
		if cfaa.publicUnicastPrefixesContain(publicPrefixOutsideIp) {
			t.Errorf("bounded %t: the provider's policy holds past its prefix", bounded)
		}
		if cfaa.publicUnicastPrefixesContain(net.ParseIP("203.0.113.7").To4()) {
			t.Errorf("bounded %t: the provider's policy shares the settings' slice", bounded)
		}

		defaults := cfaaOf(newNatProviderSecurityPolicy(ctx, DefaultRemoteUserNatProviderSettings(), bounded))
		if len(defaults.settings.PublicUnicastPrefixes) != 0 {
			t.Errorf("bounded %t: a default provider names prefixes %v", bounded, defaults.settings.PublicUnicastPrefixes)
		}
	}

	settings := DefaultRemoteUserNatProviderSettings()
	settings.PublicUnicastPrefixes = []netip.Prefix{publicPrefixBlock}
	settings.SecurityPolicyGenerator = func(ctx context.Context, stats *SecurityPolicyStatsCollector) SecurityPolicy {
		return Reverse(NewSecurityPolicy(ctx, DefaultCfaaSecurityPolicySettings(), DefaultDmcaSecurityPolicySettings(), DefaultWebStandardSettings(), stats))
	}
	if cfaaOf(newNatProviderSecurityPolicy(ctx, settings, false)).publicUnicastPrefixesContain(publicPrefixInsideIp) {
		t.Fatal("a custom generator's policy took the provider's prefixes")
	}
}

// A single-destination client builds its policy from its settings' generator:
// by default the client policy, which names no prefix, and with a generator
// that generator's policy, whatever the stats it is handed.
func TestRemoteUserNatClientBuildsItsSettingsPolicy(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), DefaultClientSettings())
	defer client.Cancel()
	destinations := []MultiHopId{RequireMultiHopId(NewId())}

	remote := NewRemoteUserNatClient(client, nil, destinations, protocol.ProvideMode_Public)
	defer remote.Close()
	if _, ok := remote.securityPolicy.(*securityPolicy); !ok {
		t.Fatalf("the default client runs %T, not the built-in policy", remote.securityPolicy)
	}
	AssertEqual(t, SecurityPolicyHash(remote.securityPolicy), SecurityPolicyHash(DefaultSecurityPolicy(ctx)))

	nilSettings := NewRemoteUserNatClientWithSettings(client, nil, destinations, protocol.ProvideMode_Public, nil, nil)
	defer nilSettings.Close()
	AssertEqual(t, SecurityPolicyHash(nilSettings.securityPolicy), SecurityPolicyHash(DefaultSecurityPolicy(ctx)))

	var generated SecurityPolicy
	settings := DefaultRemoteUserNatClientSettings()
	settings.SecurityPolicyGenerator = func(ctx context.Context, stats *SecurityPolicyStatsCollector) SecurityPolicy {
		cfaa := DefaultCfaaSecurityPolicySettings()
		cfaa.PublicUnicastPrefixes = []netip.Prefix{publicPrefixBlock}
		generated = NewSecurityPolicy(ctx, cfaa, DefaultDmcaSecurityPolicySettings(), DefaultWebStandardSettings(), stats)
		return generated
	}
	named := NewRemoteUserNatClientWithSettings(client, nil, destinations, protocol.ProvideMode_Public, nil, settings)
	defer named.Close()
	if generated == nil || named.securityPolicy != generated {
		t.Fatal("the client does not run its settings' policy")
	}
	result, err := named.securityPolicy.InspectEgress(
		protocol.ProvideMode_Public,
		sharedAddressPath(publicPrefixInsideIp, 4, IpProtocolUdp, 8080),
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, result, SecurityPolicyResultAllow)
}
