//go:build linux && !android

package connect

// The interface table as linux answers it (hostControlFamilyInterfaces): the
// same table net gives, read with one dump of the addresses. Read from this
// host's own table; nothing leaves the machine and a failure prints no
// address.

import (
	"math"
	"net"
	"runtime"
	"slices"
	"testing"
)

// The bytes one call of f allocates, the least of five calls. Read in a process
// of the test's own (allocationsInFreshProcess).
func hostInterfaceTableAllocatedByteCount(f func()) int64 {
	least := int64(math.MaxInt64)
	var before runtime.MemStats
	var after runtime.MemStats
	for range 5 {
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)
		least = min(least, int64(after.TotalAlloc-before.TotalAlloc))
	}
	return least
}

// Reading the table costs the interface dump and one address dump, whatever
// the number of interfaces. Until 2026-12-18 each interface was asked for its
// own addresses, and linux answers that with a dump of every interface's: on
// a host with an interface per proxy the read was quadratic, and the two reads
// of a device's construction were up to a tenth of all it allocated.
func TestHostInterfaceTableReadsTheAddressesOnce(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Skipf("this host's interface table cannot be read: %v", err)
	}
	if len(interfaces) < 4 {
		// with so few interfaces a dump each is no more than twice one dump
		t.Skipf("this host has %d interfaces, the cost of a dump per interface needs 4", len(interfaces))
	}
	tableByteCount := hostInterfaceTableAllocatedByteCount(func() {
		hostControlFamilyInterfaces()
	})
	interfacesByteCount := hostInterfaceTableAllocatedByteCount(func() {
		net.Interfaces()
	})
	addrsByteCount := hostInterfaceTableAllocatedByteCount(func() {
		net.InterfaceAddrs()
	})
	t.Logf("the table of %d interfaces allocates %d bytes; the interfaces alone %d and every address %d",
		len(interfaces), tableByteCount, interfacesByteCount, addrsByteCount)
	if interfacesByteCount+2*addrsByteCount < tableByteCount {
		t.Fatalf("the table of %d interfaces allocates %d bytes, more than the interfaces (%d) and twice every address (%d)",
			len(interfaces), tableByteCount, interfacesByteCount, addrsByteCount)
	}
}

// Each interface holds the addresses net.Interface.Addrs gives it, in order.
func TestHostInterfaceTableHoldsWhatNetGives(t *testing.T) {
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Skipf("this host's interface table cannot be read: %v", err)
	}
	probed, err := hostControlFamilyInterfaces()
	if err != nil {
		t.Fatal(err)
	}
	if len(probed) != len(interfaces) {
		t.Fatalf("the table has %d interfaces, net gives %d", len(probed), len(interfaces))
	}
	addrStrings := func(addrs []net.Addr) []string {
		values := []string{}
		for _, addr := range addrs {
			values = append(values, addr.String())
		}
		return values
	}
	for i, iface := range interfaces {
		addrs, err := iface.Addrs()
		if err != nil {
			t.Fatal(err)
		}
		if probed[i].name != iface.Name || probed[i].flags != iface.Flags {
			t.Fatalf("interface %d differs from net's", i)
		}
		if !slices.Equal(addrStrings(probed[i].addrs), addrStrings(addrs)) {
			t.Fatalf("interface %d holds %d addresses that are not the %d net gives", i, len(probed[i].addrs), len(addrs))
		}
	}
}
