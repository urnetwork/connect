package connect

import (
	mathrand "math/rand"
	"testing"
)

// The retired id set holds what a map holds through ids added and removed as
// the reassembler's ring adds and retires them, in an order that wraps its
// table and leaves runs of colliding ids.
func TestH3DatagramIdSetHoldsWhatAMapHolds(t *testing.T) {
	set := newH3DatagramIdSet(defaultH3DatagramReplayIds)
	held := map[uint64]bool{}
	order := make([]uint64, defaultH3DatagramReplayIds)
	offset := 0
	rng := mathrand.New(mathrand.NewSource(1))
	for i := range 100000 {
		var id uint64
		switch i % 3 {
		case 0:
			id = rng.Uint64() | 1
		case 1:
			// ids that share their low bits, as a sender's counter may
			id = uint64(i) << 32
		default:
			// an id seen before, or one just retired
			id = order[rng.Intn(len(order))]
			if id == 0 {
				id = 7
			}
		}
		if set.contains(id) != held[id] {
			t.Fatalf("step %d: the set holds %d: %v, the map: %v", i, id, set.contains(id), held[id])
		}
		if held[id] {
			continue
		}
		if old := order[offset]; old != 0 {
			set.remove(old)
			delete(held, old)
		}
		order[offset] = id
		offset = (offset + 1) % len(order)
		set.add(id)
		held[id] = true
	}
	for _, id := range order {
		if id != 0 && !set.contains(id) {
			t.Fatalf("the set lost %d", id)
		}
	}
	count := 0
	for _, slot := range set.slots {
		if slot != 0 {
			count += 1
		}
	}
	if count != len(held) {
		t.Fatalf("the set holds %d ids, the map %d", count, len(held))
	}
}
