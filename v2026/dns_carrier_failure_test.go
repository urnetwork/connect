package connect

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	quic "github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/testutils/simnet"
)

// The failures of one dns carrier dial and exchange, through the api's alt
// whodis dialer and the production translation, against an in-memory front
// (dns_carrier_network_test.go). The platform transport's are in
// transport_dns_carrier_failure_test.go, and the codec's in transport_pt_*.

// One api request by the strategy's alt whodis dialer alone, within the
// strategy's request timeout.
func carrierTestWhodisGet(t *testing.T, ctx context.Context, strategy *ClientStrategy) (took time.Duration, err error) {
	t.Helper()
	client := testAltDialer(t, strategy, "alt whodis").HttpClient()
	start := time.Now()
	requestCtx, requestCancel := context.WithTimeout(ctx, strategy.settings.RequestTimeout)
	defer requestCancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, "https://"+carrierTestApiHost+"/hello", nil)
	if err != nil {
		return 0, err
	}
	response, err := client.Do(request)
	if err != nil {
		return time.Since(start), err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err == nil && string(body) != testAltBodyText {
		err = fmt.Errorf("body %q", body)
	}
	return time.Since(start), err
}

// One client and its fronts of a path test.
type carrierTestPath struct {
	network  *carrierTestNetwork
	strategy *ClientStrategy
	// the context of the client's requests, which holds the memory its dials
	// claim, and what ends it
	ctx    context.Context
	cancel context.CancelFunc
	fronts []*carrierTestFront
}

// How a path test differs from a phone of the space whose front serves whodis
// on 53 of its v4 address.
type carrierTestPathOptions struct {
	// the ports the front serves whodis on
	ports       []int
	certificate *carrierTestCertificate
	front       carrierTestFrontOptions
	client      carrierTestClientOptions
	// the carrier claims the client's memory budget holds, one for a phone's
	claims int
}

// Runs the test in a bubble of its own, and checks that the client ends
// holding nothing.
func runCarrierTestPath(t *testing.T, options carrierTestPathOptions, run func(t *testing.T, path *carrierTestPath)) {
	t.Helper()
	MessagePoolReturn(MessagePoolGet(1))
	certificate := newCarrierTestSpaceCertificate(t)
	if options.certificate == nil {
		options.certificate = certificate
	}
	if len(options.ports) == 0 {
		options.ports = []int{DefaultDnsPort}
	}
	options.claims = max(1, options.claims)
	options.front.whodis = true
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		path := &carrierTestPath{network: newCarrierTestNetwork(carrierTestLatency), cancel: cancel}
		for _, port := range options.ports {
			path.fronts = append(path.fronts, newCarrierTestFront(t, path.network, port, options.certificate, options.front))
		}
		path.strategy = newCarrierTestStrategy(ctx, path.network, certificate.roots, options.client)
		platformSettings := testingDefaultPlatformTransportSettingsWithMemoryTarget(mib(20))
		path.ctx = (&PlatformTransport{settings: platformSettings}).dialContext(ctx)
		policy := newExtenderQuicMemoryPolicy(path.ctx, &path.strategy.settings.ConnectSettings)
		policy.packetTranslationSettings()
		budget := NewPlatformTransportBudget(policy.byteCount*ByteCount(options.claims), options.claims)
		platformSettings.PlatformTransportBudget = budget
		run(t, path)
		carrierTestCancelAndWait(cancel)
		for _, front := range path.fronts {
			front.close()
		}
		if opened, live := path.network.socketCounts(); live != 0 {
			t.Errorf("the client left %d of its %d sockets open", live, opened)
		}
		if stats := budget.Stats(); stats.UsedByteCount != 0 {
			t.Errorf("the client left %d bytes claimed", stats.UsedByteCount)
		}
	})
}

// Fails the test unless the request answered within the bound.
func expectCarrierTestAnswer(t *testing.T, what string, took time.Duration, err error, bound time.Duration) {
	t.Helper()
	if err != nil || bound < took {
		t.Errorf("%s: answered after %s with %v, want an answer within %s", what, took, err, bound)
	}
}

// A path that loses, repeats or reorders the carrier's datagrams, or admits few
// of them, costs a request the time to send again, and nothing else.
func TestDnsCarrierAnswersOverAnImperfectPath(t *testing.T) {
	for _, c := range []struct {
		what  string
		shape func(network *carrierTestNetwork) carrierTestShape
		bound time.Duration
	}{
		{
			what:  "no fault",
			shape: func(*carrierTestNetwork) carrierTestShape { return nil },
			bound: time.Second,
		},
		{
			what: "every datagram twice",
			shape: func(*carrierTestNetwork) carrierTestShape {
				return func(*simnet.Packet) []time.Duration {
					return []time.Duration{carrierTestLatency, carrierTestLatency + time.Millisecond}
				}
			},
			bound: time.Second,
		},
		{
			what: "reordered within 100 ms",
			shape: func(*carrierTestNetwork) carrierTestShape {
				count := 0
				return func(*simnet.Packet) []time.Duration {
					count += 1
					return []time.Duration{carrierTestLatency + time.Duration(count*37%100)*time.Millisecond}
				}
			},
			bound: 3 * time.Second,
		},
		{
			what: "one datagram of 200 lost",
			shape: func(*carrierTestNetwork) carrierTestShape {
				count := 0
				return func(*simnet.Packet) []time.Duration {
					count += 1
					if count%200 == 17 {
						return nil
					}
					return []time.Duration{carrierTestLatency}
				}
			},
			bound: 5 * time.Second,
		},
		{
			what: "bursts of 30 datagrams of each 100 lost",
			shape: func(*carrierTestNetwork) carrierTestShape {
				count := 0
				return func(*simnet.Packet) []time.Duration {
					count += 1
					if 10 <= count%100 && count%100 < 40 {
						return nil
					}
					return []time.Duration{carrierTestLatency}
				}
			},
			bound: 10 * time.Second,
		},
		{
			what: "queries admitted at 20 a second",
			shape: func(*carrierTestNetwork) carrierTestShape {
				const rate = 20.0
				tokens := rate
				lastTime := time.Now()
				return func(packet *simnet.Packet) []time.Duration {
					if _, ok := carrierTestFrontAddr(packet.To); ok {
						now := time.Now()
						tokens = min(rate, tokens+rate*now.Sub(lastTime).Seconds())
						lastTime = now
						if tokens < 1 {
							return nil
						}
						tokens -= 1
					}
					return []time.Duration{carrierTestLatency}
				}
			},
			bound: 10 * time.Second,
		},
	} {
		runCarrierTestPath(t, carrierTestPathOptions{}, func(t *testing.T, path *carrierTestPath) {
			path.network.setShape(c.shape(path.network))
			took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
			expectCarrierTestAnswer(t, c.what, took, err, c.bound)
			if count := path.fronts[0].apiRequestCount(); count != 1 {
				t.Errorf("%s: the front answered %d requests", c.what, count)
			}
		})
	}
}

// The loss of any one datagram of a request, in either direction, costs at most
// a retransmission: a packet is lost with any of its fragments, and no fragment
// of it is kept for another.
func TestDnsCarrierAnswersWithoutAnyOneDatagram(t *testing.T) {
	for _, toFront := range []bool{true, false} {
		for lost := 0; lost < 40; lost += 1 {
			what := fmt.Sprintf("datagram %d toward the front=%t lost", lost, toFront)
			runCarrierTestPath(t, carrierTestPathOptions{}, func(t *testing.T, path *carrierTestPath) {
				count := 0
				path.network.setShape(func(packet *simnet.Packet) []time.Duration {
					if _, ok := carrierTestFrontAddr(packet.To); ok == toFront {
						count += 1
						if count-1 == lost {
							return nil
						}
					}
					return []time.Duration{carrierTestLatency}
				})
				took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
				expectCarrierTestAnswer(t, what, took, err, 2*time.Second)
			})
		}
	}
}

// What a hostile or broken resolver makes of one datagram.
func carrierTestBrokenCopies(data []byte) [][]byte {
	copies := [][]byte{{}, {0}, data[:min(11, len(data))], data[:len(data)/2], data[:len(data)-1]}
	truncated := slices.Clone(data)
	truncated[2] |= 0x02
	copies = append(copies, truncated[:min(12, len(truncated))])
	counts := slices.Clone(data)
	binary.BigEndian.PutUint16(counts[4:], 0xffff)
	copies = append(copies, counts)
	answers := slices.Clone(data)
	binary.BigEndian.PutUint16(answers[6:], 0xffff)
	copies = append(copies, answers)
	inverted := slices.Clone(data)
	for i := 12; i < len(inverted); i += 1 {
		inverted[i] ^= 0xff
	}
	copies = append(copies, inverted)
	return append(copies, bytes.Repeat([]byte{0xc0, 0x0c}, 1024))
}

// Datagrams cut short, with a truncation bit, with counts they do not hold or
// with no carrier name are dropped by whichever end they reach, ahead of the
// genuine ones.
func TestDnsCarrierDropsBrokenDatagrams(t *testing.T) {
	runCarrierTestPath(t, carrierTestPathOptions{}, func(t *testing.T, path *carrierTestPath) {
		path.network.setShape(func(packet *simnet.Packet) []time.Duration {
			for _, broken := range carrierTestBrokenCopies(packet.Data) {
				path.network.deliverLocked(simnet.Packet{To: packet.To, From: packet.From, Data: broken}, carrierTestLatency)
			}
			return []time.Duration{carrierTestLatency + time.Millisecond}
		})
		took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
		expectCarrierTestAnswer(t, "broken copies ahead of every datagram", took, err, time.Second)
	})
}

// A datagram whose content the path alters costs the packet it is a fragment
// of, which QUIC does not authenticate and sends again.
func TestDnsCarrierSendsAnAlteredPacketAgain(t *testing.T) {
	for _, toFront := range []bool{true, false} {
		for altered := 0; altered < 12; altered += 1 {
			what := fmt.Sprintf("datagram %d toward the front=%t altered", altered, toFront)
			runCarrierTestPath(t, carrierTestPathOptions{}, func(t *testing.T, path *carrierTestPath) {
				count := 0
				path.network.setShape(func(packet *simnet.Packet) []time.Duration {
					if _, ok := carrierTestFrontAddr(packet.To); ok == toFront {
						count += 1
						if count-1 == altered {
							// within the encoded packet, past its header
							data := slices.Clone(packet.Data)
							data[len(data)/2] ^= 0x01
							packet.Data = data
						}
					}
					return []time.Duration{carrierTestLatency}
				})
				took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
				expectCarrierTestAnswer(t, what, took, err, 2*time.Second)
			})
		}
	}
}

// A response is the one its carrier header says, whatever its dns id and the
// name it answers, which a front pairs with the requests it has: it may hold
// fewer than the fragments it sends.
func TestDnsCarrierReadsAResponseByItsHeader(t *testing.T) {
	runCarrierTestPath(t, carrierTestPathOptions{}, func(t *testing.T, path *carrierTestPath) {
		path.network.setShape(func(packet *simnet.Packet) []time.Duration {
			if _, ok := carrierTestFrontAddr(packet.From); ok {
				data := slices.Clone(packet.Data)
				binary.BigEndian.PutUint16(data, 0x5555)
				packet.Data = data
			}
			return []time.Duration{carrierTestLatency}
		})
		took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
		expectCarrierTestAnswer(t, "every response under one id", took, err, time.Second)
	})
}

// A dns answer of the query with the rcode and nothing else.
func carrierTestRcodeAnswer(query []byte, rcode dnsmessage.RCode) []byte {
	answer := slices.Clone(query)
	// response, recursion available, and the query's id and question
	answer[2] |= 0x80
	answer[3] = 0x80 | byte(rcode)
	return answer
}

var carrierTestRcodes = []dnsmessage.RCode{
	dnsmessage.RCodeFormatError,
	dnsmessage.RCodeServerFailure,
	dnsmessage.RCodeNameError,
	dnsmessage.RCodeNotImplemented,
	dnsmessage.RCodeRefused,
}

// A resolver in the way that refuses the carrier's queries is no answer: a
// front behind it on 53 is reached on 4053 once 53 has been silent for the
// stall, whichever code it answers, and where it answers beside the front, as
// one that forwards as well does, 53 works.
func TestDnsCarrierPassesARefusingResolver(t *testing.T) {
	for _, rcode := range carrierTestRcodes {
		for _, forwards := range []bool{false, true} {
			what := fmt.Sprintf("%s, forwards=%t", rcode, forwards)
			runCarrierTestPath(t, carrierTestPathOptions{ports: []int{DefaultDnsPort, DefaultWhodisPort}}, func(t *testing.T, path *carrierTestPath) {
				path.network.setShape(func(packet *simnet.Packet) []time.Duration {
					if frontAddr, ok := carrierTestFrontAddr(packet.To); ok && frontAddr.Port == DefaultDnsPort {
						path.network.deliverLocked(simnet.Packet{
							To:   packet.From,
							From: packet.To,
							Data: carrierTestRcodeAnswer(packet.Data, rcode),
						}, carrierTestLatency)
						if !forwards {
							return nil
						}
					}
					return []time.Duration{carrierTestLatency}
				})
				took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
				bound := time.Second
				if !forwards {
					bound = path.strategy.settings.AltWhodisRaceStallTimeout + time.Second
				}
				expectCarrierTestAnswer(t, what, took, err, bound)
				if viaDns := path.fronts[0].apiRequestCount() == 1; viaDns != forwards {
					t.Errorf("%s: answered on 53=%t", what, viaDns)
				}
			})
		}
	}
}

// A path that strips the queries' edns option reaches a front that answers
// without it. One that refuses the option, or passes no datagram over the 512
// bytes dns had before it, carries nothing on that port: the front's full
// responses are larger. The other port is reached once 53 has stalled.
func TestDnsCarrierMeetsAPathWithoutEdns(t *testing.T) {
	for _, c := range []struct {
		what   string
		shape  func(network *carrierTestNetwork, packet *simnet.Packet, frontAddr *net.UDPAddr, toFront bool) bool
		onPort int
	}{
		{
			what: "option stripped",
			shape: func(_ *carrierTestNetwork, packet *simnet.Packet, _ *net.UDPAddr, toFront bool) bool {
				if toFront {
					// the option is the one additional record, eleven bytes
					data := slices.Clone(packet.Data[:len(packet.Data)-11])
					binary.BigEndian.PutUint16(data[10:], 0)
					packet.Data = data
				}
				return true
			},
			onPort: DefaultDnsPort,
		},
		{
			what: "option refused on 53",
			shape: func(network *carrierTestNetwork, packet *simnet.Packet, frontAddr *net.UDPAddr, toFront bool) bool {
				if !toFront || frontAddr.Port != DefaultDnsPort {
					return true
				}
				network.deliverLocked(simnet.Packet{
					To:   packet.From,
					From: packet.To,
					Data: carrierTestRcodeAnswer(packet.Data, dnsmessage.RCodeFormatError),
				}, carrierTestLatency)
				return false
			},
			onPort: DefaultWhodisPort,
		},
		{
			what: "nothing over 512 bytes on 53",
			shape: func(_ *carrierTestNetwork, packet *simnet.Packet, frontAddr *net.UDPAddr, _ bool) bool {
				return frontAddr.Port != DefaultDnsPort || len(packet.Data) <= 512
			},
			onPort: DefaultWhodisPort,
		},
	} {
		runCarrierTestPath(t, carrierTestPathOptions{ports: []int{DefaultDnsPort, DefaultWhodisPort}}, func(t *testing.T, path *carrierTestPath) {
			path.network.setShape(func(packet *simnet.Packet) []time.Duration {
				frontAddr, toFront := carrierTestFrontAddr(packet.To)
				if !toFront {
					frontAddr, _ = carrierTestFrontAddr(packet.From)
				}
				if !c.shape(path.network, packet, frontAddr, toFront) {
					return nil
				}
				return []time.Duration{carrierTestLatency}
			})
			took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
			// a 53 that hears the front's smaller packets, the acknowledgements of
			// what it sends again, stalls between two of them
			expectCarrierTestAnswer(t, c.what, took, err, path.strategy.settings.RequestTimeout)
			for i, port := range []int{DefaultDnsPort, DefaultWhodisPort} {
				if answered := path.fronts[i].apiRequestCount() == 1; answered != (port == c.onPort) {
					t.Errorf("%s: answered on %d=%t", c.what, port, answered)
				}
			}
		})
	}
}

// The wire sizes of the carrier: every request fits the 512 bytes dns had
// before edns, and every response the 1232 its option advertises, whichever
// packet it carries. A full response is over 512 bytes, which a path without
// edns does not pass.
func TestDnsCarrierDatagramsFitWhatTheyAdvertise(t *testing.T) {
	buf := make([]byte, dnsCarrierCodecByteCount)
	tld := []byte(DefaultExtenderDnsTld)
	maxRequest, maxResponse := 0, 0
	for size := range 1500 {
		packet := bytes.Repeat([]byte{0xff}, size)
		header := [18]byte{16: uint8(encodeDnsRequestCount(packet, tld))}
		for rest := packet; ; {
			n, out, err := encodeDnsRequest(1, header, rest, buf, tld)
			if err != nil {
				t.Fatal(err)
			}
			maxRequest = max(maxRequest, len(out))
			if rest = rest[n:]; len(rest) == 0 {
				break
			}
		}
		for rest := packet; ; {
			n, out, err := encodeDnsResponse(1, nil, header, header, rest, buf, tld, true)
			if err != nil {
				t.Fatal(err)
			}
			maxResponse = max(maxResponse, len(out))
			if rest = rest[n:]; len(rest) == 0 {
				break
			}
		}
	}
	if 512 < maxRequest || dnsEdnsUdpPayloadByteCount < maxResponse || maxResponse <= 512 {
		t.Errorf("the largest request is %d bytes and the largest response %d", maxRequest, maxResponse)
	}
}

// A client whose queries are under another name is not the front's: it hears
// nothing, its queries are the forwarder's, and the front goes on serving its
// own.
func TestDnsCarrierAnswersNothingUnderAnotherName(t *testing.T) {
	var otherCount atomic.Int32
	runCarrierTestPath(t, carrierTestPathOptions{
		front: carrierTestFrontOptions{translation: func(settings *PacketTranslationSettings) {
			settings.DnsOtherHandler = func([]byte, net.Addr) { otherCount.Add(1) }
		}},
		client: carrierTestClientOptions{configure: func(settings *ClientStrategySettings) {
			settings.DnsTlds = [][]byte{[]byte("other.example.")}
		}},
	}, func(t *testing.T, path *carrierTestPath) {
		took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
		if !errors.Is(err, context.DeadlineExceeded) || path.strategy.settings.RequestTimeout+time.Second < took {
			t.Errorf("a client under another name ended after %s with %v", took, err)
		}
		if conns := path.fronts[0].connCount(); conns != 0 || otherCount.Load() == 0 {
			t.Errorf("the front has %d connections and forwarded %d queries", conns, otherCount.Load())
		}
		strategy := newCarrierTestStrategy(path.ctx, path.network, newCarrierTestSpaceCertificate(t).roots, carrierTestClientOptions{})
		took, err = carrierTestWhodisGet(t, path.ctx, strategy)
		expectCarrierTestAnswer(t, "a client of the front beside it", took, err, time.Second)
	})
}

// A front no datagram reaches ends the request at its deadline, whether the
// budget admits one attempt or every port at once, and leaves nothing.
func TestDnsCarrierEndsAnUnansweredRequestAtItsDeadline(t *testing.T) {
	for _, claims := range []int{1, 2} {
		runCarrierTestPath(t, carrierTestPathOptions{claims: claims}, func(t *testing.T, path *carrierTestPath) {
			path.network.setShape(carrierTestBlackhole)
			took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
			if !errors.Is(err, context.DeadlineExceeded) || path.strategy.settings.RequestTimeout+time.Second < took {
				t.Errorf("%d claims: an unanswered request ended after %s with %v", claims, took, err)
			}
		})
	}
}

// A path that is down for the first seconds of a request, or a front on one
// port of two, does not cost a phone the request: a candidate that stalled goes
// again behind the others, for longer each time. The claim only moved on, from
// 53 to 4053, so a request whose first two seconds on 53 were lost ended at its
// deadline on a blackholed 4053.
func TestDnsCarrierAnswersOnceThePathIsBack(t *testing.T) {
	for _, port := range []int{DefaultDnsPort, DefaultWhodisPort} {
		for _, downFor := range []time.Duration{0, 2500 * time.Millisecond, 5 * time.Second} {
			what := fmt.Sprintf("front on %d, path down for %s", port, downFor)
			runCarrierTestPath(t, carrierTestPathOptions{ports: []int{port}}, func(t *testing.T, path *carrierTestPath) {
				path.network.setShape(carrierTestBlackhole)
				time.AfterFunc(downFor, func() {
					path.network.setShape(carrierTestOnlyPorts(carrierTestLatency, port))
				})
				took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
				expectCarrierTestAnswer(t, what, took, err, 2*downFor+5*time.Second)
			})
		}
	}
}

// A front at its connection cap refuses the handshake: the request fails in a
// round trip rather than at its deadline, and the next one answers once the
// front has room.
func TestDnsCarrierHearsARefusal(t *testing.T) {
	var full atomic.Bool
	full.Store(true)
	runCarrierTestPath(t, carrierTestPathOptions{
		ports: []int{DefaultDnsPort, DefaultWhodisPort},
		front: carrierTestFrontOptions{admit: func() error {
			if full.Load() {
				return errors.New("synthetic cap")
			}
			return nil
		}},
	}, func(t *testing.T, path *carrierTestPath) {
		took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
		var transportErr *quic.TransportError
		if !errors.As(err, &transportErr) || transportErr.ErrorCode != quic.ConnectionRefused || time.Second < took {
			t.Errorf("a front at its cap answered %v after %s", err, took)
		}
		full.Store(false)
		took, err = carrierTestWhodisGet(t, path.ctx, path.strategy)
		expectCarrierTestAnswer(t, "a front with room again", took, err, time.Second)
	})
}

// A front whose certificate does not verify for the api, for its name, its date
// or its issuer, is refused at once on every port, with the cause.
func TestDnsCarrierRefusesACertificate(t *testing.T) {
	space := newCarrierTestSpaceCertificate(t)
	newCertificate := func(validFrom time.Duration, validFor time.Duration, hosts ...string) *carrierTestCertificate {
		certPem, keyPem, err := selfSign(hosts, "dns carrier test", validFrom, validFor)
		if err != nil {
			t.Fatal(err)
		}
		certificate := &carrierTestCertificate{roots: space.roots}
		if certificate.certificate, err = tls.X509KeyPair(certPem, keyPem); err != nil {
			t.Fatal(err)
		}
		// verified by its own root, so its name and its date decide
		space.roots.AppendCertsFromPEM(certPem)
		return certificate
	}
	for _, c := range []struct {
		what        string
		certificate *carrierTestCertificate
		check       func(err error) bool
	}{
		{
			what:        "another name",
			certificate: newCarrierTestCertificate(t, "other.space.example"),
			check: func(err error) bool {
				var hostnameErr x509.HostnameError
				var authorityErr x509.UnknownAuthorityError
				return errors.As(err, &hostnameErr) || errors.As(err, &authorityErr)
			},
		},
		{
			what:        "another name under a trusted root",
			certificate: newCertificate(50*365*24*time.Hour, 100*365*24*time.Hour, "other.space.example"),
			check: func(err error) bool {
				var hostnameErr x509.HostnameError
				return errors.As(err, &hostnameErr)
			},
		},
		{
			what:        "expired",
			certificate: newCertificate(100*365*24*time.Hour, 24*time.Hour, carrierTestApiHost),
			check: func(err error) bool {
				var invalidErr x509.CertificateInvalidError
				return errors.As(err, &invalidErr) && invalidErr.Reason == x509.Expired
			},
		},
	} {
		runCarrierTestPath(t, carrierTestPathOptions{
			ports:       []int{DefaultDnsPort, DefaultWhodisPort},
			certificate: c.certificate,
		}, func(t *testing.T, path *carrierTestPath) {
			took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
			if err == nil || !c.check(err) || 2*time.Second < took {
				t.Errorf("%s: ended after %s with %v", c.what, took, err)
			}
			if count := path.fronts[0].apiRequestCount() + path.fronts[1].apiRequestCount(); count != 0 {
				t.Errorf("%s: %d requests were sent", c.what, count)
			}
		})
	}
}

// A request over a connection whose front has drained goes to the next front
// at once. One whose front went down without a word is lost at its deadline,
// with the connection, and the next one answers.
func TestDnsCarrierOutlivesItsFront(t *testing.T) {
	for _, drains := range []bool{true, false} {
		what := fmt.Sprintf("drains=%t", drains)
		runCarrierTestPath(t, carrierTestPathOptions{}, func(t *testing.T, path *carrierTestPath) {
			took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
			expectCarrierTestAnswer(t, what+": the first request", took, err, time.Second)
			// past the end of its exchange, which a lost acknowledgement would
			// end with the connection
			time.Sleep(5 * time.Second)
			if drains {
				path.fronts[0].close()
			} else {
				path.fronts[0].kill()
			}
			path.fronts[0] = newCarrierTestFront(t, path.network, DefaultDnsPort, newCarrierTestSpaceCertificate(t), carrierTestFrontOptions{whodis: true})
			// past the close's flight
			time.Sleep(time.Second)
			if !drains {
				took, err = carrierTestWhodisGet(t, path.ctx, path.strategy)
				if err == nil || path.strategy.settings.RequestTimeout+time.Second < took {
					t.Errorf("%s: a request to a front that is gone ended after %s with %v", what, took, err)
				}
			}
			took, err = carrierTestWhodisGet(t, path.ctx, path.strategy)
			expectCarrierTestAnswer(t, what+": the next request", took, err, time.Second)
		})
	}
}

// A request canceled at any point of its dial, its handshake or its exchange
// ends at once, and the one made as it ends answers, on the claim that it gives
// back.
func TestDnsCarrierEndsACanceledRequestAtEveryPoint(t *testing.T) {
	for cancelAfter := time.Duration(0); cancelAfter <= 300*time.Millisecond; cancelAfter += 20 * time.Millisecond {
		runCarrierTestPath(t, carrierTestPathOptions{}, func(t *testing.T, path *carrierTestPath) {
			ctx, cancel := context.WithCancel(path.ctx)
			defer cancel()
			start := time.Now()
			time.AfterFunc(cancelAfter, cancel)
			_, err := carrierTestWhodisGet(t, ctx, path.strategy)
			if took := time.Since(start); err != nil && (!errors.Is(err, context.Canceled) || cancelAfter+time.Second < took) {
				t.Errorf("canceled after %s: ended after %s with %v", cancelAfter, took, err)
			}
			took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
			expectCarrierTestAnswer(t, fmt.Sprintf("after a cancel at %s", cancelAfter), took, err, 3*time.Second)
		})
	}
}

// A host of one family, and one of two whose network passes one, are reached on
// the family that works: a phone, whose budget holds one attempt, tries each
// family and port for the stall, and goes again.
func TestDnsCarrierReachesTheFamilyThatWorks(t *testing.T) {
	addr4 := netip.MustParseAddr(carrierTestFrontIp.String())
	addr6 := netip.MustParseAddr(carrierTestFrontIp6.String())
	for _, c := range []struct {
		what  string
		addrs []netip.Addr
		ipv6  bool
		port  int
		// stalls waited out ahead of the candidate that works
		stalls int
	}{
		{what: "a v4 host", addrs: []netip.Addr{addr4}, port: DefaultDnsPort},
		{what: "a v6 host", addrs: []netip.Addr{addr6}, ipv6: true, port: DefaultDnsPort},
		{what: "a v6 host on 4053", addrs: []netip.Addr{addr6}, ipv6: true, port: DefaultWhodisPort, stalls: 1},
		{what: "a dual host, v6 blackholed", addrs: []netip.Addr{addr4, addr6}, port: DefaultDnsPort, stalls: 3},
		{what: "a dual host, v4 blackholed", addrs: []netip.Addr{addr4, addr6}, ipv6: true, port: DefaultDnsPort, stalls: 3},
	} {
		runCarrierTestPath(t, carrierTestPathOptions{
			ports:  []int{c.port},
			front:  carrierTestFrontOptions{ipv6: c.ipv6},
			client: carrierTestClientOptions{doh: &carrierTestDoh{addrs: c.addrs}},
		}, func(t *testing.T, path *carrierTestPath) {
			took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
			bound := time.Second + time.Duration(c.stalls)*path.strategy.settings.AltWhodisRaceStallTimeout
			expectCarrierTestAnswer(t, c.what, took, err, bound)
		})
	}
}

// A name that resolves nowhere opens no socket and ends with the lookup's
// error, before the request's deadline where the resolvers answer.
func TestDnsCarrierEndsWithAFailedLookup(t *testing.T) {
	runCarrierTestPath(t, carrierTestPathOptions{
		client: carrierTestClientOptions{doh: &carrierTestDoh{addrs: nil}},
	}, func(t *testing.T, path *carrierTestPath) {
		took, err := carrierTestWhodisGet(t, path.ctx, path.strategy)
		if err == nil || path.strategy.settings.RequestTimeout < took {
			t.Errorf("a name with no address ended after %s with %v", took, err)
		}
		if opened, _ := path.network.socketCounts(); opened != 0 {
			t.Errorf("a name with no address opened %d sockets", opened)
		}
	})
}
