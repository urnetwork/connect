package connect

import (
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A tcp keepalive is an empty segment one sequence number behind the source's
// next. The nat applied it as an acknowledgement and returned nothing, so an
// app or a system with keepalives on closed every connection that was only
// idle once its probes ran out (RFC 9293 3.10.7.4 and 3.8.4). Each must be
// answered at once with what the nat has of the source and sends next.
//
// The empty segments a source sends without asking get no answer: the
// acknowledgement of returned data, and one that its upload has passed. The
// source would read the duplicates as loss.
func TestNatAnswersTcpKeepAlives(t *testing.T) {
	for _, test := range []struct {
		name string
		// the segment's sequence number, less the source's next
		seqOffset   int
		answerCount int
	}{
		{name: "keepalive", seqOffset: -1, answerCount: 1},
		{name: "acknowledgement", seqOffset: 0, answerCount: 0},
		{name: "acknowledgement the upload passed", seqOffset: -3, answerCount: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source := newNatScriptedTcpSource(t, t.Context(), nil)
				defer source.nat.Close()
				var stateLock sync.Mutex
				var returned []*IpPath
				source.nat.AddReceivePacketCallback(func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
					path, err := ParseIpPath(packet)
					if err != nil {
						t.Error(err)
						return
					}
					stateLock.Lock()
					defer stateLock.Unlock()
					returned = append(returned, path)
				})
				takeReturned := func() []*IpPath {
					synctest.Wait()
					stateLock.Lock()
					defer stateLock.Unlock()
					paths := returned
					returned = nil
					return paths
				}

				flow := source.open(net.IPv4(198, 51, 100, 1), 41001)
				defer flow.origin.Close()
				go func() {
					buffer := make([]byte, 64)
					for {
						if _, err := flow.origin.Read(buffer); err != nil {
							return
						}
					}
				}()
				// the source's first byte is 101; it sends four, and the
				// nat's own acknowledgement of them is not the answer
				const next = uint32(105)
				source.send(flow.packet(tcpFlagAck|tcpFlagPsh, next-4, source.receiveNext(flow), []byte("data")))
				time.Sleep(5 * time.Second)
				takeReturned()

				for i := range 3 {
					if !source.send(flow.packet(tcpFlagAck, uint32(int(next)+test.seqOffset), source.receiveNext(flow), nil)) {
						t.Fatalf("the nat refused segment %d", i)
					}
					// at once: time stands still in takeReturned
					paths := takeReturned()
					if len(paths) != test.answerCount {
						t.Fatalf("segment %d: %d packets returned, want %d", i, len(paths), test.answerCount)
					}
					for _, path := range paths {
						if !path.Ack || path.Syn || path.Fin || path.Rst || path.TcpPayloadByteCount != 0 ||
							path.AckSequenceNumber != next || path.SequenceNumber != source.receiveNext(flow) {
							t.Errorf("segment %d: answered seq %d ack %d with %d bytes, want an acknowledgement of seq %d ack %d",
								i, path.SequenceNumber, path.AckSequenceNumber, path.TcpPayloadByteCount, source.receiveNext(flow), next)
						}
					}
					time.Sleep(10 * time.Second)
					if late := takeReturned(); len(late) != 0 {
						t.Fatalf("segment %d: %d more packets returned later", i, len(late))
					}
				}
			})
		})
	}
}

// A source's last segment can be a single byte. The acknowledgements it sent
// before that segment then end one sequence number behind it, as a keepalive
// does, and they can arrive after it: they travel apart from data. The nat
// answered each of them, and three duplicates read to the source as loss: it
// retransmitted at once and slowed down. The nat's one acknowledgement of the
// segment is all that such a source gets. The connection's keepalives are
// still answered once it is idle.
func TestNatLeavesLateAcknowledgementsUnansweredAfterOneByte(t *testing.T) {
	testNatLeavesLateAcknowledgementsUnanswered(t, tcpFlagAck|tcpFlagPsh, []byte("d"))
}

// The same for a source that closes its direction: a bare FIN takes one
// sequence number too, and the connection stays open for what it downloads.
func TestNatLeavesLateAcknowledgementsUnansweredAfterFin(t *testing.T) {
	testNatLeavesLateAcknowledgementsUnanswered(t, tcpFlagAck|tcpFlagFin, nil)
}

// lastFlags and lastPayload make the source's last segment, of one sequence
// number.
func testNatLeavesLateAcknowledgementsUnanswered(t *testing.T, lastFlags byte, lastPayload []byte) {
	synctest.Test(t, func(t *testing.T) {
		source := newNatScriptedTcpSource(t, t.Context(), nil)
		source.newPipe = newHalfClosePipe
		defer source.nat.Close()
		var stateLock sync.Mutex
		var returned []uint32
		source.nat.AddReceivePacketCallback(func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
			path, err := ParseIpPath(packet)
			if err != nil {
				t.Error(err)
				return
			}
			stateLock.Lock()
			defer stateLock.Unlock()
			returned = append(returned, path.AckSequenceNumber)
		})
		// the acknowledgement of each packet returned since the last call
		takeReturned := func() []uint32 {
			synctest.Wait()
			stateLock.Lock()
			defer stateLock.Unlock()
			acks := returned
			returned = nil
			return acks
		}

		flow := source.open(net.IPv4(198, 51, 100, 1), 41001)
		defer flow.origin.Close()
		go func() {
			buffer := make([]byte, 64)
			for {
				if _, err := flow.origin.Read(buffer); err != nil {
					return
				}
			}
		}()
		send := func(flags byte, seq uint32, payload []byte) {
			if !source.send(flow.packet(flags, seq, source.receiveNext(flow), payload)) {
				t.Fatalf("the nat refused the segment at %d", seq)
			}
		}

		takeReturned()
		// the source's first sequence number is 101
		const next = uint32(102)
		send(lastFlags, next-1, lastPayload)
		// the nat has the segment before any late acknowledgement
		synctest.Wait()
		for range 8 {
			send(tcpFlagAck, next-1, nil)
		}
		time.Sleep(100 * time.Millisecond)
		for range 8 {
			send(tcpFlagAck, next-1, nil)
		}
		if acks := takeReturned(); !slices.Equal(acks, []uint32{next}) {
			t.Errorf("the nat acknowledged %v, want %d once", acks, next)
		}

		for i := range 3 {
			time.Sleep(time.Second)
			send(tcpFlagAck, next-1, nil)
			if acks := takeReturned(); !slices.Equal(acks, []uint32{next}) {
				t.Errorf("keepalive %d was answered with %v, want %d once", i, acks, next)
			}
		}
	})
}
