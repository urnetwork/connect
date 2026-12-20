//go:build linux

package connect

import (
	"encoding/binary"
	"slices"
	"syscall"
	"testing"
)

// One address message of a synthetic dump, its attributes in order.
func testAddressMessage(messageType uint16, family byte, prefixBitCount byte, interfaceIndex uint32, attrs ...syscall.NetlinkRouteAttr) []byte {
	body := binary.NativeEndian.AppendUint32([]byte{family, prefixBitCount, 0, 0}, interfaceIndex)
	for _, attr := range attrs {
		body = binary.NativeEndian.AppendUint16(body, uint16(syscall.SizeofRtAttr+len(attr.Value)))
		body = binary.NativeEndian.AppendUint16(body, attr.Attr.Type)
		body = append(body, attr.Value...)
		for len(body)%4 != 0 {
			body = append(body, 0)
		}
	}
	message := binary.NativeEndian.AppendUint32(nil, uint32(syscall.SizeofNlMsghdr+len(body)))
	message = binary.NativeEndian.AppendUint16(message, messageType)
	message = append(message, make([]byte, syscall.SizeofNlMsghdr-len(message))...)
	return append(message, body...)
}

// An address dump is taken apart by interface, as net takes one interface's
// out of it: this device's own address on a point to point interface, whose
// other attribute is the peer's, both families, nothing of another message or
// past the end of the dump, and an error for a message cut short.
func TestRibInterfaceIndexAddrs(t *testing.T) {
	attr := func(attrType uint16, value ...byte) syscall.NetlinkRouteAttr {
		return syscall.NetlinkRouteAttr{Attr: syscall.RtAttr{Type: attrType}, Value: value}
	}
	ipv6 := []byte{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	rib := slices.Concat(
		testAddressMessage(syscall.RTM_NEWADDR, syscall.AF_INET, 24, 3,
			attr(syscall.IFA_ADDRESS, 192, 0, 2, 7), attr(syscall.IFA_LOCAL, 192, 0, 2, 7), attr(syscall.IFA_BROADCAST, 192, 0, 2, 255)),
		testAddressMessage(syscall.RTM_NEWADDR, syscall.AF_INET, 32, 9,
			attr(syscall.IFA_ADDRESS, 198, 51, 100, 1), attr(syscall.IFA_LOCAL, 198, 51, 100, 2)),
		testAddressMessage(syscall.RTM_NEWLINK, syscall.AF_INET, 8, 3, attr(syscall.IFA_ADDRESS, 203, 0, 113, 1)),
		testAddressMessage(syscall.RTM_NEWADDR, syscall.AF_INET6, 64, 3, attr(syscall.IFA_ADDRESS, ipv6...)),
		testAddressMessage(syscall.NLMSG_DONE, 0, 0, 0),
		testAddressMessage(syscall.RTM_NEWADDR, syscall.AF_INET, 24, 5, attr(syscall.IFA_ADDRESS, 203, 0, 113, 2)),
	)
	interfaceIndexAddrs, err := ribInterfaceIndexAddrs(rib)
	if err != nil {
		t.Fatal(err)
	}
	expected := map[int][]string{
		3: {"192.0.2.7/24", "2001:db8::1/64"},
		9: {"198.51.100.2/32"},
	}
	if len(interfaceIndexAddrs) != len(expected) {
		t.Fatalf("the dump holds addresses of %d interfaces, want %d", len(interfaceIndexAddrs), len(expected))
	}
	for interfaceIndex, expectedAddrs := range expected {
		addrs := []string{}
		for _, addr := range interfaceIndexAddrs[interfaceIndex] {
			addrs = append(addrs, addr.String())
		}
		if !slices.Equal(addrs, expectedAddrs) {
			t.Fatalf("interface %d holds %v, want %v", interfaceIndex, addrs, expectedAddrs)
		}
	}

	if _, err := ribInterfaceIndexAddrs(rib[0 : len(rib)-1]); err == nil {
		t.Fatal("a dump cut short was read")
	}
}
