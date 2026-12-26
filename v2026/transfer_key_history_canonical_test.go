package connect

// The canonical reader (transfer_key_history_canonical.go) against the
// encoding/json path it stands in for.

import (
	"encoding/json"
	"errors"
	"math"
	"math/rand/v2"
	"testing"
)

// The canonical encodings of the golden records, v1 and v2.
func testClientKeyRegistrationGoldenEncodings() []string {
	return []string{goldenClientKeyG1, goldenClientKeyG2, goldenClientKeyV2G3, goldenClientKeyV2G4, goldenClientKeyV2N1}
}

// Registrations of both schemas with every field drawn from generator: values
// at the bounds of each width and between them, zero arrays and full ones.
// The records need not verify; the reader only decodes.
func testClientKeyRegistrationVariants(generator *rand.Rand, count int) []ClientKeyRegistration {
	unsigned := func(max uint64) uint64 {
		switch generator.IntN(6) {
		case 0:
			return 0
		case 1:
			return max
		case 2:
			return uint64(generator.IntN(10))
		case 3:
			return max - uint64(generator.IntN(10))
		default:
			return generator.Uint64N(max) + 1
		}
	}
	fill := func(out []byte) {
		switch generator.IntN(4) {
		case 0:
		case 1:
			for i := range out {
				out[i] = math.MaxUint8
			}
		default:
			for i := range out {
				out[i] = byte(unsigned(math.MaxUint8))
			}
		}
	}
	registrations := []ClientKeyRegistration{}
	for range count {
		var registration ClientKeyRegistration
		registration.Schema = clientKeyRegistrationSchema
		if generator.IntN(2) == 0 {
			registration.Schema = clientKeyRegistrationV2Schema
		}
		domain := &registration.Domain
		domain.ChainID = unsigned(math.MaxUint64)
		fill(domain.GenesisHash[:])
		domain.Netuid = uint16(unsigned(math.MaxUint16))
		fill(domain.Coordinator[:])
		fill(domain.SettlementVault[:])
		fill(domain.DeploymentIDHash[:])
		fill(domain.PolicyHash[:])
		domain.NoID = unsigned(math.MaxUint64)
		fill(registration.ClientID[:])
		if !registration.isV2() {
			fill(registration.NetworkID[:])
		}
		registration.Generation = unsigned(math.MaxUint64)
		registration.Present = generator.IntN(2) == 0
		fill(registration.PublicKey[:])
		fill(registration.PreviousHash[:])
		registration.EffectiveBoundary.Epoch = unsigned(math.MaxUint64)
		registration.EffectiveBoundary.Block = unsigned(math.MaxUint64)
		fill(registration.EffectiveBoundary.Hash[:])
		fill(registration.Signer[:])
		fill(registration.Signature[:])
		registrations = append(registrations, registration)
	}
	return registrations
}

// The reader's answer for encoded, checked against the encoding/json path's:
// what the reader decodes, the json path decodes to the same record, and what
// the json path decodes under one of the two schemas, the reader decodes
// too. Reports whether the reader decoded it.
func checkClientKeyRegistrationCanonicalReader(t *testing.T, encoded []byte) bool {
	t.Helper()
	var read ClientKeyRegistration
	readOk := readCanonicalClientKeyRegistration(encoded, &read)
	decoded, err := decodeClientKeyRegistrationJson(encoded)
	if readOk && (err != nil || decoded != read) {
		t.Fatalf("the reader decoded %q to %+v, the json path to %+v: %v", encoded, read, decoded, err)
	}
	if !readOk && err == nil && (decoded.Schema == clientKeyRegistrationSchema || decoded.Schema == clientKeyRegistrationV2Schema) {
		t.Fatalf("the json path decoded %q to %+v, the reader refused it", encoded, decoded)
	}
	if err != nil && !errors.Is(err, ErrClientKeyRegistrationInvalid) {
		t.Fatalf("the json path refused %q with %v", encoded, err)
	}
	return readOk
}

// Every canonical encoding of either schema, json.Marshal's, is read to the
// record encoding/json decodes; and no change of one byte, no byte dropped
// and no byte added makes the reader accept what the json path refuses or
// read it to another record. So decodeClientKeyRegistration answers as it
// did with encoding/json alone, for every input.
func TestClientKeyRegistrationCanonicalReaderMatchesJson(t *testing.T) {
	// a fixed seed, so a failure names its input
	generator := rand.New(rand.NewPCG(0x5eed, 0xc1e7))
	encodings := [][]byte{}
	for _, golden := range testClientKeyRegistrationGoldenEncodings() {
		encodings = append(encodings, []byte(golden))
	}
	for _, registration := range testClientKeyRegistrationVariants(generator, 256) {
		encoded, err := json.Marshal(registration)
		if err != nil {
			t.Fatal(err)
		}
		var read ClientKeyRegistration
		if !readCanonicalClientKeyRegistration(encoded, &read) || read != registration {
			t.Fatalf("the reader did not read %q back to %+v: %+v", encoded, registration, read)
		}
		encodings = append(encodings, encoded)
	}
	for _, encoded := range encodings {
		if !checkClientKeyRegistrationCanonicalReader(t, encoded) {
			t.Fatalf("the reader refused the canonical %q", encoded)
		}
	}

	// every position of a v1 and a v2 golden encoding, with the bytes that
	// matter to the grammar
	replacements := []byte("019af -\",]}xXt")
	mutated, accepted := 0, 0
	for _, encoded := range [][]byte{[]byte(goldenClientKeyG1), []byte(goldenClientKeyV2G3)} {
		check := func(candidate []byte) {
			mutated += 1
			if checkClientKeyRegistrationCanonicalReader(t, candidate) {
				accepted += 1
			}
		}
		for i := range encoded {
			check(append(append([]byte{}, encoded[:i]...), encoded[i+1:]...))
			for _, c := range replacements {
				if c != encoded[i] {
					candidate := append([]byte{}, encoded...)
					candidate[i] = c
					check(candidate)
				}
				check(append(append(append([]byte{}, encoded[:i]...), c), encoded[i:]...))
			}
		}
		check(append(append([]byte{}, encoded...), ' '))
		check(append(append([]byte{}, encoded...), '}'))
	}
	// a changed digit inside a value still reads, to another record
	if accepted == 0 {
		t.Fatal("no mutation was canonical")
	}
	t.Logf("%d canonical encodings, %d mutations of which %d canonical", len(encodings), mutated, accepted)
}

// The reader against the json path for any bytes, from the golden encodings.
func FuzzClientKeyRegistrationCanonicalReader(f *testing.F) {
	for _, golden := range testClientKeyRegistrationGoldenEncodings() {
		f.Add([]byte(golden))
	}
	f.Fuzz(func(t *testing.T, encoded []byte) {
		checkClientKeyRegistrationCanonicalReader(t, encoded)
	})
}

// The pin check reads a verified chain's first record, its head and its
// record at the pinned generation, and answers as it did over the whole
// chain: for chains of one to four generations, a pin at every generation
// from below the chain to past it, naming the generation's key or another,
// present or withdrawn, in the chain's domain or another.
func TestClientKeyPinExtendedByMatchesTheChain(t *testing.T) {
	// the check over the whole chain, as it was
	reference := func(self *ClientKeyPin, domainDigest [32]byte, chain []ClientKeyRegistration) error {
		if self.DomainDigest != domainDigest {
			return ErrClientKeyRegistrationInvalid
		}
		if self.Generation == 0 {
			return ErrClientKeyRegistrationInvalid
		}
		first := chain[0].Generation
		if chain[len(chain)-1].Generation < self.Generation {
			return ErrClientKeyRegistrationInvalid
		}
		switch {
		case first <= self.Generation:
			pinned := chain[self.Generation-first]
			if pinned.Generation != self.Generation || !pinned.Present || pinned.PublicKey != self.PublicKey {
				return ErrClientKeyRegistrationInvalid
			}
		case first == self.Generation+1:
			if !chain[0].Present || chain[0].PublicKey != self.PublicKey {
				return ErrClientKeyRegistrationInvalid
			}
		}
		return nil
	}
	domainDigest := [32]byte{0xd0}
	otherDomainDigest := [32]byte{0xd1}
	checks := 0
	for length := 1; length <= 4; length += 1 {
		for firstGeneration := uint64(1); firstGeneration <= 3; firstGeneration += 1 {
			chain := []ClientKeyRegistration{}
			for i := range length {
				chain = append(chain, ClientKeyRegistration{
					Generation: firstGeneration + uint64(i),
					Present:    i != 1,
					PublicKey:  testClientKeyPublicKey(byte(0x10 * (i + 1))),
				})
			}
			first, head := chain[0], chain[len(chain)-1]
			for generation := uint64(0); generation <= firstGeneration+uint64(length)+1; generation += 1 {
				for _, publicKey := range [][32]byte{testClientKeyPublicKey(byte(0x10 * (generation - firstGeneration + 1))), testClientKeyPublicKey(0xee)} {
					for _, pinDomainDigest := range [][32]byte{domainDigest, otherDomainDigest} {
						pin := ClientKeyPin{DomainDigest: pinDomainDigest, Generation: generation, PublicKey: publicKey}
						var pinned ClientKeyRegistration
						for _, registration := range chain {
							if registration.Generation == pin.Generation {
								pinned = registration
							}
						}
						want := reference(&pin, domainDigest, chain)
						got := pin.extendedBy(domainDigest, &first, &head, &pinned)
						if (want == nil) != (got == nil) || got != nil && !errors.Is(got, ErrClientKeyRegistrationInvalid) {
							t.Fatalf("chain %d-%d, pin %+v: extendedBy %v, over the chain %v", firstGeneration, head.Generation, pin, got, want)
						}
						checks += 1
					}
				}
			}
		}
	}
	t.Logf("%d checks", checks)
}
