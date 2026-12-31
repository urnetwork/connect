package connect

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	// "runtime/debug"

	mathrand "math/rand/v2"

	"golang.org/x/crypto/sha3"
	"golang.org/x/net/dns/dnsmessage"
)

// "whodis" protocol refers to a suite of pre-authentication packet translation techniques
// that use various side channels that are open on networks without authentication

// packet transformation converts a quic packet to other represenations
// pt does not implement any delivery guarantees

// dns:
// convert to dns txt record requests and responses
// each response is paired uniquely with the latest request
// the client pumps empty requests at a constant rate to give the server requests to pair with
// in the case of a dns proxy,
//   the server is set up as a dns zone, so that each request is ultimately sent
//   to the server, via the dns backbone if necessary

// there is one master translation with several modes because all the translations must share the same ports

// the dns pt header is 18 bytes: [16 random][1 count][1 index]

// What a decode53 socket does with a failure that is not the socket's end
// (EXTENDER.md G2): an extender's dns carrier serves every client that reaches
// it on that one socket, so one datagram that cannot be written, or a read that
// fails for a moment, costs the datagram and not the carrier.
const (
	// The least time between two log lines of one kind of those failures. A
	// path that is down fails every datagram alike, so one line an interval,
	// with the count since, says as much as one line a datagram.
	packetTranslationErrorLogInterval = 1 * time.Minute
	// The wait after a temporary read error, doubling, as net/http waits after
	// a temporary accept error. Nothing else paces a socket that keeps failing.
	packetTranslationReadRetryMinBackoff = 5 * time.Millisecond
	packetTranslationReadRetryMaxBackoff = 1 * time.Second
)

// WSAEMSGSIZE: what windows answers a read of a datagram longer than the buffer with,
// where other systems cut the datagram short. It says nothing of the socket and anyone
// can send such a datagram, so it must not end a carrier. Nothing returns this number
// elsewhere.
const packetTranslationReadTooLong = syscall.Errno(10040)

type PacketTranslationMode string

const (
	PacketTranslationModeNone PacketTranslationMode = ""
	// form packets to look like dns requests/responses on the wire
	PacketTranslationModeDns PacketTranslationMode = "dns"
	// uses a constant amount of upload bandwidth to establish a reply pump via dns zones
	PacketTranslationModeDnsPump                PacketTranslationMode = "dnspump"
	PacketTranslationModeDecode53               PacketTranslationMode = "decode53"
	PacketTranslationModeDecode53RequireDnsPump PacketTranslationMode = "decode53pumpreq"
)

// The whodis tlds: the name suffix a dns carrier's queries and answers are
// encoded under. A tld is only an encoding. Every dns carrier sends its
// queries to the listener's own address, on udp 53 or 4053, directly or
// through an extender that relays the datagrams, and never through a
// resolver, so no tld needs a delegation to the operator's listeners.
const (
	// The whodis domain (owner, 2026-12-16). Every listener and extender of
	// this build decodes it beside LegacyDnsTld.
	WhodisDnsTld = "ww.dev."
	// The tld of every build before WhodisDnsTld. Those clients encode and
	// decode only it, and those extenders decode only it, so every listener
	// keeps decoding it, and names the replies no request pairs with under
	// it (DefaultDnsListenerTlds), while such builds exist.
	LegacyDnsTld = "ur.xyz."
	// The tld this build's clients encode with first on the platform dns
	// carriers (h3dns, h3dnspump) and the api's alt whodis dialer, before the
	// legacy tld (DefaultDnsTlds, transport_dns_tld.go), and the one its
	// extenders advertise in their records. A listener that does not decode
	// it, such as one of an operator that was not updated, is reached under
	// the legacy tld, a dial later.
	DefaultDnsTld = WhodisDnsTld
)

// The tlds an operator listener decodes: connect's h3dns listener and the
// lb_alt front's whodis. The legacy tld is first, since a decode53 listener
// names a reply no request pairs with under its first tld (encodeDns), and
// every client decodes the legacy tld: an old one because it knows no other,
// a new one through DnsResponseTlds.
func DefaultDnsListenerTlds() [][]byte {
	return [][]byte{[]byte(LegacyDnsTld), []byte(WhodisDnsTld)}
}

// The tlds a client decodes replies under besides the ones it encodes with
// (PacketTranslationSettings.DnsResponseTlds): both well-known tlds.
func DefaultDnsResponseTlds() [][]byte {
	return [][]byte{[]byte(WhodisDnsTld), []byte(LegacyDnsTld)}
}

// note the caller must set DnsTld
func DefaultPacketTranslationSettings() *PacketTranslationSettings {
	return &PacketTranslationSettings{
		DnsTlds:         [][]byte{},
		DnsResponseTlds: DefaultDnsResponseTlds(),
		// a good baseline is 100 pumps per second
		DnsPumpTimeout: 1 * time.Second / time.Duration(100),
		// DnsReadTimeout: 1 * time.Second:
		DnsStateTimeout: 5 * time.Second,

		DnsMaxCombinePerAddress:       64,
		DnsMaxCombine:                 512,
		DnsMaxCombineFragmentCount:    32,
		DnsMaxCombinedPacketByteCount: 64 * 1024,
		DnsMaxCombineBytesPerAddress:  MemoryScaledByteCount(kib(256), kib(64)),
		DnsMaxCombineBytes:            MemoryScaledByteCount(mib(2), kib(512)),

		DnsMaxPumpHostsPerAddress: MemoryScaledCount(1024, 256),
		DnsMaxPumpHosts:           int64(MemoryScaledCount(8192, 2048)),

		WritePacketsPerSecond: 200,
		SequenceBufferSize:    32,
	}
}

type PacketTranslationSettings struct {
	// Log, when set, is used by the packet translation.
	// nil resolves to `DefaultLogger()`.
	Log Logger

	// The client modes encode each query under one of these, and the server
	// modes decode the queries under any of them. A server mode names a reply
	// under the tld of the query it pairs with, a reply no query pairs with
	// under the tld of the peer's latest query, and one to a peer it has no
	// query from under the first of these.
	DnsTlds [][]byte
	// The client modes only: the tlds besides DnsTlds a reply may be named
	// under. A server names a reply to a peer it has no query from under a
	// tld of its own list, which during a tld change need not be the one
	// this client encodes with. Empty decodes replies under DnsTlds alone.
	DnsResponseTlds [][]byte
	// DnsAddr        *net.UDPAddr
	DnsPumpTimeout time.Duration
	// DnsReadTimeout time.Duration
	DnsStateTimeout time.Duration

	DnsMaxCombinePerAddress int
	DnsMaxCombine           int64
	// The count limits above bound map/heap cardinality. These limits also
	// bound attacker-controlled fragment fanout and retained pooled capacity.
	DnsMaxCombineFragmentCount    int
	DnsMaxCombinedPacketByteCount ByteCount
	DnsMaxCombineBytesPerAddress  ByteCount
	DnsMaxCombineBytes            ByteCount

	DnsMaxPumpHostsPerAddress int
	DnsMaxPumpHosts           int64

	WritePacketsPerSecond int
	SequenceBufferSize    int

	// DnsOtherHandler, when set, receives every well-formed query on a decode53
	// socket that is not part of the translation (EXTENDER.md A6), a TXT query
	// under one of DnsTlds that encodes no carrier header included. The query
	// bytes are a copy the handler may retain, and the address is the datagram
	// source to answer on. It runs on the decoder's read loop and must not
	// block: the extender's forwarder admits the query and hands it to its own
	// workers. Nil ignores such queries, which is the behavior before A6.
	DnsOtherHandler func(query []byte, addr net.Addr)
}

type packet struct {
	data        []byte
	addr        net.Addr
	writeResult chan error
}

// finishPacketWrite publishes the wire disposition for a logical PacketConn
// write. The channel is buffered because a deadline or cancellation may have
// already released the caller while the encoder still owned the packet copy.
func finishPacketWrite(p *packet, err error) {
	if p.writeResult != nil {
		p.writeResult <- err
	}
}

// implements PacketConn
type packetTranslation struct {
	ctx    context.Context
	cancel context.CancelFunc
	log    Logger

	operationLock   sync.Mutex
	operationClosed bool
	operationWg     sync.WaitGroup
	workerWg        sync.WaitGroup
	closeOnce       sync.Once
	closeErr        error

	ptMode       PacketTranslationMode
	packetConn   net.PacketConn
	headerPrefix []byte

	settings *PacketTranslationSettings

	dnsClient bool
	// the client modes' reply tlds: DnsTlds, then any DnsResponseTlds not
	// among them
	dnsResponseTlds [][]byte
	dnsPumpQueue    *pumpQueue
	dnsRequirePump  bool

	in      chan *packet
	out     chan *packet
	forward chan *packet

	// what the server modes logged of a datagram they dropped and of a read
	// they retried, and what any mode did of a fragment it dropped, at most a
	// line an interval
	writeDropLog   *logThrottle
	readRetryLog   *logThrottle
	combineDropLog *logThrottle
	// the first failure that ended a server mode (EndError)
	endError atomic.Pointer[error]

	deadlineLock         sync.Mutex
	readDeadline         time.Time
	readDeadlineWakeup   bool
	writeDeadline        time.Time
	readDeadlineMonitor  *Monitor
	writeDeadlineMonitor *Monitor

	deadlineAfterForTest func(time.Duration) <-chan time.Time
	// runs on the pump consumer after each pump item is offered to the pump
	// queue, so a test can wait for the exact items a request produced
	// instead of polling the queue. nil in production.
	pumpAddedForTest func(item *pumpItem, limit bool)
	// runs on the pump consumer before pumpAddedForTest, with how many times
	// it has armed the pump queue's expiry so far. nil in production.
	pumpExpiryArmsForTest func(arms int)
}

func NewPacketTranslation(
	ctx context.Context,
	ptMode PacketTranslationMode,
	packetConn net.PacketConn,
	settings *PacketTranslationSettings,
) (*packetTranslation, error) {
	return NewPacketTranslationWithPrefix(
		ctx,
		ptMode,
		packetConn,
		settings,
		nil,
	)
}

// the caller should close in when done
func NewPacketTranslationWithPrefix(
	ctx context.Context,
	ptMode PacketTranslationMode,
	packetConn net.PacketConn,
	settings *PacketTranslationSettings,
	headerPrefix []byte,
) (*packetTranslation, error) {
	if settings == nil || len(settings.DnsTlds) == 0 || len(headerPrefix) > 16 {
		return nil, fmt.Errorf("DNS carrier requires a suffix and at most 16 prefix bytes")
	}
	if settings.DnsStateTimeout <= 0 {
		return nil, fmt.Errorf("DNS state timeout must be positive")
	}
	if settings.DnsMaxCombinePerAddress <= 0 || settings.DnsMaxCombine <= 0 ||
		settings.DnsMaxCombineFragmentCount <= 0 ||
		settings.DnsMaxCombinedPacketByteCount <= 0 ||
		settings.DnsMaxCombineBytesPerAddress <= 0 || settings.DnsMaxCombineBytes <= 0 {
		return nil, fmt.Errorf("DNS combine limits must be positive")
	}
	if settings.DnsMaxPumpHostsPerAddress <= 0 || settings.DnsMaxPumpHosts <= 0 {
		return nil, fmt.Errorf("DNS pump limits must be positive")
	}
	for _, tld := range slices.Concat(settings.DnsTlds, settings.DnsResponseTlds) {
		if len(tld) >= dnsCarrierFragmentBudget-18 {
			return nil, fmt.Errorf("DNS suffix leaves no room for payload")
		}
		if len(tld) == 0 || tld[len(tld)-1] != '.' || tld[0] == '.' {
			return nil, fmt.Errorf("TLD must be canonical (end with a ., not start with a .): %s", string(tld))
		}
	}

	cancelCtx, cancel := context.WithCancel(ctx)

	pt := &packetTranslation{
		ctx: cancelCtx,
		cancel: func() {
			// debug.PrintStack()
			cancel()
		},
		log:                  loggerOrDefault(settings.Log),
		ptMode:               ptMode,
		packetConn:           packetConn,
		headerPrefix:         headerPrefix,
		settings:             settings,
		in:                   make(chan *packet, settings.SequenceBufferSize),
		out:                  make(chan *packet, settings.SequenceBufferSize),
		forward:              make(chan *packet, settings.SequenceBufferSize),
		writeDropLog:         newLogThrottle(packetTranslationErrorLogInterval),
		readRetryLog:         newLogThrottle(packetTranslationErrorLogInterval),
		combineDropLog:       newLogThrottle(packetTranslationErrorLogInterval),
		readDeadlineMonitor:  NewMonitor(),
		writeDeadlineMonitor: NewMonitor(),
	}

	switch ptMode {
	case PacketTranslationModeDns, PacketTranslationModeDnsPump:
		pt.dnsClient = true
		pt.dnsResponseTlds = slices.Clone(settings.DnsTlds)
		for _, tld := range settings.DnsResponseTlds {
			if !slices.ContainsFunc(pt.dnsResponseTlds, func(other []byte) bool { return slices.Equal(tld, other) }) {
				pt.dnsResponseTlds = append(pt.dnsResponseTlds, tld)
			}
		}
		pt.startWorker(pt.encodeDns)
		pt.startWorker(pt.decodeDns)
	case PacketTranslationModeDecode53:
		pt.dnsClient = false
		pt.dnsPumpQueue = newPumpQueue(settings)
		pt.startWorker(pt.encodeDns)
		pt.startWorker(pt.decodeDns)
	case PacketTranslationModeDecode53RequireDnsPump:
		pt.dnsClient = false
		pt.dnsPumpQueue = newPumpQueue(settings)
		pt.dnsRequirePump = true
		pt.startWorker(pt.encodeDns)
		pt.startWorker(pt.decodeDns)
	default:
		cancel()
		return nil, fmt.Errorf("Unsupported packet translation mode: %s", ptMode)
	}
	context.AfterFunc(cancelCtx, func() {
		_ = pt.close()
	})

	return pt, nil
}

// startWorker accounts for every top-level owner before it can observe
// cancellation. Close joins these workers before draining their shared queues.
func (self *packetTranslation) startWorker(run func()) {
	self.workerWg.Add(1)
	go func() {
		defer self.workerWg.Done()
		HandleError(run, self.endWith)
	}()
}

// Ends the translation for `err`, which EndError answers with if it is the first.
func (self *packetTranslation) endWith(err error) {
	self.endError.CompareAndSwap(nil, &err)
	self.cancel()
}

// What ended this translation, nil when nothing has or when it was closed. A
// carrier reads it for the cause, since what its quic transport sees of any end
// is only that the translation closed.
func (self *packetTranslation) EndError() error {
	if err := self.endError.Load(); err != nil {
		return *err
	}
	return nil
}

// beginOperation prevents a PacketConn call from publishing into a queue after
// shutdown has joined the queue consumers and begun its final drain.
func (self *packetTranslation) beginOperation() bool {
	self.operationLock.Lock()
	defer self.operationLock.Unlock()
	if self.operationClosed || self.ctx.Err() != nil {
		return false
	}
	self.operationWg.Add(1)
	return true
}

func (self *packetTranslation) newHeader() [18]byte {
	var header [18]byte
	if 0 < len(self.headerPrefix) {
		copy(header[0:len(self.headerPrefix)], self.headerPrefix)
		cryptorand.Read(header[len(self.headerPrefix):16])
	} else {
		cryptorand.Read(header[0:16])
	}
	return header
}

func (self *packetTranslation) newHeaderWithContentAddress(p []byte) [18]byte {
	var header [18]byte
	if 0 < len(self.headerPrefix) {
		copy(header[0:len(self.headerPrefix)], self.headerPrefix)
		sha3.ShakeSum128(header[len(self.headerPrefix):16], p)
	} else {
		sha3.ShakeSum128(header[0:16], p)
	}
	return header
}

func (self *packetTranslation) encodeDns() {
	defer self.cancel()

	// the codec's scratch for every datagram this loop encodes: each one is
	// written (writeWire, synchronous) before the next encode reuses it
	buf := MessagePoolGet(dnsCarrierCodecByteCount)
	defer MessagePoolReturn(buf)
	var mostRecentAddr net.Addr
	var dnsPumpTimer *time.Timer
	var paceTimer *time.Timer
	defer func() {
		if dnsPumpTimer != nil {
			dnsPumpTimer.Stop()
		}
		if paceTimer != nil {
			paceTimer.Stop()
		}
	}()
	waitPace := func(timeout time.Duration) bool {
		maxJitterNanoseconds := int(2 * timeout / time.Nanosecond)
		if maxJitterNanoseconds <= 0 {
			return true
		}
		randTimeout := time.Duration(mathrand.IntN(maxJitterNanoseconds)) * time.Nanosecond
		timerC := resetOrCreateTimer(&paceTimer, randTimeout)
		select {
		case <-timerC:
			return true
		case <-self.ctx.Done():
			paceTimer.Stop()
			return false
		}
	}
	for {
		if self.dnsClient {
			writeOne := func(p *packet) (writeErr error) {
				defer func() { finishPacketWrite(p, writeErr) }()
				defer MessagePoolReturn(p.data)

				// fmt.Printf("WRITE ONE\n")

				tld := self.settings.DnsTlds[mathrand.IntN(len(self.settings.DnsTlds))]

				c := encodeDnsRequestCount(p.data, tld)

				// fmt.Printf("WRITE ONE (%d)\n", c)

				header := self.newHeaderWithContentAddress(p.data)
				header[16] = uint8(c)

				n := 0
				for i := 0; i < c; i += 1 {
					startTime := time.Now()

					header[17] = uint8(i)
					m, packetData, err := encodeDnsRequest(newDnsQueryId(), header, p.data[n:], buf, tld)
					n += m
					if err != nil {
						return err
					}

					// fmt.Printf("PACKET WRITE TO: %v\n", string(packetData))

					err = self.writeWire(packetData, p.addr)
					if err != nil {
						// the rest of the packet is no use without this part
						return err
					}
					endTime := time.Now()
					if 0 < self.settings.WritePacketsPerSecond {
						writeDuration := endTime.Sub(startTime)
						timeout := time.Second/time.Duration(self.settings.WritePacketsPerSecond) - writeDuration
						if 0 < timeout && !waitPace(timeout) {
							return self.ctx.Err()
						}
					}

					// _, err = self.packetConn.WriteTo(packetData, p.addr)
					// if err != nil {
					// 	self.log.Infof("[pt]write err = %s\n", err)
					// 	return err
					// }

					// self.log.Infof("[pt]write raw\n")

				}
				if n != len(p.data) {
					return fmt.Errorf("Header count estimate incorrect.")
				}
				return nil
			}

			if self.ptMode == PacketTranslationModeDnsPump {
				timerC := resetOrCreateTimer(&dnsPumpTimer, self.settings.DnsPumpTimeout)
				select {
				case <-self.ctx.Done():
					dnsPumpTimer.Stop()
					return
				case p := <-self.out:
					dnsPumpTimer.Stop()
					// each write includes one pump header
					mostRecentAddr = p.addr
					if err := writeOne(p); err != nil && !self.clientWriteFoundNoRoom(err) {
						select {
						case <-self.ctx.Done():
						default:
							self.log.Infof("[pt]write err = %s\n", err)
						}
						return
					}
				case <-timerC:
					// pump one header the server can use to repsond to
					if mostRecentAddr != nil {
						startTime := time.Now()

						tld := self.settings.DnsTlds[mathrand.IntN(len(self.settings.DnsTlds))]

						header := self.newHeader()

						_, packetData, err := encodeDnsRequest(
							newDnsQueryId(),
							header,
							make([]byte, 0),
							buf,
							tld,
						)
						if err != nil {
							// drop the packet
							break
						}

						// fmt.Printf("PACKET WRITE TO: %v\n", string(packetData))

						err = self.writeWire(packetData, mostRecentAddr)
						if err != nil && !self.clientWriteFoundNoRoom(err) {
							select {
							case <-self.ctx.Done():
							default:
								self.log.Infof("[pt]write err = %s\n", err)
							}
							return
						}
						if 0 < self.settings.WritePacketsPerSecond {
							endTime := time.Now()
							writeDuration := endTime.Sub(startTime)
							timeout := time.Second/time.Duration(self.settings.WritePacketsPerSecond) - writeDuration
							if 0 < timeout && !waitPace(timeout) {
								return
							}
						}
					} else {
						self.log.Infof("[pt]cannot pump dns due to missing most recent addr\n")
					}
				}
			} else {
				select {
				case <-self.ctx.Done():
					return
				case p := <-self.out:
					if err := writeOne(p); err != nil && !self.clientWriteFoundNoRoom(err) {
						select {
						case <-self.ctx.Done():
						default:
							self.log.Infof("[pt]write err = %s\n", err)
						}
						return
					}
				}
			}
		} else {
			writeOne := func(p *packet) (writeErr error) {
				defer func() { finishPacketWrite(p, writeErr) }()
				defer MessagePoolReturn(p.data)

				minUpdateTime := time.Now().Add(-self.settings.DnsStateTimeout)
				self.dnsPumpQueue.RemoveOlder(minUpdateTime)

				longestTld := self.settings.DnsTlds[0]
				for _, tld := range self.settings.DnsTlds[1:] {
					if len(longestTld) < len(tld) {
						longestTld = tld
					}
				}

				c := encodeDnsResponseCount(p.data, longestTld)

				var pumpItems []*pumpItem
				if self.dnsRequirePump {
					pumpItems = self.dnsPumpQueue.RemoveLastN(p.addr, c)

					if pumpItems == nil {
						// drop the packet since there aren't enough pump headers
						return nil
					}
				} else {
					var latest pumpPeerState
					pumpItems, latest = self.dnsPumpQueue.RemoveAvailable(p.addr, c)
					// All synthesized fragments use one snapshot of the peer's
					// latest request, even when its paired header was consumed by
					// an earlier write. Its tld is one the peer decodes, since the
					// peer encoded with it. A peer with no request in the state
					// timeout gets the first tld, which a listener lists as the
					// one every client decodes (DefaultDnsListenerTlds); a tld at
					// random would lose to an old client every reply named under a
					// tld it does not know. No request is left for them, so they
					// repeat no question of the peer's (encodeDnsResponse).
					if latest.tld == nil {
						latest.tld = self.settings.DnsTlds[0]
					}
					for len(pumpItems) < c {
						item := &pumpItem{
							id:     newDnsQueryId(),
							header: self.newHeader(),
							tld:    latest.tld,
							edns:   latest.edns,
						}
						pumpItems = append(pumpItems, item)
					}
				}

				header := self.newHeaderWithContentAddress(p.data)
				header[16] = uint8(c)

				// on error, stop sending all since one is dropped
				n := 0
				for i := 0; i < c; i += 1 {
					startTime := time.Now()

					header[17] = uint8(i)

					item := pumpItems[i]

					m, packetData, err := encodeDnsResponse(
						item.id,
						item.question,
						item.header,
						header,
						p.data[n:],
						buf,
						item.tld,
						item.edns,
					)
					n += m
					if err != nil {
						return self.dropServerWrite(err)
					}
					if item.recursionDesired {
						packetData[dnsHeaderFlagsIndex] |= dnsHeaderRecursionDesired
					}

					// fmt.Printf("PACKET WRITE TO: %v\n", string(packetData))

					err = self.writeWire(packetData, p.addr)
					if err != nil {
						return self.dropServerWrite(err)
					}

					endTime := time.Now()
					if 0 < self.settings.WritePacketsPerSecond {
						writeDuration := endTime.Sub(startTime)
						timeout := time.Second/time.Duration(self.settings.WritePacketsPerSecond) - writeDuration
						if 0 < timeout && !waitPace(timeout) {
							return self.ctx.Err()
						}
					}
				}
				if n != len(p.data) {
					return self.dropServerWrite(fmt.Errorf("Header count estimate incorrect."))
				}
				return nil
			}

			select {
			case <-self.ctx.Done():
				return
			case p := <-self.out:
				if err := writeOne(p); err != nil {
					select {
					case <-self.ctx.Done():
					default:
						self.log.Errorf("[pt]write err = %s\n", err)
						self.endWith(err)
					}
					return
				}
			case p := <-self.forward:
				// fmt.Printf("PACKET WRITE TO: %v\n", string(p.data))

				err := self.writeWire(p.data, p.addr)
				MessagePoolReturn(p.data)
				if err != nil && self.dropServerWrite(err) != nil {
					select {
					case <-self.ctx.Done():
					default:
						self.log.Errorf("[pt]write err = %s\n", err)
						self.endWith(err)
					}
					return
				}
			}
		}
	}
}

// One write on the wire, with an error that names no address
// (socketErrorWithoutAddress).
func (self *packetTranslation) writeWire(packetData []byte, addr net.Addr) error {
	_, err := self.packetConn.WriteTo(packetData, addr)
	return socketErrorWithoutAddress(err)
}

// A socket's error without the addresses its text carries. A *net.OpError prints
// both ends of the operation, so a failed write reads `write udp4
// 127.0.0.1:53866->203.0.113.7:4444: sendto: ...`, and on a server the far end is a
// client's address. What the operator has of these is the log, the status and what
// sdk/log_upload.go uploads, and none of them may hold a client's address, so nothing
// here logs, keeps or returns the whole error. A *net.AddrError names its address too.
// errors.Is still finds net.ErrClosed and the errno, and errors.As the *os.SyscallError
// quic-go reads.
func socketErrorWithoutAddress(err error) error {
	if err == nil {
		return nil
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		err = opErr.Err
	}
	var addrErr *net.AddrError
	if errors.As(err, &addrErr) {
		return errors.New(addrErr.Err)
	}
	return err
}

// What a server mode does with a datagram it could not encode or write
// (EXTENDER.md G2): it is a lost datagram, which is what this transport promises
// nothing about, so the answer is nil and quic's loss recovery owns it. One
// client's address the socket cannot send to, or a path that is down for a
// moment, must not end the one socket every client of the carrier shares; nor
// should it end the quic connection of a client a returned error would close.
//
// Only a closed socket ends the encoder, and that error comes back.
//
// That holds however long the writes go on failing: no count or duration of failed
// writes ends the socket. A restart could not cure egress that refuses every write, so
// a socket stuck this way stays up, and says so a line a minute.
func (self *packetTranslation) dropServerWrite(err error) error {
	if errors.Is(err, net.ErrClosed) {
		return err
	}
	if allowed, suppressed := self.writeDropLog.Allow(time.Now()); allowed {
		self.log.Errorf("[pt]dropped a datagram, %d more since the last line: %s\n", suppressed, err)
	}
	return nil
}

// Whether a client mode goes on after a datagram it could not write. One the
// system had no room for at that moment is lost, as in a server mode: iOS and
// macOS refuse it while the interface's queue is full, which an upload fills. The
// writer gets the error all the same (WriteTo): quic-go takes it as a lost packet,
// and ends the connection once no packet gets through for its sendNoRoomLimit.
// Every other error ends the translation, whose socket serves one dial.
func (self *packetTranslation) clientWriteFoundNoRoom(err error) bool {
	return datagramWriteFoundNoRoom(err) && self.dropServerWrite(err) == nil
}

// Whether a read error of a server mode's socket is one to wait out: what
// net/http and quic-go read as temporary. Any other error is the socket's end, which
// the owner of the carrier rebuilds. The net package turns off the resets an
// unreachable client's icmp would leave on a windows udp socket, so that is not one a
// client can provoke. The one that is, a datagram too long to read, is dealt with
// apart (packetTranslationReadTooLong).
func packetTranslationReadRetries(err error) bool {
	if errors.Is(err, net.ErrClosed) {
		return false
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Temporary()
}

// The DNS translation's expiry timer, armed for its oldest entry's deadline.
//
// A pending timer is never moved. Moving a timer in a P's timer heap makes the
// runtime walk that whole heap once the new deadline arrives (Go 1.23+
// timers.adjust), and the translation re-arms on every packet, so a server
// translating DNS walked its heaps continually (server LBALTOPT2 §3.4). Both
// the combine queue and the pump queue expire this way. The oldest entry only
// gets younger, so a pending deadline is never later than the one wanted: it
// fires, at worst early, the loop removes what has expired and arms again from
// there. A fired timer is in no heap, so arming it again only adds it.
type dnsExpiryTimer struct {
	timer *time.Timer
	// the deadline armed and not yet fired; zero when none is
	deadline time.Time
	// how many times the timer was armed, read by the tests
	arms int
}

func newDnsExpiryTimer() *dnsExpiryTimer {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	return &dnsExpiryTimer{timer: timer}
}

// Makes the timer fire no later than deadline, and returns its channel.
func (self *dnsExpiryTimer) armBy(deadline time.Time) <-chan time.Time {
	if !self.deadline.IsZero() {
		if !deadline.Before(self.deadline) {
			return self.timer.C
		}
		// earlier than the pending deadline, which the queue's order rules
		// out; move it rather than expire late
		self.timer.Stop()
	}
	self.timer.Reset(max(time.Duration(0), time.Until(deadline)))
	self.deadline = deadline
	self.arms++
	return self.timer.C
}

// Records that the armed deadline fired.
func (self *dnsExpiryTimer) fired() {
	self.deadline = time.Time{}
}

func (self *dnsExpiryTimer) stop() {
	self.timer.Stop()
}

func (self *packetTranslation) decodeDns() {
	type readData struct {
		addr   net.Addr
		header [18]byte
		data   []byte
		tld    []byte
	}

	readPipeline := make(chan *readData, self.settings.SequenceBufferSize)
	pumpPipeline := make(chan *pumpItem, self.settings.SequenceBufferSize)
	var childWorkers sync.WaitGroup
	defer func() {
		self.cancel()
		childWorkers.Wait()
		// No producer or consumer remains after the join, so this drain is the
		// final disposition for every readData item that never reached combine.
		for {
			select {
			case r, ok := <-readPipeline:
				if !ok {
					return
				}
				MessagePoolReturn(r.data)
			default:
				return
			}
		}
	}()
	runChild := func(run func()) {
		childWorkers.Add(1)
		go func() {
			defer childWorkers.Done()
			HandleError(run, self.endWith)
		}()
	}

	runChild(func() {
		defer self.cancel()

		dnsCombineQueue := newCombineQueue(self.settings)
		defer func() {
			// release any partially-assembled packets when the consumer exits
			for _, item := range dnsCombineQueue.orderedItems {
				for _, p := range item.packets {
					if p != nil {
						MessagePoolReturn(p.data)
					}
				}
			}
		}()
		expiryTimer := newDnsExpiryTimer()
		defer expiryTimer.stop()
		var expiry <-chan time.Time
		resetExpiry := func() {
			if oldest, ok := dnsCombineQueue.OldestUpdateTime(); ok {
				expiry = expiryTimer.armBy(oldest.Add(self.settings.DnsStateTimeout))
			}
			// with nothing to expire, a pending timer fires once more and
			// finds nothing
		}

		for {
			select {
			case <-self.ctx.Done():
				return
			case <-expiry:
				expiryTimer.fired()
				expiry = nil
				dnsCombineQueue.RemoveOlder(time.Now().Add(-self.settings.DnsStateTimeout))
				resetExpiry()
			case r := <-readPipeline:
				minUpdateTime := time.Now().Add(-self.settings.DnsStateTimeout)
				dnsCombineQueue.RemoveOlder(minUpdateTime)

				out, limit, err := dnsCombineQueue.Combine(r.addr, r.header, r.data)
				resetExpiry()
				if err != nil || limit {
					// drop the fragment, which is anyone's to send, so one line an
					// interval says as much as one a fragment
					MessagePoolReturn(r.data)
					if allowed, suppressed := self.combineDropLog.Allow(time.Now()); allowed {
						if err == nil {
							err = errors.New("over a limit")
						}
						self.log.Errorf("[pt]dropped a fragment, %d more since the last line: %s\n", suppressed, err)
					}
					continue
				}

				if out == nil {
					// packet not combined
					continue
				}

				// fmt.Printf("PACKET COMBINE ONE %s\n", string(out.data))

				select {
				case <-self.ctx.Done():
					MessagePoolReturn(out.data)
					return
				case self.in <- out:
				}
			}
		}
	})

	runChild(func() {
		defer self.cancel()
		if self.dnsPumpQueue == nil {
			<-self.ctx.Done()
			return
		}
		expiryTimer := newDnsExpiryTimer()
		defer expiryTimer.stop()
		var expiry <-chan time.Time
		resetExpiry := func() {
			if oldest, ok := self.dnsPumpQueue.OldestUpdateTime(); ok {
				expiry = expiryTimer.armBy(oldest.Add(self.settings.DnsStateTimeout))
			}
			// with nothing to expire, a pending timer fires once more and
			// finds nothing
		}

		for {
			select {
			case <-self.ctx.Done():
				return
			case <-expiry:
				expiryTimer.fired()
				expiry = nil
				self.dnsPumpQueue.RemoveOlder(time.Now().Add(-self.settings.DnsStateTimeout))
				resetExpiry()
			case item := <-pumpPipeline:
				minUpdateTime := time.Now().Add(-self.settings.DnsStateTimeout)
				self.dnsPumpQueue.RemoveOlder(minUpdateTime)
				// if limit, drop the pump header but continue to process the packet
				limit := self.dnsPumpQueue.Add(item)
				resetExpiry()
				if self.pumpExpiryArmsForTest != nil {
					self.pumpExpiryArmsForTest(expiryTimer.arms)
				}
				if self.pumpAddedForTest != nil {
					self.pumpAddedForTest(item, limit)
				}
			}
		}
	})

	packetData := make([]byte, 2048)
	// the codec's scratch for every datagram this loop decodes: the decoded
	// data is copied out (MessagePoolCopy) before the next decode reuses it
	buf := MessagePoolGet(dnsCarrierCodecByteCount)
	defer MessagePoolReturn(buf)
	var readRetryBackoff time.Duration

	for {
		// self.packetConn.SetReadDeadline(time.Now().Add(self.settings.DnsReadTimeout))
		n, addr, err := self.packetConn.ReadFrom(packetData)
		if err != nil {
			select {
			case <-self.ctx.Done():
				return
			default:
			}
			retries := packetTranslationReadRetries(err)
			err = socketErrorWithoutAddress(err)
			if errors.Is(err, packetTranslationReadTooLong) {
				// a lost datagram, with nothing to wait out. A client's socket takes
				// one from anyone who knows its port, as a server's does
				if allowed, suppressed := self.readRetryLog.Allow(time.Now()); allowed {
					self.log.Errorf("[pt]dropped a datagram too long to read, %d more since the last line\n", suppressed)
				}
				continue
			}
			if self.dnsClient {
				self.log.Infof("[pt]read err = %s\n", err)
				return
			}
			if !retries {
				self.log.Errorf("[pt]read err = %s\n", err)
				self.endWith(err)
				return
			}
			if allowed, suppressed := self.readRetryLog.Allow(time.Now()); allowed {
				self.log.Errorf("[pt]read err, retrying, %d more since the last line: %s\n", suppressed, err)
			}
			readRetryBackoff = min(
				max(2*readRetryBackoff, packetTranslationReadRetryMinBackoff),
				packetTranslationReadRetryMaxBackoff,
			)
			select {
			case <-self.ctx.Done():
				return
			case <-time.After(readRetryBackoff):
			}
			continue
		}
		readRetryBackoff = 0
		// self.log.Infof("[pt]read raw\n")

		var header [18]byte
		var data []byte
		var tld []byte

		if self.dnsClient {
			_, _, header, data, err = decodeDnsResponse(
				packetData[:n],
				buf,
				self.dnsResponseTlds,
			)
			if err != nil {
				continue
			}
		} else {
			var id uint16
			var otherData bool
			var edns bool
			var question *dnsmessage.Question
			id, header, data, tld, err, otherData, edns, question = decodeDnsRequest(
				packetData[:n],
				buf,
				self.settings.DnsTlds,
			)
			if err != nil && !errors.Is(err, errDnsRequestNotCarrier) {
				continue
			}
			if err != nil || otherData {
				// a normal non-pt dns request, under a carrier tld or not
				self.handleDnsOther(packetData[:n], addr)
				continue
			}

			if 0 < len(self.headerPrefix) && !slices.Equal(self.headerPrefix, header[0:len(self.headerPrefix)]) {
				// the header does not match the prefix, drop
				continue
			}

			if self.log.V(2).Enabled() {
				self.log.Infof("[pt]decode one: %v, %v (%d/%d), (%d), %s, %s, %v\n", id, header, header[17], header[16], len(data), string(tld), err, otherData)
			}

			item := &pumpItem{
				addr:     addr,
				id:       id,
				header:   header,
				tld:      tld,
				question: question,
				edns:     edns,

				recursionDesired: packetData[dnsHeaderFlagsIndex]&dnsHeaderRecursionDesired != 0,
			}

			select {
			case pumpPipeline <- item:
			case <-self.ctx.Done():
				return
			// if limit, drop the pump header but continue to process the packet
			default:
			}
		}

		if c := uint8(header[16]); c == 0 {
			// just a pump
			continue
		}

		// dataCopy := make([]byte, len(data))
		// copy(dataCopy, data)
		r := &readData{
			addr:   addr,
			header: header,
			data:   MessagePoolCopy(data),
			tld:    tld,
		}

		select {
		case readPipeline <- r:
		case <-self.ctx.Done():
			MessagePoolReturn(r.data)
			return
		}
	}
}

func (self *packetTranslation) handleDnsOther(packetData []byte, addr net.Addr) (err error) {
	p := &dnsmessage.Parser{}
	_, err = p.Start(packetData)
	if err != nil {
		return
	}

	var qs []dnsmessage.Question
	qs, err = p.AllQuestions()
	if err != nil {
		return
	}
	for _, q := range qs {
		switch q.Type {
		case dnsmessage.TypeNS:
			// FIXME handle NS and zone requests by writing packets to forward

			// else unknown
		}
	}

	if handler := self.settings.DnsOtherHandler; handler != nil {
		// the read buffer is reused by the next read, so the handler is given
		// bytes of its own; a query that does not parse never reaches it,
		// which is the cheapest place to drop junk under a flood
		handler(slices.Clone(packetData), addr)
	}

	return
}

func (self *packetTranslation) currentReadDeadline() (time.Time, bool, <-chan struct{}) {
	self.deadlineLock.Lock()
	defer self.deadlineLock.Unlock()
	return self.readDeadline, self.readDeadlineWakeup, self.readDeadlineMonitor.NotifyChannel()
}

func (self *packetTranslation) currentWriteDeadline() (time.Time, <-chan struct{}) {
	self.deadlineLock.Lock()
	defer self.deadlineLock.Unlock()
	return self.writeDeadline, self.writeDeadlineMonitor.NotifyChannel()
}

// deadlineAfter returns the timeout signal used by PacketConn deadline waits.
// The test seam makes timer-driven branches deterministic without changing
// production deadline behavior.
func (self *packetTranslation) deadlineAfter(timeout time.Duration) <-chan time.Time {
	if self.deadlineAfterForTest != nil {
		return self.deadlineAfterForTest(timeout)
	}
	return time.After(timeout)
}

// packetTranslationDeadlineError preserves the net.PacketConn deadline error
// contract while identifying which operation expired.
func packetTranslationDeadlineError(operation string) error {
	return &net.OpError{
		Op:  operation,
		Net: "packet translation",
		Err: os.ErrDeadlineExceeded,
	}
}

// packetTranslationClosedError preserves the net.PacketConn closed-connection
// contract for operations released by packet translation shutdown.
func packetTranslationClosedError(operation string) error {
	return &net.OpError{
		Op:  operation,
		Net: "packet translation",
		Err: net.ErrClosed,
	}
}

// logReadDeadline distinguishes an elapsed read deadline from an already
// expired deadline used to wake a blocked PacketConn reader. quic-go uses the
// latter during Transport.Close; retain it at V(1) without reporting a
// misleading operational timeout at INFO.
func (self *packetTranslation) logReadDeadline(wakeup bool) {
	if wakeup {
		if verbose := self.log.V(1); verbose.Enabled() {
			verbose.Infof("[pt]read packet deadline wakeup\n")
		}
		return
	}
	self.log.Infof("[pt]read packet timeout\n")
}

// waitForWireWrite keeps PacketConn.WriteTo synchronous with the translated
// wire writes it represents. In particular, a caller may close the PacketConn
// immediately after a successful return without losing an accepted QUIC close
// packet from the encoder queue.
func (self *packetTranslation) waitForWireWrite(
	writeResult <-chan error,
	packetByteCount int,
) (int, error) {
	for {
		// Prefer an already-published disposition over a concurrent shutdown.
		select {
		case err := <-writeResult:
			if err != nil {
				return 0, err
			}
			return packetByteCount, nil
		default:
		}

		writeDeadline, deadlineChanged := self.currentWriteDeadline()
		if writeDeadline.IsZero() {
			select {
			case err := <-writeResult:
				if err != nil {
					return 0, err
				}
				return packetByteCount, nil
			case <-self.ctx.Done():
				return 0, packetTranslationClosedError("write")
			case <-deadlineChanged:
			}
			continue
		}

		timeout := time.Until(writeDeadline)
		if timeout <= 0 {
			self.log.Infof("[pt]write packet timeout\n")
			return 0, packetTranslationDeadlineError("write")
		}
		select {
		case err := <-writeResult:
			if err != nil {
				return 0, err
			}
			return packetByteCount, nil
		case <-self.ctx.Done():
			return 0, packetTranslationClosedError("write")
		case <-self.deadlineAfter(timeout):
			self.log.Infof("[pt]write packet timeout\n")
			return 0, packetTranslationDeadlineError("write")
		case <-deadlineChanged:
		}
	}
}

func (self *packetTranslation) WriteTo(packetData []byte, addr net.Addr) (n int, err error) {
	if !self.beginOperation() {
		return 0, packetTranslationClosedError("write")
	}
	defer self.operationWg.Done()

	// packetDataCopy := make([]byte, len(packetData))
	// copy(packetDataCopy, packetData)
	packetDataCopy := MessagePoolCopy(packetData)
	queued := false
	defer func() {
		if !queued {
			MessagePoolReturn(packetDataCopy)
		}
	}()

	p := &packet{
		data:        packetDataCopy,
		addr:        addr,
		writeResult: make(chan error, 1),
	}

	for {
		writeDeadline, deadlineChanged := self.currentWriteDeadline()
		if writeDeadline.IsZero() {
			select {
			case <-self.ctx.Done():
				err = packetTranslationClosedError("write")
				return
			case self.out <- p:
				queued = true
				self.log.V(2).Infof("[pt]write packet\n")
				return self.waitForWireWrite(p.writeResult, len(packetData))
			case <-deadlineChanged:
			}
			continue
		}

		timeout := writeDeadline.Sub(time.Now())
		if timeout <= 0 {
			err = packetTranslationDeadlineError("write")
			self.log.Infof("[pt]write packet timeout\n")
			return
		}
		// Ready fast path: a deadline must be checked first, but a write that can
		// complete now does not need to allocate a timer.
		select {
		case <-self.ctx.Done():
			err = packetTranslationClosedError("write")
			return
		case self.out <- p:
			queued = true
			self.log.V(2).Infof("[pt]write packet\n")
			return self.waitForWireWrite(p.writeResult, len(packetData))
		case <-deadlineChanged:
			continue
		default:
		}
		select {
		case <-self.ctx.Done():
			err = packetTranslationClosedError("write")
			return
		case self.out <- p:
			queued = true
			self.log.V(2).Infof("[pt]write packet\n")
			return self.waitForWireWrite(p.writeResult, len(packetData))
		case <-self.deadlineAfter(timeout):
			err = packetTranslationDeadlineError("write")
			self.log.Infof("[pt]write packet timeout\n")
			return
		case <-deadlineChanged:
		}
	}
}

func (self *packetTranslation) ReadFrom(packetData []byte) (n int, addr net.Addr, err error) {
	if !self.beginOperation() {
		return 0, nil, packetTranslationClosedError("read")
	}
	defer self.operationWg.Done()

	for {
		readDeadline, deadlineWakeup, deadlineChanged := self.currentReadDeadline()
		if readDeadline.IsZero() {
			select {
			case <-self.ctx.Done():
				err = packetTranslationClosedError("read")
				return
			case p := <-self.in:
				addr = p.addr
				n = copy(packetData, p.data)
				MessagePoolReturn(p.data)
				self.log.V(2).Infof("[pt]read packet\n")
				return
			case <-deadlineChanged:
			}
			continue
		}

		timeout := readDeadline.Sub(time.Now())
		if timeout <= 0 {
			err = packetTranslationDeadlineError("read")
			self.logReadDeadline(deadlineWakeup)
			return
		}
		// Ready fast path: preserve expired-deadline behavior while avoiding a
		// timer allocation when a packet is already queued.
		select {
		case <-self.ctx.Done():
			err = packetTranslationClosedError("read")
			return
		case p := <-self.in:
			addr = p.addr
			n = copy(packetData, p.data)
			MessagePoolReturn(p.data)
			self.log.V(2).Infof("[pt]read packet\n")
			return
		case <-deadlineChanged:
			continue
		default:
		}
		select {
		case <-self.ctx.Done():
			err = packetTranslationClosedError("read")
			return
		case p := <-self.in:
			addr = p.addr
			n = copy(packetData, p.data)
			MessagePoolReturn(p.data)
			self.log.V(2).Infof("[pt]read packet\n")
			return
		case <-self.deadlineAfter(timeout):
			err = packetTranslationDeadlineError("read")
			self.logReadDeadline(deadlineWakeup)
			return
		case <-deadlineChanged:
		}
	}
}

func (self *packetTranslation) LocalAddr() net.Addr {
	return self.packetConn.LocalAddr()
}

func (self *packetTranslation) SetDeadline(t time.Time) error {
	self.deadlineLock.Lock()
	defer self.deadlineLock.Unlock()
	self.readDeadline = t
	self.readDeadlineWakeup = !t.IsZero() && !t.After(time.Now())
	self.writeDeadline = t
	self.readDeadlineMonitor.NotifyAll()
	self.writeDeadlineMonitor.NotifyAll()
	return nil
}

func (self *packetTranslation) SetReadDeadline(t time.Time) error {
	self.deadlineLock.Lock()
	defer self.deadlineLock.Unlock()
	self.readDeadline = t
	self.readDeadlineWakeup = !t.IsZero() && !t.After(time.Now())
	self.readDeadlineMonitor.NotifyAll()
	return nil
}

func (self *packetTranslation) SetWriteDeadline(t time.Time) error {
	self.deadlineLock.Lock()
	defer self.deadlineLock.Unlock()
	self.writeDeadline = t
	self.writeDeadlineMonitor.NotifyAll()
	return nil
}

func (self *packetTranslation) Close() error {
	return self.close()
}

func (self *packetTranslation) close() error {
	self.closeOnce.Do(func() {
		self.operationLock.Lock()
		self.operationClosed = true
		self.operationLock.Unlock()
		self.cancel()
		self.closeErr = self.packetConn.Close()
		self.operationWg.Wait()
		self.workerWg.Wait()
		if self.dnsPumpQueue != nil {
			self.dnsPumpQueue.Clear()
		}
		returnPacketTranslationQueue(self.in)
		returnPacketTranslationQueue(self.out)
		returnPacketTranslationQueue(self.forward)
	})
	return self.closeErr
}

// returnPacketTranslationQueue releases ownership after every producer and
// consumer of a retired packet queue has joined.
func returnPacketTranslationQueue(queue chan *packet) {
	for {
		select {
		case queued := <-queue:
			if queued != nil {
				finishPacketWrite(queued, net.ErrClosed)
				MessagePoolReturn(queued.data)
			}
		default:
			return
		}
	}
}

func (self *packetTranslation) SetReadBuffer(bytes int) error {
	conn, ok := self.packetConn.(interface{ SetReadBuffer(int) error })
	if !ok {
		return fmt.Errorf("Set read buffer not supporter on underlying packet conn: %T", self.packetConn)
	}
	return conn.SetReadBuffer(bytes)
}

func (self *packetTranslation) SetWriteBuffer(bytes int) error {
	conn, ok := self.packetConn.(interface{ SetWriteBuffer(int) error })
	if !ok {
		return fmt.Errorf("Set write buffer not supporter on underlying packet conn: %T", self.packetConn)
	}
	return conn.SetWriteBuffer(bytes)
}

// func keyFromHeader(header [18]byte) (key [17]byte) {
// 	key = [17]byte(header)
// 	return key
// }
