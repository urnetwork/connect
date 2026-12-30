package connect

import (
	"iter"
	"math"
	"net"
	"net/netip"
	"sync"
)

// The number of addresses with this many host bits, in 64 bits whatever the
// size of an int. 64 host bits and more count as the largest number, which is
// more than a walk takes.
func hostAddrCount(hostBits int) uint64 {
	if 64 <= hostBits {
		return math.MaxUint64
	}
	return uint64(1) << hostBits
}

func IpsInNet(ipNet *net.IPNet) iter.Seq[net.IP] {
	return func(yield func(net.IP) bool) {
		ip := ipNet.IP.Mask(ipNet.Mask)
		ones, bits := ipNet.Mask.Size()

		// big endian counting from lowest bit
		for range hostAddrCount(bits - ones) {
			j := len(ip) - 1
			ip[j] += 1
			// propagate the overflow bit up
			for ip[j] == 0 && 0 <= j-1 {
				j -= 1
				ip[j] += 1
			}

			ipCopy := make(net.IP, len(ip))
			copy(ipCopy, ip)

			if !yield(ipCopy) {
				return
			}
		}
	}
}

func AddrsInPrefix(prefix netip.Prefix) iter.Seq[netip.Addr] {
	return func(yield func(netip.Addr) bool) {
		counter := newAddrCounter(prefix)
		for {
			addr, ok := counter.next()
			if !ok || !yield(addr) {
				return
			}
		}
	}
}

// addrCounter is the state of one walk of AddrsInPrefix: the prefix's masked
// address counted up from its lowest bit, one address per step, for 2^(host
// bits) steps. Not safe for concurrent use.
type addrCounter struct {
	ip        []byte
	remaining uint64
}

func newAddrCounter(prefix netip.Prefix) *addrCounter {
	a := prefix.Masked().Addr()
	return &addrCounter{
		ip:        a.AsSlice(),
		remaining: hostAddrCount(a.BitLen() - prefix.Bits()),
	}
}

// The next address, false once the walk has taken every step.
func (self *addrCounter) next() (netip.Addr, bool) {
	if self.remaining == 0 {
		return netip.Addr{}, false
	}
	self.remaining -= 1
	// big endian counting from lowest bit
	j := len(self.ip) - 1
	self.ip[j] += 1
	// propagate the overflow bit up
	for self.ip[j] == 0 && 0 <= j-1 {
		j -= 1
		self.ip[j] += 1
	}
	addr, _ := netip.AddrFromSlice(self.ip)
	return addr, true
}

// AddrGenerator hands out the addresses of AddrsInPrefix in order, each once.
// Next returns false once the prefix is exhausted or the generator is closed.
// It is a counter under a lock, with no goroutine of its own, so a generator
// that is never closed (the process-wide tun allocators) retains no stack.
// Safe for concurrent use.
type AddrGenerator struct {
	stateLock sync.Mutex
	counter   *addrCounter
	closed    bool
}

func NewAddrGenerator(prefix netip.Prefix) *AddrGenerator {
	return &AddrGenerator{
		counter: newAddrCounter(prefix),
	}
}

func (self *AddrGenerator) Next() (netip.Addr, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return netip.Addr{}, false
	}
	return self.counter.next()
}

// Close ends the generator: every later Next returns false. Repeated calls are
// safe.
func (self *AddrGenerator) Close() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.closed = true
}
