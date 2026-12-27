package connect

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A PQ-on client's hello asks for the directory signers' certificates and
// names those it holds; a PQ-off client's asks for nothing.
func TestExtenderHelloUrlAsksForDirectoryCertificatesWhenPostQuantum(t *testing.T) {
	ctx := context.Background()
	root := platformAuthTestKey(t, 0x01)
	signer := newPlatformSignatureTestSigner(t, root, 0x61, protocol.PlatformKeyPurposeExtenderDirectory)
	policy := newPlatformAuthTestPolicy(t, root, nil)
	policy.SetPostQuantum(false)

	for _, c := range []struct {
		policy *PlatformAuthPolicy
		want   string
	}{
		{policy: nil, want: "https://api.space.example/hello"},
		{policy: policy, want: "https://api.space.example/hello"},
	} {
		helloUrl, err := extenderHelloUrl(ctx, "https://api.space.example/path", c.policy)
		if err != nil || helloUrl != c.want {
			t.Fatalf("hello url = %q, %v; want %q", helloUrl, err, c.want)
		}
	}

	policy.SetPostQuantum(true)
	helloUrl, err := extenderHelloUrl(ctx, "https://api.space.example", policy)
	if err != nil || helloUrl != "https://api.space.example/hello?post_quantum=v1" {
		t.Fatalf("PQ-on hello url = %q, %v", helloUrl, err)
	}
	policy.HoldSignerCertificates(protocol.PlatformKeyPurposeExtenderDirectory, [][]byte{signer.certificate})
	helloUrl, err = extenderHelloUrl(ctx, "https://api.space.example", policy)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(helloUrl)
	if err != nil {
		t.Fatal(err)
	}
	asks, held := ParsePlatformSignatureRequest(parsed.Query())
	if !asks || len(held) != 1 || !PlatformCertificateHeld(held, signer.certificateHash) {
		t.Fatalf("PQ-on hello url = %q asks %t holds %v", helloUrl, asks, held)
	}
}

// The network client gives its directory the strategy's policy, and the
// directory signers' certificates a hello answers with go to it, so a record
// whose proof names one verifies.
func TestExtenderNetworkClientHelloCertificatesVerifyRecordProofs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := newTestClock()
	root := platformAuthTestKey(t, 0x01)
	signer := newPlatformSignatureTestSigner(t, root, 0x61, protocol.PlatformKeyPurposeExtenderDirectory)
	policy := newPlatformAuthTestPolicy(t, root, nil)

	rootSeed, err := NewExtenderKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	rootPrivateKey, err := ExtenderPrivateKeyFromSeed(rootSeed)
	if err != nil {
		t.Fatal(err)
	}
	directorySettings := DefaultExtenderDirectorySettings()
	directorySettings.Now = clock.Now
	directorySettings.NetworkHosts = []string{testExtenderNetworkHost}
	directory := NewExtenderDirectory(ctx, directorySettings)
	defer directory.Close()

	// every dial fails at once, as newTestDeadDialStrategy's: nothing here
	// reaches the network
	strategySettings := DefaultClientStrategySettings()
	strategySettings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			return nil, fmt.Errorf("no route in this test")
		},
		PacketConnFactory: func(ctx context.Context) (net.PacketConn, error) {
			return nil, fmt.Errorf("no packet endpoint in this test")
		},
	}
	strategySettings.PlatformAuthPolicy = policy
	clientStrategy := NewClientStrategy(ctx, strategySettings)
	defer clientStrategy.Close()

	settings := DefaultExtenderNetworkClientSettings()
	settings.Now = clock.Now
	settings.ProbeWindowCount = 0
	settings.MinBackoff = time.Hour
	settings.MaxBackoff = time.Hour
	settings.IpVersionSupported = func(ipVersion int) bool { return true }
	settings.Hello = func(ctx context.Context) (*ExtenderHelloResult, error) {
		return &ExtenderHelloResult{
			RootPublicKeyHexes:    []string{ExtenderKeySeedHex(rootPrivateKey.Public().(ed25519.PublicKey))},
			DirectoryCertificates: [][]byte{signer.certificate},
		}, nil
	}
	settings.ResolveDnsTxt = func(ctx context.Context, name string) ([]string, error) {
		return nil, nil
	}
	networkClient := NewExtenderNetworkClient(ctx, clientStrategy, directory, settings)
	defer networkClient.Close()
	select {
	case <-networkClient.initialHelloDone:
	case <-time.After(30 * time.Second):
		t.Fatal("the first hello never ended")
	}

	record := signTestRecordWithProof(t, directory, rootPrivateKey, signer, "192.0.2.81", clock.Now())
	if changed, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil || !changed {
		t.Fatalf("apply = %t, %v", changed, err)
	}
	if count := platformSignatureTestCount(policy, PlatformSignatureCheckExtenderDirectory, PlatformAuthOutcomeVerified); count != 1 {
		t.Fatalf("directory_verified = %d (%v)", count, policy.Stats().Outcomes)
	}
}
