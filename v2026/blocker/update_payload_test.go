package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/binary"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
)

const updatePayloadTestVersion = 1764300000

// the documented payload layout (connect ip_blocker_update.go): magic,
// version, pepper, three counts, then the tables
const updatePayloadTestHeaderLen = 8 + 8 + 32 + 3*4

func updatePayloadTestInputs(t *testing.T) (string, []uint64, []iprange, []ip6range) {
	t.Helper()
	pepper, err := makePepper(strings.Repeat("cd", 32))
	if err != nil {
		t.Fatal(err)
	}
	keys := hashHosts(pepper, map[string]bool{
		"ads.example.com":     true,
		"tracker.example.net": true,
		"x.y.example.org":     true,
	})
	ranges := []iprange{{lo: 0x01020304, hi: 0x010203ff}, {lo: 0x0a000000, hi: 0x0a0000ff}}
	ranges6 := []ip6range{{lo: netip.MustParseAddr("2001:db8::"), hi: netip.MustParseAddr("2001:db8::ff")}}
	return pepper, keys, ranges, ranges6
}

// Type-checks emitted source and returns one integer constant.
func generatedIntConstant(t *testing.T, source []byte, name string) int64 {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, outputFile, source, 0)
	if err != nil {
		t.Fatal(err)
	}
	stub, err := parser.ParseFile(fset, "ip_blocker_stub.go", "package connect\n\nvar blockerEmbeddedVersion int64\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := (&types.Config{}).Check("fixture", fset, []*ast.File{file, stub}, nil)
	if err != nil {
		t.Fatal(err)
	}
	object, ok := pkg.Scope().Lookup(name).(*types.Const)
	if !ok || object.Val().Kind() != constant.Int {
		t.Fatalf("%s is not an integer constant", name)
	}
	value, exact := constant.Int64Val(object.Val())
	if !exact {
		t.Fatalf("%s does not fit an int64", name)
	}
	return value
}

// For the same inputs, pepper and version the generator's two outputs, the
// embedded source and the network update payload, are byte for byte the same,
// and they encode one data set.
func TestEmitAndUpdatePayloadAreDeterministic(t *testing.T) {
	pepper, keys, ranges, ranges6 := updatePayloadTestInputs(t)
	results := []parsed{{f: feeds[0], disposition: feedDispositionAcceptedBlock}}

	source := emit("standard", updatePayloadTestVersion, pepper, keys, ranges, ranges6, results)
	if again := emit("standard", updatePayloadTestVersion, pepper, keys, ranges, ranges6, results); !bytes.Equal(source, again) {
		t.Fatal("emit is not deterministic")
	}
	payload, err := updatePayload(updatePayloadTestVersion, pepper, keys, ranges, ranges6)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := updatePayload(updatePayloadTestVersion, pepper, keys, ranges, ranges6); err != nil || !bytes.Equal(payload, again) {
		t.Fatalf("the update payload is not deterministic (%v)", err)
	}

	// the version reaches the runtime through the generated init
	if got := generatedIntConstant(t, source, "blockerGeneratedVersion"); got != updatePayloadTestVersion {
		t.Fatalf("blockerGeneratedVersion = %d, want %d", got, updatePayloadTestVersion)
	}
	if !strings.Contains(string(source), "func init() {\n\tblockerEmbeddedVersion = blockerGeneratedVersion\n}") {
		t.Fatal("the generated source does not set blockerEmbeddedVersion")
	}

	// the payload is the documented layout over the constants' exact bytes
	if string(payload[:8]) != "URBLKUP1" {
		t.Fatalf("payload magic %q", payload[:8])
	}
	if got := binary.BigEndian.Uint64(payload[8:]); got != updatePayloadTestVersion {
		t.Fatalf("payload version %d", got)
	}
	for i, want := range []int{len(keys), len(ranges), len(ranges6)} {
		if got := binary.BigEndian.Uint32(payload[48+i*4:]); int(got) != want {
			t.Fatalf("payload count %d = %d, want %d", i, got, want)
		}
	}
	bucketsEnd := updatePayloadTestHeaderLen + hostBucketBytes
	hostEnd := bucketsEnd + len(keys)*hostTailLen
	prefixEnd := hostEnd + len(ranges)*8
	if len(payload) != prefixEnd+len(ranges6)*32 {
		t.Fatalf("payload length %d", len(payload))
	}
	checkPackedStringConstants(t, source, map[string]string{
		"blockerPepper":             string(payload[16:48]),
		"blockerBlockedHostBuckets": string(payload[updatePayloadTestHeaderLen:bucketsEnd]),
		"blockerBlockedHostData":    string(payload[bucketsEnd:hostEnd]),
		"blockerBlockedPrefixData":  string(payload[hostEnd:prefixEnd]),
		"blockerBlockedPrefix6Data": string(payload[prefixEnd:]),
	})

	// a new version changes both outputs, and only the payload's version field
	newer, err := updatePayload(updatePayloadTestVersion+1, pepper, keys, ranges, ranges6)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(newer, payload) || !bytes.Equal(newer[:8], payload[:8]) || !bytes.Equal(newer[16:], payload[16:]) {
		t.Fatal("a new version changed more than the payload's version field")
	}
	if bytes.Equal(emit("standard", updatePayloadTestVersion+1, pepper, keys, ranges, ranges6, results), source) {
		t.Fatal("a new version left the emitted source unchanged")
	}

	// signed, the payload verifies as the apps verify it (test key, fixed seed)
	privateKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))
	signed, err := connect.SignBlockerUpdate(payload, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	update, err := connect.ParseBlockerUpdate(signed, []ed25519.PublicKey{privateKey.Public().(ed25519.PublicKey)}, connect.DefaultBlockerUpdateSettings().MaxFileBytes)
	if err != nil {
		t.Fatal(err)
	}
	if update.Version() != updatePayloadTestVersion {
		t.Fatalf("signed update version %d", update.Version())
	}
}

// The payload is written whole or not at all, and a failure is returned to
// the run, which warns and goes on, rather than exiting.
func TestWriteUpdatePayload(t *testing.T) {
	pepper, keys, ranges, ranges6 := updatePayloadTestInputs(t)
	dir := t.TempDir()
	if err := writeUpdatePayload(filepath.Join(dir, "missing", "payload"), updatePayloadTestVersion, pepper, keys, ranges, ranges6); err == nil {
		t.Fatal("wrote into a missing directory")
	}
	path := filepath.Join(dir, "payload")
	if err := writeUpdatePayload(path, updatePayloadTestVersion, pepper, keys, ranges, ranges6); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want, err := updatePayload(updatePayloadTestVersion, pepper, keys, ranges, ranges6)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(written, want) {
		t.Fatal("the written payload differs from the encoded one")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "payload" {
		t.Fatalf("the write left %d entries", len(entries))
	}
}
