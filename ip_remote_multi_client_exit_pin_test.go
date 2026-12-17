package connect

import (
	"net/netip"
	"testing"
	"testing/synctest"
)

// Through the real send path: a flow to a pinned destination leaves through
// the pinned provider's exit, even when the race would place it on a better
// tier; with no exit of that provider it leaves through none; and a flow
// that starts after the unpin races as before.
func TestPinnedDestinationLeavesThroughItsExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		harness := newReraceHarness(t, []reraceExitSpec{
			{name: "a", tier: 0},
			{name: "b", tier: 1},
		}, nil)
		a, b := harness.exit("a"), harness.exit("b")
		destination := func(path *IpPath) netip.Addr {
			addr, _ := netip.AddrFromSlice(path.DestinationIp)
			return addr
		}

		// unpinned: the best tier takes the flow
		plain := reraceFlow(4, 0, 40001)
		harness.syn(plain)
		if len(a.syns(plain)) != 1 || len(b.syns(plain)) != 0 {
			t.Fatalf("an unpinned flow: A %d, B %d SYNs", len(a.syns(plain)), len(b.syns(plain)))
		}

		// pinned to B: B alone
		pinned := reraceFlow(4, 1, 40002)
		unpin := harness.multiClient.PinDestinationExit(destination(pinned), b.destination.Tail())
		harness.syn(pinned)
		if len(a.syns(pinned)) != 0 || len(b.syns(pinned)) != 1 {
			t.Fatalf("a pinned flow: A %d, B %d SYNs", len(a.syns(pinned)), len(b.syns(pinned)))
		}
		unpin()
		// an unpin removes its own pin only
		unpin()

		// pinned to a provider with no exit: nothing leaves
		orphan := reraceFlow(4, 2, 40003)
		unpinOrphan := harness.multiClient.PinDestinationExit(destination(orphan), NewId())
		harness.syn(orphan)
		if len(a.syns(orphan)) != 0 || len(b.syns(orphan)) != 0 {
			t.Fatalf("a flow pinned to no exit left: A %d, B %d SYNs", len(a.syns(orphan)), len(b.syns(orphan)))
		}
		unpinOrphan()

		// after the unpin a new flow to the same destination races as before
		after := reraceFlow(4, 1, 40004)
		harness.syn(after)
		if len(a.syns(after)) != 1 || len(b.syns(after)) != 0 {
			t.Fatalf("a flow after the unpin: A %d, B %d SYNs", len(a.syns(after)), len(b.syns(after)))
		}
	})
}
