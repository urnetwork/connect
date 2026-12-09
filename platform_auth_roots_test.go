package connect

import (
	"testing"
)

// The pinned roots parse, and there are none or two (the root and its
// spare): a change to them is a change of its own, after the owner's key
// ceremony, and changes this count on purpose.
func TestPlatformAuthRootsArePinned(t *testing.T) {
	roots, err := DefaultPlatformAuthRoots()
	if err != nil {
		t.Fatal(err)
	}
	if count := len(roots.KeyIds()); count != len(platformAuthRootPublicKeys) || (count != 0 && count != 2) {
		t.Fatalf("%d roots pinned from %d keys, want the root and its spare", count, len(platformAuthRootPublicKeys))
	}
}
