package connect

// The verified-chain cache (net_tls_chain_cache.go) against a fresh
// x509.Certificate.Verify of the same certificates, name, time and root pool.
// One cache answers thousands of random presentations in a row, so most of them
// find what earlier ones left in it, at the edges of every validity window,
// under other names and other pools, and with changed, missing and reordered
// certificates. It must never accept a chain a fresh verification refuses, and
// must not refuse one it accepts.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"slices"
	"testing"
	"time"

	utls "github.com/refraction-networking/utls"
)

// A synthetic pki with one certificate of every kind a verification decides on.
type vettedChainPki struct {
	now time.Time
	// every certificate, for the edges of their validity
	certificates []*x509.Certificate
	// what a server presents, leaf first, in der
	presentations [][][]byte
	rootA         *x509.Certificate
	rootB         *x509.Certificate
}

func newVettedChainPki(t *testing.T) *vettedChainPki {
	t.Helper()
	const day = 24 * time.Hour
	// a validity is whole seconds
	pki := &vettedChainPki{
		now: time.Unix(1_790_000_000, 0).UTC(),
	}
	newKey := func() *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	sign := func(template *x509.Certificate, notBefore time.Duration, notAfter time.Duration, parent *x509.Certificate, key *ecdsa.PrivateKey, signer *ecdsa.PrivateKey) *x509.Certificate {
		template.SerialNumber = big.NewInt(int64(1 + len(pki.certificates)))
		template.NotBefore = pki.now.Add(notBefore)
		template.NotAfter = pki.now.Add(notAfter)
		if parent == nil {
			parent = template
		}
		der, err := x509.CreateCertificate(cryptorand.Reader, template, parent, &key.PublicKey, signer)
		if err != nil {
			t.Fatal(err)
		}
		certificate, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		pki.certificates = append(pki.certificates, certificate)
		return certificate
	}
	authority := func(name string) *x509.Certificate {
		return &x509.Certificate{
			Subject:               pkix.Name{CommonName: name},
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign,
		}
	}
	leaf := func(dnsNames ...string) *x509.Certificate {
		return &x509.Certificate{
			Subject:     pkix.Name{CommonName: "parity leaf"},
			DNSNames:    dnsNames,
			KeyUsage:    x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
	}

	rootAKey, rootBKey, intermediateKey, constrainedKey := newKey(), newKey(), newKey(), newKey()
	impostorKey, leafKey := newKey(), newKey()
	pki.rootA = sign(authority("parity root a"), -3000*day, 3000*day, nil, rootAKey, rootAKey)
	pki.rootB = sign(authority("parity root b"), -2000*day, 45*day, nil, rootBKey, rootBKey)
	// one intermediate key certified by both roots, with a window inside its
	// leaves' under root b, so the two chains of a leaf end at different times
	intermediateA := sign(authority("parity intermediate"), -300*day, 300*day, pki.rootA, intermediateKey, rootAKey)
	intermediateB := sign(authority("parity intermediate"), -20*day, 20*day, pki.rootB, intermediateKey, rootBKey)
	constrainedTemplate := authority("parity constrained intermediate")
	constrainedTemplate.PermittedDNSDomainsCritical = true
	constrainedTemplate.PermittedDNSDomains = []string{"permitted.example"}
	constrained := sign(constrainedTemplate, -300*day, 300*day, pki.rootA, constrainedKey, rootAKey)
	// the intermediate's name under a key no root certified
	impostor := sign(authority("parity intermediate"), -300*day, 300*day, nil, impostorKey, impostorKey)

	exact := sign(leaf("api.parity.example"), -10*day, 10*day, intermediateA, leafKey, intermediateKey)
	wildcard := sign(leaf("*.wild.parity.example"), -60*day, 60*day, intermediateA, leafKey, intermediateKey)
	addressTemplate := leaf()
	addressTemplate.IPAddresses = []net.IP{net.ParseIP("192.0.2.1").To4(), net.ParseIP("2001:db8::1")}
	address := sign(addressTemplate, -60*day, 60*day, intermediateA, leafKey, intermediateKey)
	// only a common name, which names nothing
	nameless := sign(leaf(), -60*day, 60*day, intermediateA, leafKey, intermediateKey)
	clientTemplate := leaf("api.parity.example")
	clientTemplate.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	clientOnly := sign(clientTemplate, -60*day, 60*day, intermediateA, leafKey, intermediateKey)
	permitted := sign(leaf("api.permitted.example"), -60*day, 60*day, constrained, leafKey, constrainedKey)
	unpermitted := sign(leaf("api.parity.example"), -60*day, 60*day, constrained, leafKey, constrainedKey)
	// issued by a leaf, which is no authority
	underLeaf := sign(leaf("api.parity.example"), -5*day, 5*day, exact, leafKey, leafKey)
	forged := sign(leaf("api.parity.example"), -60*day, 60*day, impostor, leafKey, impostorKey)

	// the last byte of a certificate is in its signature
	changed := func(certificate *x509.Certificate) []byte {
		raw := slices.Clone(certificate.Raw)
		raw[len(raw)-1] ^= 1
		return raw
	}
	pki.presentations = [][][]byte{
		{exact.Raw, intermediateA.Raw},
		{exact.Raw, intermediateB.Raw},
		{exact.Raw, intermediateA.Raw, intermediateB.Raw},
		{exact.Raw, intermediateB.Raw, intermediateA.Raw},
		{wildcard.Raw, intermediateA.Raw},
		{wildcard.Raw, intermediateB.Raw},
		{wildcard.Raw, intermediateA.Raw, intermediateB.Raw},
		{address.Raw, intermediateA.Raw, intermediateB.Raw},
		{permitted.Raw, constrained.Raw},
		{exact.Raw, intermediateA.Raw, pki.rootA.Raw},
		// refused whatever the time
		{exact.Raw},
		{nameless.Raw, intermediateA.Raw},
		{clientOnly.Raw, intermediateA.Raw},
		{unpermitted.Raw, constrained.Raw},
		{underLeaf.Raw, exact.Raw, intermediateA.Raw},
		{forged.Raw, impostor.Raw},
		{forged.Raw, intermediateA.Raw},
		{changed(exact), intermediateA.Raw},
		{exact.Raw, changed(intermediateA)},
		{intermediateA.Raw},
		{pki.rootA.Raw},
	}
	return pki
}

func parseVettedChain(t *testing.T, rawCertificates [][]byte) []*x509.Certificate {
	t.Helper()
	certificates := []*x509.Certificate{}
	for _, rawCertificate := range rawCertificates {
		certificate, err := x509.ParseCertificate(rawCertificate)
		if err != nil {
			t.Fatal(err)
		}
		certificates = append(certificates, certificate)
	}
	return certificates
}

// What Go's tls makes of the certificates (crypto/tls verifyServerCertificate):
// parsed and verified anew, with nothing remembered.
func vettedChainVerify(t *testing.T, rawCertificates [][]byte, serverName string, now time.Time, rootPool *x509.CertPool) ([][]*x509.Certificate, error) {
	t.Helper()
	certificates := parseVettedChain(t, rawCertificates)
	intermediates := x509.NewCertPool()
	for _, certificate := range certificates[1:] {
		intermediates.AddCert(certificate)
	}
	return certificates[0].Verify(x509.VerifyOptions{
		DNSName:       serverName,
		Intermediates: intermediates,
		Roots:         rootPool,
		CurrentTime:   now,
	})
}

func TestTlsChainCacheMatchesAFreshVerify(t *testing.T) {
	parityRand := newVettedParityRand(t)
	pki := newVettedChainPki(t)

	newPool := func(certificates ...*x509.Certificate) *x509.CertPool {
		rootPool := x509.NewCertPool()
		for _, certificate := range certificates {
			rootPool.AddCert(certificate)
		}
		return rootPool
	}
	// the last pool gains root b half way, under the identity it registered with
	growingPool := newPool(pki.rootA)
	rootPools := []*x509.CertPool{
		newPool(pki.rootA),
		newPool(pki.rootB),
		newPool(pki.rootA, pki.rootB),
		newPool(),
		growingPool,
	}
	serverNames := []string{
		"api.parity.example",
		"API.Parity.Example",
		"api.parity.example.",
		"www.parity.example",
		"parity.example",
		"a.wild.parity.example",
		"b.wild.parity.example",
		"a.b.wild.parity.example",
		"wild.parity.example",
		"*.wild.parity.example",
		"192.0.2.1",
		"192.0.2.2",
		"2001:db8::1",
		"[2001:db8::1]",
		"api.permitted.example",
		"parity leaf",
		"api.parity.example ",
	}
	// the name each of the first presentations is certified for, so that most
	// verdicts turn on the time and the pool
	presentationServerNames := [][]string{
		{"api.parity.example"}, {"api.parity.example"}, {"api.parity.example"}, {"api.parity.example"},
		{"a.wild.parity.example"}, {"a.wild.parity.example", "b.wild.parity.example"}, {"a.wild.parity.example"},
		{"192.0.2.1", "2001:db8::1", "[2001:db8::1]"},
		{"api.permitted.example"}, {"api.parity.example."},
	}
	times := []time.Time{}
	for _, certificate := range pki.certificates {
		for _, edge := range []time.Time{certificate.NotBefore, certificate.NotAfter} {
			for _, offset := range []time.Duration{-time.Second, -1, 0, 1, time.Second} {
				times = append(times, edge.Add(offset))
			}
		}
	}
	zone := time.FixedZone("parity", -7*60*60)

	cacheNow := pki.now
	settings := defaultTlsVerifiedChainCacheSettings()
	settings.Now = func() time.Time {
		return cacheNow
	}
	// fewer than the presentations, names and pools make, so entries also leave
	settings.MaxEntryCount = 24
	cache := newTlsVerifiedChainCache(settings)
	for _, rootPool := range rootPools {
		cache.addRootPool(rootPool)
	}

	acceptCount, refuseCount := 0, 0
	// remembered verifications that answered, and that a fresh one now refuses
	reuseCount, staleCount := 0, 0
	const stepCount = 6000
	for step := range stepCount {
		if step == stepCount/2 {
			growingPool.AddCert(pki.rootB)
		}
		cacheNow = cacheNow.Add(time.Duration(parityRand.Int64N(int64(20 * time.Second))))

		presentationIndex := parityRand.IntN(len(pki.presentations))
		serverName := serverNames[parityRand.IntN(len(serverNames))]
		if parityRand.IntN(4) != 0 {
			presentationIndex = parityRand.IntN(len(presentationServerNames))
			names := presentationServerNames[presentationIndex]
			serverName = names[parityRand.IntN(len(names))]
		}
		rawCertificates := pki.presentations[presentationIndex]
		rootPool := rootPools[parityRand.IntN(len(rootPools))]
		now := pki.now.Add(time.Duration(parityRand.Int64N(int64(12*24*time.Hour))) - 6*24*time.Hour)
		if parityRand.IntN(3) != 0 {
			now = times[parityRand.IntN(len(times))]
		}
		if parityRand.IntN(2) == 0 {
			now = now.In(zone)
		}

		wantChains, wantErr := vettedChainVerify(t, rawCertificates, serverName, now, rootPool)

		config := &tls.Config{
			RootCAs:    rootPool,
			ServerName: serverName,
			Time: func() time.Time {
				return now
			},
		}
		certificates := parseVettedChain(t, rawCertificates)
		identity, ok := cache.rootPoolIdentity(rootPool)
		if !ok {
			t.Fatal("a registered pool has no identity")
		}
		_, remembered := cache.keyEntries[newTlsVerifiedChainKey(identity, serverName, certificates)]
		hitCount := cache.stats().HitCount

		// the three callers of a verification
		var chains [][]*x509.Certificate
		var err error
		switch step % 3 {
		case 0:
			chains, _, err = cache.verifyChain(identity, rootPool, serverName, now, certificates)
		case 1:
			verification := cache.verification(config)
			if verification == nil {
				t.Fatal("the cache does not serve a dial it should")
			}
			err = verification.verifyConnection(utls.ConnectionState{PeerCertificates: certificates})
			chains = verification.verifiedChains
			var verificationErr *utls.CertificateVerificationError
			if errors.As(err, &verificationErr) {
				err = verificationErr.Err
			}
		case 2:
			verifier := newDohTlsChainVerifier(cache, config, 1, "linux")
			if verifier == nil {
				t.Fatal("the cache does not serve a doh client it should")
			}
			dial := &dohTlsDial{
				verifier:   verifier,
				serverName: serverName,
				time:       config.Time,
			}
			err = dial.verifyConnection(tls.ConnectionState{PeerCertificates: certificates})
			if verified := dial.verified.Load(); verified != nil {
				chains = verified.verifiedChains
			}
			var verificationErr *tls.CertificateVerificationError
			if errors.As(err, &verificationErr) {
				err = verificationErr.Err
			}
		}

		reused := hitCount < cache.stats().HitCount
		if (err == nil) != (wantErr == nil) {
			t.Fatalf("step %d: presentation %d for %q at %s under pool %d (reused %t): cache says %v, a fresh verify %v",
				step, presentationIndex, serverName, now.Format(time.RFC3339Nano), slices.Index(rootPools, rootPool), reused, err, wantErr)
		}
		if err != nil {
			refuseCount += 1
			if err.Error() != wantErr.Error() {
				t.Fatalf("step %d: refused with %q, a fresh verify with %q", step, err, wantErr)
			}
			if len(chains) != 0 {
				t.Fatalf("step %d: refused with %d chains", step, len(chains))
			}
			if remembered {
				staleCount += 1
			}
			continue
		}
		acceptCount += 1
		if reused {
			reuseCount += 1
		}
		// a remembered verification can hold fewer chains than a fresh one
		// builds, never one it does not build
		if len(chains) == 0 || !reused && len(chains) != len(wantChains) {
			t.Fatalf("step %d: %d chains, a fresh verify %d", step, len(chains), len(wantChains))
		}
		for _, chain := range chains {
			if !slices.ContainsFunc(wantChains, func(wantChain []*x509.Certificate) bool {
				return slices.EqualFunc(chain, wantChain, (*x509.Certificate).Equal)
			}) {
				t.Fatalf("step %d: a chain a fresh verify does not build", step)
			}
		}
	}
	stats := cache.stats()
	t.Logf("%d accepted (%d from the cache), %d refused (%d of them remembered at another time), %d evicted",
		acceptCount, reuseCount, refuseCount, staleCount, stats.EvictCount)
	if reuseCount < 100 || staleCount < 50 || refuseCount-staleCount < 200 || stats.EvictCount == 0 {
		t.Fatal("the steps do not exercise the cache")
	}
}
