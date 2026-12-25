// What a flow an exit has taken retains, against what the flows' ledger counts
// for it (ip_remote_multi_client_flow_memory.go): its generation
// (MultiClientSettings.FlowGenerationByteCount), its affinity groups past the
// first (FlowAffinityGroupByteCount), and while it races its race and exits. A
// flow holds more once an exit has taken it than while it waits for one: the
// context its race made, what that race left in it, the exit it is bound to
// and the exits it was offered to. A flow that outgrows its count fails here:
// measure it again and raise the setting.
//
// The flows run through a real multi client to test exits over in-memory
// routes. What they retain is read from a full memory profile as what they
// give back: the flows leave the flow table as the reaper takes them, with
// nothing sent and no time passing, and everything freed was theirs. The index
// maps keep the room the flows grew them to, so what the flows' own functions
// allocated counts whether it is freed or not (memoryBoundTakenFlowSite). The
// flow count puts the maps just past a doubling, their worst.
package connect

import (
	"fmt"
	"net"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// 116 flows with the 16 opened before the measure: a map of 128 slots holds
// 112 entries before it doubles.
const (
	memoryBoundTakenFlowCount     = 100
	memoryBoundTakenFlowWarmCount = 16
	memoryBoundTakenFlowWarmPort  = 50000
	// the widest window a phone runs, the quality window at Android's 64 MiB
	// (sdk mobileTargetScaledCount); the iOS extension runs five exits at 32
	memoryBoundTakenFlowExitCount = 10
)

// The flows one measure opens, and the state it reads them in.
type memoryBoundTakenFlowShape struct {
	version  int
	protocol IpProtocol
	// the flows of each destination address, opened at once
	flowsPerAddress int
	// the server names each destination address has, 0 for none
	namesPerAddress int
	// no exit answers: each flow is still racing them all
	racing bool
	// each flow has kept an acknowledgement its exit refused (tcp), whose
	// evidence stays with it (retainNativeAckRetry)
	refusedAck bool
	// each flow's exit is past AffinityMaxTime and its source connects again,
	// so an affinity transition renews it (tcp)
	renewed bool
}

func (self memoryBoundTakenFlowShape) String() string {
	state := "taken"
	if self.racing {
		state = "racing"
	} else if self.renewed {
		state = "renewed"
	}
	protocolName := "udp"
	if self.protocol == IpProtocolTcp {
		protocolName = "tcp"
	}
	return fmt.Sprintf("%s ip%d flows, %d an address of %d names, %s",
		protocolName, self.version, self.flowsPerAddress, self.namesPerAddress, state)
}

// As many names an address as it says, no two of one base domain.
type memoryBoundTakenFlowNames int

func (self memoryBoundTakenFlowNames) ServerNames(ip string) []string {
	label := strings.NewReplacer(".", "-", ":", "-").Replace(ip)
	names := []string{}
	for i := range int(self) {
		names = append(names, fmt.Sprintf("www.n%d-%s.com", i, label))
	}
	return names
}

// The site of an allocation: the profile reader's, the message pool's, which
// keeps what is returned to it, the flows' own functions', or any other's.
func memoryBoundTakenFlowSite(frames []runtime.Frame) string {
	site := "other"
	for _, frame := range frames {
		switch {
		case strings.HasSuffix(frame.Function, ".readMemoryBoundIosDnsPathProfile"):
			return "reader"
		case strings.Contains(frame.Function, ".(*messagePool)."):
			return "pool"
		case strings.HasSuffix(frame.Function, ".(*RemoteUserNatMultiClient).sendUpdate"),
			strings.HasSuffix(frame.Function, ".(*RemoteUserNatMultiClient).reserveAffinityTransition"),
			strings.HasSuffix(frame.Function, ".(*RemoteUserNatMultiClient).joinRenewedAffinityWithLock"),
			strings.HasSuffix(frame.Function, ".(*RemoteUserNatMultiClient).bindClientFlow"),
			strings.HasSuffix(frame.Function, ".(*multiClientChannelUpdate).context"):
			site = "flow"
		}
	}
	return site
}

func (self memoryBoundTakenFlowShape) path(addressIndex int, port int) *IpPath {
	path := &IpPath{
		Version:         self.version,
		Protocol:        self.protocol,
		SourcePort:      port,
		DestinationPort: 443,
	}
	if self.version == 4 {
		path.SourceIp = net.IPv4(10, 1, 0, 2).To4()
		path.DestinationIp = net.IPv4(203, 0, 113, byte(1+addressIndex)).To4()
	} else {
		path.SourceIp = net.ParseIP("fd00:1::2")
		path.DestinationIp = net.ParseIP("2001:db8::")
		path.DestinationIp[15] = byte(1 + addressIndex)
	}
	if self.protocol == IpProtocolTcp {
		path.SequenceNumber = uint32(100000 + port)
		path.Syn = true
	}
	return path
}

// What a flow of the shape retains and what the flows' ledger counts for it,
// both as what the flows give back when they leave the flow table. Runs in a
// fresh process.
func measureMemoryBoundTakenFlows(t *testing.T, shape memoryBoundTakenFlowShape) (retainedByteCount ByteCount, countedByteCount ByteCount) {
	t.Helper()
	withMemoryBoundIosDnsPathProfile(func() {
		synctest.Test(t, func(t *testing.T) {
			hold := newReraceProviderHold()
			answer := func(path *IpPath) reraceAnswer {
				if shape.racing && path.SourcePort < memoryBoundTakenFlowWarmPort {
					return reraceSilent
				}
				return reraceAccept
			}
			specs := []reraceExitSpec{}
			for i := range memoryBoundTakenFlowExitCount {
				specs = append(specs, reraceExitSpec{name: fmt.Sprintf("exit%d", i), answer: answer, providerHold: hold})
			}
			budget := NewTransferMemoryBudget(mib(64))
			harness := newReraceHarness(t, specs, func(settings *MultiClientSettings) {
				settings.FlowMemoryBudget = budget
				settings.StandingReserve = false
				settings.WindowSizes[WindowTypeQuality] = WindowSizeSettings{
					WindowSizeMin:            memoryBoundTakenFlowExitCount,
					WindowSizeMax:            memoryBoundTakenFlowExitCount,
					WindowSizeHardMax:        memoryBoundTakenFlowExitCount,
					WindowSizeReconnectScale: 1,
				}
			})
			multiClient := harness.multiClient
			// the ip association clusters addresses that open together, and a
			// flow then follows its cluster's exit
			reliabilitySettings := ReliabilitySettingsFrom(multiClient.settings)
			reliabilitySettings.ClusterAffinityFallback = false
			multiClient.SetReliabilitySettings(reliabilitySettings)
			if 0 < shape.namesPerAddress {
				multiClient.SetServerNameLookup(memoryBoundTakenFlowNames(shape.namesPerAddress))
			}

			send := func(paths []*IpPath, build func(path *IpPath) []byte) {
				for _, path := range paths {
					// as the device hands its packets
					multiClient.SendNativePacketBatch(harness.source, protocol.ProvideMode_Network, [][]byte{MessagePoolCopy(build(path))}, 0)
					synctest.Wait()
				}
			}
			// opens the flows at once: every flow races every exit before the
			// first answer arrives
			open := func(paths []*IpPath, sequenceOffset uint32) {
				hold.set(true)
				send(paths, func(path *IpPath) []byte {
					if shape.protocol == IpProtocolUdp {
						return ipOosUdpPacket(path, []byte("open"))
					}
					return reraceTcpPacket(path, tcpFlagSyn, path.SequenceNumber+sequenceOffset, 0, nil)
				})
				hold.set(false)
				synctest.Wait()
			}
			// a request, its answer and the answer's acknowledgement
			exchange := func(paths []*IpPath) {
				if shape.protocol == IpProtocolUdp {
					send(paths, func(path *IpPath) []byte { return ipOosUdpPacket(path, []byte("hello")) })
					return
				}
				send(paths, func(path *IpPath) []byte {
					return reraceTcpPacket(path, tcpFlagAck, path.SequenceNumber+1, reraceServerIsn+1, nil)
				})
				send(paths, func(path *IpPath) []byte {
					return reraceTcpPacket(path, tcpFlagAck|tcpFlagPsh, path.SequenceNumber+1, reraceServerIsn+1, []byte("hello"))
				})
				send(paths, func(path *IpPath) []byte {
					return reraceTcpPacket(path, tcpFlagAck, path.SequenceNumber+6, reraceServerIsn+6, nil)
				})
			}

			warmPaths := []*IpPath{}
			for i := range memoryBoundTakenFlowWarmCount {
				warmPaths = append(warmPaths, shape.path(200+i, memoryBoundTakenFlowWarmPort+i))
			}
			open(warmPaths, 0)
			exchange(warmPaths)
			harness.sleep(time.Second)
			paths := []*IpPath{}
			for i := range memoryBoundTakenFlowCount {
				paths = append(paths, shape.path(i/shape.flowsPerAddress, 20000+i))
			}

			before := readMemoryBoundIosDnsPathProfile(memoryBoundTakenFlowSite)
			open(paths, 0)
			if !shape.racing {
				exchange(paths)
			}
			// the packets' own state and the exits' first stats are gone
			harness.sleep(45 * time.Second)
			renewedUpdates := map[*multiClientChannelUpdate]bool{}
			if shape.renewed {
				for _, path := range paths {
					renewedUpdates[harness.update(path)] = true
				}
				harness.sleep(multiClient.reliabilitySettings().AffinityMaxTime)
				open(paths, 5000)
				harness.sleep(time.Second)
			}

			updates := []*multiClientChannelUpdate{}
			for _, path := range paths {
				update := harness.update(path)
				if update == nil || update.IsDone() || slices.Contains(updates, update) {
					t.Fatalf("%s: no flow of its own for port %d", shape, path.SourcePort)
				}
				if bound := update.client.Load() != nil; bound == shape.racing {
					t.Fatalf("%s: the flow of port %d has an exit: %t", shape, path.SourcePort, bound)
				}
				if groupCount := len(update.affinityIp4Paths) + len(update.affinityIp6Paths); groupCount != max(1, shape.namesPerAddress) {
					t.Fatalf("%s: the flow of port %d joined %d affinity groups", shape, path.SourcePort, groupCount)
				}
				if renewedUpdates[update] {
					t.Fatalf("%s: the flow of port %d was not renewed", shape, path.SourcePort)
				}
				if shape.refusedAck {
					update.nativeAckReplayEvidence = &nativeAckReplayEvidence{}
				}
				updates = append(updates, update)
			}
			updates = nil
			clear(renewedUpdates)

			held := readMemoryBoundIosDnsPathProfile(memoryBoundTakenFlowSite)
			heldCount := budget.CountedByteCount()
			heldPooledCount := groupTestPoolOutstanding()
			func() {
				retired := []retiredMultiClientFlow{}
				func() {
					multiClient.stateLock.Lock()
					defer multiClient.stateLock.Unlock()
					for update := range multiClient.flowUpdates {
						if update.ipPath.SourcePort < memoryBoundTakenFlowWarmPort {
							retired = append(retired, multiClient.detachFlowWithLock(update))
						}
					}
				}()
				if len(retired) != memoryBoundTakenFlowCount {
					t.Fatalf("%s: the flow table held %d generations of %d flows", shape, len(retired), memoryBoundTakenFlowCount)
				}
				for _, flow := range retired {
					flow.update.Close()
				}
			}()
			synctest.Wait()
			dropped := readMemoryBoundIosDnsPathProfile(memoryBoundTakenFlowSite)
			countedByteCount = (heldCount - budget.CountedByteCount()) / memoryBoundTakenFlowCount
			// the flows' pooled buffers, a retry's SYN, go back to the pool's
			// free list: the test's packets are all of its smallest class
			pooledByteCount := (heldPooledCount - groupTestPoolOutstanding()) * int64(retainedMessageCapacity(1))
			retainedByteCount = ByteCount(held["flow"].inUseByteCount-before["flow"].inUseByteCount+
				held["other"].inUseByteCount-dropped["other"].inUseByteCount+pooledByteCount) / memoryBoundTakenFlowCount
			runtime.KeepAlive(paths)
		})
	})
	t.Logf("%s: a flow retains %d bytes and counts %d", shape, retainedByteCount, countedByteCount)
	return
}

// Fails the test where a flow of a shape retains more than the ledger counts.
func assertMemoryBoundTakenFlowsFitTheirCount(t *testing.T, shapes ...memoryBoundTakenFlowShape) {
	t.Helper()
	for _, shape := range shapes {
		retainedByteCount, countedByteCount := measureMemoryBoundTakenFlows(t, shape)
		if retainedByteCount <= 0 {
			t.Errorf("%s: the measure read %d bytes a flow", shape, retainedByteCount)
		}
		if countedByteCount < retainedByteCount {
			t.Errorf("TAKEN_FLOW_PAST_ITS_COUNT: %s: a flow retains %d bytes, past the %d the flows' ledger counts for it",
				shape, retainedByteCount, countedByteCount)
		}
	}
}

// A tcp flow of one affinity group fits FlowGenerationByteCount: the usual flow
// to a new destination, and the most, one of nine flows to a site, one past what
// a group's list holds.
func TestMemoryBoundTakenFlowsFitTheirCount(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	assertMemoryBoundTakenFlowsFitTheirCount(t,
		memoryBoundTakenFlowShape{version: 4, protocol: IpProtocolTcp, flowsPerAddress: 1},
		memoryBoundTakenFlowShape{version: 6, protocol: IpProtocolTcp, flowsPerAddress: affinityGroupListEntryCount + 1, namesPerAddress: 1, refusedAck: true},
	)
}

// So does a udp flow, and one an affinity transition renewed, whose old
// generation is gone. A test of its own: the four in one child took 43 s of its
// 60 on a loaded machine under the race detector.
func TestMemoryBoundTakenUdpAndRenewedFlowsFitTheirCount(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	assertMemoryBoundTakenFlowsFitTheirCount(t,
		memoryBoundTakenFlowShape{version: 6, protocol: IpProtocolUdp, flowsPerAddress: affinityGroupListEntryCount + 1, namesPerAddress: 1},
		memoryBoundTakenFlowShape{version: 6, protocol: IpProtocolTcp, flowsPerAddress: 1, renewed: true},
	)
}

// A flow to an address of several server names joins a group for each, and
// each past the first fits FlowAffinityGroupByteCount. Root cause: a
// generation counted the same whatever it joined, so a flow to an address of
// four names, up to 5.1 KB over ipv6, counted 3.5 KiB.
func TestMemoryBoundTakenFlowsOfASharedAddressFitTheirCount(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	assertMemoryBoundTakenFlowsFitTheirCount(t,
		memoryBoundTakenFlowShape{version: 6, protocol: IpProtocolTcp, flowsPerAddress: affinityGroupListEntryCount + 1, namesPerAddress: 3},
		memoryBoundTakenFlowShape{version: 6, protocol: IpProtocolTcp, flowsPerAddress: affinityGroupListEntryCount + 1, namesPerAddress: maxServerNamesPerIp},
		memoryBoundTakenFlowShape{version: 4, protocol: IpProtocolTcp, flowsPerAddress: 1, namesPerAddress: maxServerNamesPerIp},
	)
}

// A flow racing every exit fits its generation's count with its race's
// (FlowRaceByteCount), one FlowRaceExitByteCount an exit and its SYN retry's.
// Root cause: an exit counted 768 B and a tcp race's held 1,044-1,156, so a
// flow racing the ten exits of Android's window held about 1 KB more than was
// counted.
func TestMemoryBoundRacingFlowsFitTheirCount(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	assertMemoryBoundTakenFlowsFitTheirCount(t,
		memoryBoundTakenFlowShape{version: 4, protocol: IpProtocolTcp, flowsPerAddress: 1, racing: true},
		memoryBoundTakenFlowShape{version: 6, protocol: IpProtocolTcp, flowsPerAddress: 1, racing: true},
		memoryBoundTakenFlowShape{version: 6, protocol: IpProtocolUdp, flowsPerAddress: 1, racing: true},
	)
}
