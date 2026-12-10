package connect

import (
	"net"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
)

// The tunnel address is the source of every packet a provider of the window
// receives, so it must carry nothing of the device: the same local networks
// always give the same address, and a real local subnet moves only its /24,
// never its host.
func TestTunnelLocalIpv4IsTheSameForEveryDevice(t *testing.T) {
	for _, c := range []struct {
		avoid []netip.Prefix
		want  netip.Addr
	}{
		{avoid: nil, want: netip.MustParseAddr("10.0.0.150")},
		{avoid: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, want: netip.MustParseAddr("10.0.0.150")},
		{avoid: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")}, want: netip.MustParseAddr("10.0.1.150")},
		{avoid: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/16")}, want: netip.MustParseAddr("10.1.0.150")},
		// every /24 taken falls back to the first
		{avoid: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, want: netip.MustParseAddr("10.0.0.150")},
	} {
		for range 16 {
			if got := TunnelLocalIpv4(c.avoid); got != c.want {
				t.Fatalf("tunnel address with local networks %v = %s, want %s", c.avoid, got, c.want)
			}
		}
	}
}

// A phone on a home lan that holds the tunnel's first /24 gets another subnet.
// The local networks are read from the interface table the family probes
// share, which enumerates with anet: Go's net.Interfaces fails on Android 11
// and later, which left the avoid list empty there and put the tunnel's host
// on the lan, hiding the lan device that holds it while the tunnel is up.
func TestTunnelLocalIpv4AvoidsTheLanTheInterfaceTableHolds(t *testing.T) {
	lan := netip.MustParsePrefix("10.0.0.0/24")
	// the table as anet reads it on such a phone: loopback, the wifi lan and
	// a cellular link
	restore := swapControlFamilyInterfaces(func() ([]controlFamilyInterface, error) {
		return []controlFamilyInterface{
			{
				name:  "lo",
				flags: net.FlagUp | net.FlagLoopback,
				addrs: []net.Addr{ipNet("127.0.0.1/8"), ipNet("::1/128")},
			},
			{
				name:  "wlan0",
				flags: net.FlagUp | net.FlagBroadcast | net.FlagMulticast,
				addrs: []net.Addr{ipNet("10.0.0.37/24"), ipNet("2001:db8:1::37/64")},
			},
			{
				name:  "rmnet_data0",
				flags: net.FlagUp | net.FlagPointToPoint,
				addrs: []net.Addr{ipNet("192.0.2.10/30")},
			},
		}, nil
	})
	defer restore()

	networks := LocalIpv4Networks()
	for _, want := range []netip.Prefix{lan, netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("192.0.2.8/30")} {
		found := false
		for _, network := range networks {
			if network == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("local networks %v leave out %s", networks, want)
		}
	}
	address := TunnelLocalIpv4(networks)
	if lan.Contains(address) {
		t.Fatalf("tunnel address %s is on the lan %s", address, lan)
	}
	if want := netip.MustParseAddr("10.0.1.150"); address != want {
		t.Fatalf("tunnel address = %s, want %s", address, want)
	}
}

// A device chooses its tunnel address as it is built, and the sdk's tests
// build devices inside synctest bubbles. The probes' shared read of the
// interface table holds a channel of the bubble that made it, which another
// bubble may not touch, so the address reads the table on its own: a device
// built in one bubble, while a probe's read made in another is fresh by the
// bubble's clock, still sees the table. Before, it took the shared read, and
// the runtime stopped the test process with "receive on synctest channel from
// outside bubble".
func TestLocalIpv4NetworksTakesNoSharedReadAcrossBubbles(t *testing.T) {
	// the production reuse window, which this package's tests turn off, on
	// the clock of whichever bubble reads
	defer swapControlFamilyProbeSettings(defaultControlFamilyProbeSettings())()
	// each restore also drops the read the first bubble leaves
	defer swapControlFamilyInterfaces(func() ([]controlFamilyInterface, error) {
		return []controlFamilyInterface{
			{name: "wlan0", flags: net.FlagUp | net.FlagBroadcast | net.FlagMulticast, addrs: []net.Addr{ipNet("10.0.0.37/24")}},
		}, nil
	})()

	// a probe's read, made in one bubble
	synctest.Test(t, func(t *testing.T) {
		if _, err := controlFamilyInterfaces(); err != nil {
			t.Fatal(err)
		}
	})
	// a device built in another, at the same time by its clock
	synctest.Test(t, func(t *testing.T) {
		networks := LocalIpv4Networks()
		if !slices.Contains(networks, netip.MustParsePrefix("10.0.0.0/24")) {
			t.Fatalf("local networks %v do not hold the lan the interface table holds", networks)
		}
	})
}
