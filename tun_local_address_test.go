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

// The interface table of a device whose own tunnel is up on `tun`, holding
// `tunnel` (an address with its prefix length), beside `others`.
func tunnelLocalAddressTestTable(tun string, tunnel string, others ...controlFamilyInterface) func() ([]controlFamilyInterface, error) {
	return func() ([]controlFamilyInterface, error) {
		interfaces := []controlFamilyInterface{
			{
				name:  "lo0",
				flags: net.FlagUp | net.FlagLoopback,
				addrs: []net.Addr{ipNet("127.0.0.1/8"), ipNet("::1/128")},
			},
			{
				name:  tun,
				flags: net.FlagUp | net.FlagPointToPoint,
				addrs: []net.Addr{ipNet(tunnel), ipNet("fd00:7572:6e65::2/64")},
			},
		}
		return append(interfaces, others...), nil
	}
}

// A device is built while the app's own tunnel holds the address the last
// device chose: apple captures before its device exists, with the last
// start's address, on its utun; android's tun0 and the windows adapter can be
// up when a device is built. The tunnel's own address is not a local network,
// so it does not move the new device's address, on any app's tun and at any of
// their prefix lengths. Before, its /24 counted, and each start moved the
// address to the other of two subnets (owner 2026-12-18).
func TestLocalIpv4NetworksLeavesOutTheTunnelsOwnAddress(t *testing.T) {
	wifi := controlFamilyInterface{
		name:  "en0",
		flags: net.FlagUp | net.FlagBroadcast | net.FlagMulticast,
		addrs: []net.Addr{ipNet("192.168.1.20/24")},
	}
	for _, c := range []struct {
		tun    string
		tunnel string
	}{
		// apple, at the settings builder's /24
		{tun: "utun4", tunnel: "10.0.0.150/24"},
		// android, alone
		{tun: "tun0", tunnel: "10.0.0.150/32"},
		// linux
		{tun: "urnet0", tunnel: "10.0.0.150/24"},
		// windows, by the adapter's friendly name
		{tun: "URnetwork", tunnel: "10.0.0.150/24"},
	} {
		func() {
			defer swapControlFamilyInterfaces(tunnelLocalAddressTestTable(c.tun, c.tunnel, wifi))()
			networks := LocalIpv4Networks()
			for _, network := range networks {
				if network.Contains(netip.MustParseAddr("10.0.0.150")) {
					t.Errorf("%s holding %s: local networks %v hold the tunnel's own address", c.tun, c.tunnel, networks)
				}
			}
			if !slices.Contains(networks, netip.MustParsePrefix("192.168.1.0/24")) {
				t.Errorf("%s holding %s: local networks %v leave out the lan", c.tun, c.tunnel, networks)
			}
			if got, want := TunnelLocalIpv4(networks), netip.MustParseAddr("10.0.0.150"); got != want {
				t.Errorf("%s holding %s: tunnel address = %s, want %s", c.tun, c.tunnel, got, want)
			}
		}()
	}
}

// Connect after connect, each device built while the tunnel holds the
// address the one before chose (apple's early capture with the saved
// address), the address stays where the device's other networks put it: on
// 10.0.0.0/24 with only a 192.168 lan, on 10.0.1.0/24 beside a 10.0.0.0/24
// lan. Before, it alternated, and each switch was a settings apply that could
// reset the connections made while the start captured.
func TestTunnelLocalIpv4StaysPutAcrossConnects(t *testing.T) {
	for _, c := range []struct {
		lan  string
		want netip.Addr
	}{
		{lan: "192.168.1.20/24", want: netip.MustParseAddr("10.0.0.150")},
		{lan: "10.0.0.37/24", want: netip.MustParseAddr("10.0.1.150")},
	} {
		lan := controlFamilyInterface{
			name:  "en0",
			flags: net.FlagUp | net.FlagBroadcast | net.FlagMulticast,
			addrs: []net.Addr{ipNet(c.lan)},
		}
		// the first start captures on connect's default, as apple's does
		// with no saved address
		address := TunnelLocalIpv4(nil)
		var addresses []netip.Addr
		for range 4 {
			func() {
				defer swapControlFamilyInterfaces(tunnelLocalAddressTestTable("utun4", netip.PrefixFrom(address, 24).String(), lan))()
				address = TunnelLocalIpv4(LocalIpv4Networks())
			}()
			addresses = append(addresses, address)
		}
		for _, address := range addresses {
			if address != c.want {
				t.Errorf("lan %s: tunnel addresses of four connects = %v, want %s each time", c.lan, addresses, c.want)
				break
			}
		}
	}
}

// Only the tunnel's own shape on a tunnel interface is left out. Another
// vpn's subnet on a tunnel interface (a WireGuard or corporate tunnel on
// darwin's utunN, ipsec, wg) still moves the tunnel, as does one at host 150
// on a wider prefix than the tunnel's /24, and a lan that leased the device
// host 150 itself.
func TestLocalIpv4NetworksStillAvoidOtherTunnelsAndLans(t *testing.T) {
	ownTunnel := "10.0.1.150/24"
	for _, c := range []struct {
		name  string
		other controlFamilyInterface
		want  netip.Addr
	}{
		{
			name:  "another vpn on utun",
			other: controlFamilyInterface{name: "utun5", flags: net.FlagUp | net.FlagPointToPoint, addrs: []net.Addr{ipNet("10.0.0.2/24")}},
			want:  netip.MustParseAddr("10.0.1.150"),
		},
		{
			name:  "a WireGuard tunnel",
			other: controlFamilyInterface{name: "wg0", flags: net.FlagUp | net.FlagPointToPoint, addrs: []net.Addr{ipNet("10.0.0.7/32")}},
			want:  netip.MustParseAddr("10.0.1.150"),
		},
		{
			name:  "a corporate tunnel at host 150 of a /16",
			other: controlFamilyInterface{name: "ipsec0", flags: net.FlagUp | net.FlagPointToPoint, addrs: []net.Addr{ipNet("10.0.0.150/16")}},
			want:  netip.MustParseAddr("10.1.0.150"),
		},
		{
			name:  "a lan that leased the device host 150",
			other: controlFamilyInterface{name: "en0", flags: net.FlagUp | net.FlagBroadcast | net.FlagMulticast, addrs: []net.Addr{ipNet("10.0.0.150/24")}},
			want:  netip.MustParseAddr("10.0.1.150"),
		},
	} {
		func() {
			defer swapControlFamilyInterfaces(tunnelLocalAddressTestTable("utun4", ownTunnel, c.other))()
			networks := LocalIpv4Networks()
			if got := TunnelLocalIpv4(networks); got != c.want {
				t.Errorf("%s: tunnel address = %s with local networks %v, want %s", c.name, got, networks, c.want)
			}
		}()
	}
}

// The shape the apps' tunnels hold, and nothing else.
func TestTunnelLocalIpv4Shape(t *testing.T) {
	for _, c := range []struct {
		prefix string
		want   bool
	}{
		{prefix: "10.0.0.150/24", want: true},
		{prefix: "10.0.0.150/32", want: true},
		{prefix: "10.37.201.150/24", want: true},
		{prefix: "10.0.0.150/16", want: false},
		{prefix: "10.0.0.2/24", want: false},
		{prefix: "192.168.1.150/24", want: false},
		{prefix: "169.254.2.1/24", want: false},
		{prefix: "192.0.2.1/32", want: false},
		{prefix: "fd00:7572:6e65::2/64", want: false},
	} {
		if got := isTunnelLocalIpv4Shape(netip.MustParsePrefix(c.prefix)); got != c.want {
			t.Errorf("isTunnelLocalIpv4Shape(%s) = %t, want %t", c.prefix, got, c.want)
		}
	}
}
