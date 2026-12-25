package connect

// The stream fast path (stream_fast_path.go) against crypto/cipher's
// AES-256-GCM and golang.org/x/crypto/hkdf composed here from its wire format,
// and its replay window against the set of every counter accepted so far and
// pion's dtls replay detector.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/pion/transport/v5/replaydetector"
)

// The largest inner packet, and the replay window, of the wire format.
const (
	vettedFastPathMaxInnerByteCount = 1380
	vettedFastPathWindowBitCount    = 1024
)

// What a replay window must remember: every counter it accepted. A counter is
// new when it is not zero, is fewer than 1024 below the largest accepted, and
// was not accepted before.
type vettedReplayModel struct {
	maxCounter uint64
	accepted   map[uint64]bool
}

func (self *vettedReplayModel) canAccept(counter uint64) bool {
	if counter == 0 {
		return false
	}
	if counter <= self.maxCounter && vettedFastPathWindowBitCount <= self.maxCounter-counter {
		return false
	}
	return !self.accepted[counter]
}

func (self *vettedReplayModel) accept(counter uint64) {
	self.accepted[counter] = true
	self.maxCounter = max(self.maxCounter, counter)
}

func TestStreamFastPathReplayWindowMatchesTheModelAndPion(t *testing.T) {
	parityRand := newVettedParityRand(t)
	distances := []uint64{0, 1, 2, 3, 62, 63, 64, 65, 127, 128, 129, 511, 512, 513, 959, 960, 961, 1022, 1023, 1024, 1025, 1088, 2047, 2048, 4096}
	// the last starts reach the largest counter, which does not wrap
	for _, startCounter := range []uint64{1, 2, 64, 1023, 1024, 1025, 1 << 32, math.MaxUint64 - 100_000, math.MaxUint64 - 3000, math.MaxUint64 - 10, math.MaxUint64} {
		for range 12 {
			window := &streamFastPathReplayWindow{}
			model := &vettedReplayModel{accepted: map[uint64]bool{}}
			detector := replaydetector.New(vettedFastPathWindowBitCount, math.MaxUint64)
			check := func(counter uint64) bool {
				t.Helper()
				before := *window
				got := window.canAccept(counter)
				if *window != before {
					t.Fatalf("checking counter %d changed the window", counter)
				}
				if want := model.canAccept(counter); got != want {
					t.Fatalf("counter %d at maximum %d: can accept %t, the model says %t", counter, model.maxCounter, got, want)
				}
				// pion's sequence numbers start at zero, ours at one
				if counter != 0 {
					if _, want := detector.Check(counter); got != want {
						t.Fatalf("counter %d at maximum %d: can accept %t, pion says %t", counter, model.maxCounter, got, want)
					}
				}
				return got
			}
			acceptCounter := func(counter uint64) {
				t.Helper()
				want := check(counter)
				if got := window.accept(counter); got != want {
					t.Fatalf("counter %d at maximum %d: accepted %t, the model says %t", counter, model.maxCounter, got, want)
				}
				if want {
					model.accept(counter)
					accept, _ := detector.Check(counter)
					accept()
				}
				if window.maxCounter != model.maxCounter {
					t.Fatalf("maximum %d, the model's %d", window.maxCounter, model.maxCounter)
				}
			}
			check(0)
			acceptCounter(0)
			acceptCounter(startCounter)
			for range 1200 {
				distance := distances[parityRand.IntN(len(distances))]
				switch parityRand.IntN(4) {
				case 0:
					distance = parityRand.Uint64N(1200)
				case 1:
					// mostly a little reordering
					distance = parityRand.Uint64N(8)
				}
				counter := model.maxCounter
				if parityRand.IntN(2) == 0 {
					counter += min(distance, math.MaxUint64-counter)
				} else {
					counter -= min(distance, counter)
				}
				if parityRand.IntN(400) == 0 {
					counter = parityRand.Uint64()
					if model.maxCounter < counter && startCounter < 1<<33 {
						// not past the counters still to come
						counter = model.maxCounter + parityRand.Uint64N(1<<20)
					}
				}
				if parityRand.IntN(6) == 0 {
					check(counter)
				} else {
					acceptCounter(counter)
				}
			}
			// the whole window, its edges and a little past both
			for distance := range uint64(vettedFastPathWindowBitCount + 130) {
				check(model.maxCounter - min(distance, model.maxCounter))
				check(model.maxCounter + min(distance, math.MaxUint64-model.maxCounter))
			}
		}
	}
}

func TestStreamFastPathKeyMatchesVettedHkdf(t *testing.T) {
	parityRand := newVettedParityRand(t)
	for range 400 {
		context := streamFastPathKeyContext{
			StreamId:      parityRand.id(),
			GenerationId:  parityRand.id(),
			ContractId:    parityRand.id(),
			SourceId:      parityRand.id(),
			DestinationId: parityRand.id(),
			Layer:         streamFastPathKeyLayer(parityRand.IntN(256)),
			Direction:     streamFastPathKeyDirection(parityRand.IntN(256)),
		}
		info := slices.Concat(
			[]byte("urnetwork-stream-fast-path-v1"),
			[]byte{byte(context.Layer), byte(context.Direction)},
			context.StreamId[:], context.GenerationId[:], context.ContractId[:], context.SourceId[:], context.DestinationId[:],
		)
		for _, byteCount := range []int{0, 1, 31, 32, 33, 48, 64, 200} {
			exporter := parityRand.bytes(byteCount)
			key, err := deriveStreamFastPathKey(exporter, context)
			if byteCount < 32 {
				if err == nil {
					t.Fatalf("a %d-byte exporter derives a key", byteCount)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if want := vettedHkdfSha256(t, exporter, context.GenerationId[:], string(info), 32); !bytes.Equal(key[:], want) {
				t.Fatalf("exporter %x context %+v: key %x, want %x", exporter, context, key, want)
			}
		}
	}
	// the values the two sides agree on
	if streamFastPathKeyLayerEndpoint != 1 || streamFastPathKeyLayerHop != 2 ||
		streamFastPathKeyDirectionSourceToDestination != 1 || streamFastPathKeyDirectionDestinationToSource != 2 {
		t.Fatal("a key context value changed on the wire")
	}
}

func TestStreamFastPathAeadMatchesPublishedVectors(t *testing.T) {
	for _, vector := range vettedAes256GcmVectors {
		if sealed := vettedAes256Gcm(t, vettedHex(t, vector.key)).Seal(nil, vettedHex(t, vector.nonce), vettedHex(t, vector.plaintext), vettedHex(t, vector.additionalData)); !bytes.Equal(sealed, vettedHex(t, vector.sealed)) {
			t.Fatalf("crypto/cipher seals the vector to %x, want %s", sealed, vector.sealed)
		}
		aead, err := newStreamFastPathAead(vettedHex(t, vector.key))
		if err != nil {
			t.Fatal(err)
		}
		sealed := aead.Seal(nil, vettedHex(t, vector.nonce), vettedHex(t, vector.plaintext), vettedHex(t, vector.additionalData))
		if !bytes.Equal(sealed, vettedHex(t, vector.sealed)) {
			t.Fatalf("the published vector seals to %x, want %s", sealed, vector.sealed)
		}
	}
	for byteCount := range 70 {
		if _, err := newStreamFastPathAead(make([]byte, byteCount)); (err == nil) != (byteCount == 32) {
			t.Fatalf("a %d-byte key: %v", byteCount, err)
		}
	}
}

// The end-to-end envelope: the counter in clear, also the nonce's low 8 bytes,
// and the stream id and counter as additional data.
func vettedFastPathEndpointSeal(t testing.TB, key []byte, streamId Id, counter uint64, innerPacket []byte) []byte {
	t.Helper()
	header := binary.BigEndian.AppendUint64(nil, counter)
	nonce := slices.Concat(make([]byte, 4), header)
	return vettedAes256Gcm(t, key).Seal(header, nonce, innerPacket, slices.Concat(streamId[:], header))
}

// The hop envelope: "URF", version 1, the receiver index and the counter in
// clear; the nonce is the index and counter, the header additional data.
func vettedFastPathHopSeal(t testing.TB, key []byte, receiverIndex uint32, counter uint64, payload []byte) []byte {
	t.Helper()
	header := binary.BigEndian.AppendUint32([]byte{'U', 'R', 'F', 1}, receiverIndex)
	header = binary.BigEndian.AppendUint64(header, counter)
	return vettedAes256Gcm(t, key).Seal(slices.Clone(header), header[4:], payload, header)
}

func vettedFastPathEndpointOpen(t testing.TB, key []byte, streamId Id, packet []byte) (counter uint64, innerPacket []byte, ok bool) {
	t.Helper()
	if len(packet) < 8+16 || 8+vettedFastPathMaxInnerByteCount+16 < len(packet) {
		return 0, nil, false
	}
	nonce := slices.Concat(make([]byte, 4), packet[:8])
	innerPacket, err := vettedAes256Gcm(t, key).Open(nil, nonce, packet[8:], slices.Concat(streamId[:], packet[:8]))
	return binary.BigEndian.Uint64(packet), innerPacket, err == nil
}

func vettedFastPathHopOpen(t testing.TB, key []byte, receiverIndex uint32, packet []byte) (counter uint64, payload []byte, ok bool) {
	t.Helper()
	// the payload is a whole endpoint envelope
	if len(packet) < 16+8+16+16 || 16+8+vettedFastPathMaxInnerByteCount+16+16 < len(packet) ||
		!bytes.Equal(packet[:4], []byte{'U', 'R', 'F', 1}) || binary.BigEndian.Uint32(packet[4:8]) != receiverIndex {
		return 0, nil, false
	}
	payload, err := vettedAes256Gcm(t, key).Open(nil, packet[4:16], packet[16:], packet[:16])
	return binary.BigEndian.Uint64(packet[8:16]), payload, err == nil
}

// Both envelopes seal byte for byte as the reference does, at every size and up
// to the last counter, and nothing is sealed past it.
func TestStreamFastPathSealMatchesVettedGcm(t *testing.T) {
	parityRand := newVettedParityRand(t)
	for range 100 {
		endpointKey, hopKey := parityRand.bytes(32), parityRand.bytes(32)
		streamId := parityRand.id()
		receiverIndex := max(1, parityRand.Uint32())
		for _, sendCounter := range []uint64{0, 1, 254, math.MaxUint32 - 1, math.MaxUint32, parityRand.Uint64N(1 << 62), math.MaxUint64 - 2, math.MaxUint64 - 1, math.MaxUint64} {
			endpointCipher, err := newStreamFastPathEndpointCipher(streamId, endpointKey)
			if err != nil {
				t.Fatal(err)
			}
			hopCipher, err := newStreamFastPathHopCipher(receiverIndex, hopKey)
			if err != nil {
				t.Fatal(err)
			}
			endpointCipher.sendCounter = sendCounter
			hopCipher.sendCounter = sendCounter
			innerPacket := parityRand.bytes([]int{0, 1, 20, vettedFastPathMaxInnerByteCount, vettedFastPathMaxInnerByteCount + 1, parityRand.IntN(vettedFastPathMaxInnerByteCount)}[parityRand.IntN(6)])

			sealed, err := endpointCipher.seal(innerPacket)
			if vettedFastPathMaxInnerByteCount < len(innerPacket) || sendCounter == math.MaxUint64 {
				if err == nil || endpointCipher.sendCounter != sendCounter {
					t.Fatalf("%d bytes at counter %d: sealed, or the counter moved to %d", len(innerPacket), sendCounter, endpointCipher.sendCounter)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			want := vettedFastPathEndpointSeal(t, endpointKey, streamId, sendCounter+1, innerPacket)
			if !bytes.Equal(sealed, want) {
				t.Fatalf("key %x stream %x counter %d: endpoint envelope %x, want %x", endpointKey, streamId, sendCounter+1, sealed, want)
			}
			wirePacket, err := hopCipher.seal(sealed)
			if err != nil {
				t.Fatal(err)
			}
			want = vettedFastPathHopSeal(t, hopKey, receiverIndex, sendCounter+1, sealed)
			if !bytes.Equal(wirePacket, want) {
				t.Fatalf("key %x index %d counter %d: hop envelope %x, want %x", hopKey, receiverIndex, sendCounter+1, wirePacket, want)
			}
			MessagePoolReturn(sealed)
			MessagePoolReturn(wirePacket)
		}
		hopCipher, err := newStreamFastPathHopCipher(receiverIndex, hopKey)
		if err != nil {
			t.Fatal(err)
		}
		hopCipher.sendCounter = math.MaxUint64
		if _, err := hopCipher.seal(make([]byte, 100)); !errors.Is(err, errStreamFastPathCounter) {
			t.Fatalf("a hop seals past its last counter: %v", err)
		}
	}
	if _, err := newStreamFastPathHopCipher(0, make([]byte, 32)); err == nil {
		t.Fatal("a zero receiver index has a cipher")
	}
}

// Packets the reference seals, in and out of order, repeated and changed, open
// exactly when the reference opens them and the model has not seen them.
func TestStreamFastPathOpenMatchesVettedGcmAndTheModel(t *testing.T) {
	parityRand := newVettedParityRand(t)
	acceptCount, refuseCount := 0, 0
	for _, startCounter := range []uint64{1, 5000, math.MaxUint64 - 2000, math.MaxUint64 - 10} {
		endpointKey, hopKey := parityRand.bytes(32), parityRand.bytes(32)
		streamId := parityRand.id()
		receiverIndex := max(1, parityRand.Uint32())
		endpointCipher, err := newStreamFastPathEndpointCipher(streamId, endpointKey)
		if err != nil {
			t.Fatal(err)
		}
		hopCipher, err := newStreamFastPathHopCipher(receiverIndex, hopKey)
		if err != nil {
			t.Fatal(err)
		}
		endpointModel := &vettedReplayModel{accepted: map[uint64]bool{}}
		hopModel := &vettedReplayModel{accepted: map[uint64]bool{}}
		highCounter := startCounter
		var wantPacketCount uint64
		var wantByteCount ByteCount
		for range 2000 {
			highCounter += min(parityRand.Uint64N(4), math.MaxUint64-highCounter)
			counter := highCounter - min(parityRand.Uint64N([]uint64{1, 8, 1100}[parityRand.IntN(3)]), highCounter)
			innerPacket := parityRand.bytes(parityRand.IntN(200))
			if parityRand.IntN(50) == 0 {
				innerPacket = parityRand.bytes(vettedFastPathMaxInnerByteCount + parityRand.IntN(2))
			}

			change := func(packet []byte, counterOffset int) []byte {
				switch parityRand.IntN(12) {
				case 0:
					return parityRand.flipBit(packet)
				case 1:
					return packet[:parityRand.IntN(len(packet)+1)]
				case 2:
					// a later counter, which must not move the window
					changed := slices.Clone(packet)
					binary.BigEndian.PutUint64(changed[counterOffset:], math.MaxUint64)
					return changed
				case 3:
					return append(slices.Clone(packet), byte(parityRand.Uint32()))
				}
				return packet
			}

			endpointPacket := change(vettedFastPathEndpointSeal(t, endpointKey, streamId, counter, innerPacket), 0)
			wantCounter, wantInnerPacket, authentic := vettedFastPathEndpointOpen(t, endpointKey, streamId, endpointPacket)
			want := authentic && endpointModel.canAccept(wantCounter)
			before := endpointCipher.replayWindow
			opened, err := endpointCipher.open(slices.Clone(endpointPacket))
			if (err == nil) != want || want && !bytes.Equal(opened, wantInnerPacket) {
				t.Fatalf("endpoint envelope %x: opened to %x, %v; the reference %t to %x", endpointPacket, opened, err, want, wantInnerPacket)
			}
			if want {
				acceptCount += 1
				endpointModel.accept(wantCounter)
			} else {
				refuseCount += 1
				if endpointCipher.replayWindow != before {
					t.Fatal("a refused envelope moved the replay window")
				}
			}

			// the hop carries any payload the size of an envelope
			payload := parityRand.bytes(8 + len(innerPacket) + 16)
			hopPacket := change(vettedFastPathHopSeal(t, hopKey, receiverIndex, counter, payload), 8)
			wantCounter, wantPayload, authentic := vettedFastPathHopOpen(t, hopKey, receiverIndex, hopPacket)
			want = authentic && hopModel.canAccept(wantCounter)
			before = hopCipher.replayWindow
			opened, err = hopCipher.open(slices.Clone(hopPacket))
			if (err == nil) != want || want && !bytes.Equal(opened, wantPayload) {
				t.Fatalf("hop envelope %x: opened to %x, %v; the reference %t to %x", hopPacket, opened, err, want, wantPayload)
			}
			if want {
				acceptCount += 1
				hopModel.accept(wantCounter)
				wantPacketCount += 1
				wantByteCount += ByteCount(len(wantPayload) - 8 - 16)
			} else {
				refuseCount += 1
				if hopCipher.replayWindow != before {
					t.Fatal("a refused envelope moved the replay window")
				}
			}
		}
		if packetCount, byteCount := hopCipher.receivedCounts(); packetCount != wantPacketCount || byteCount != wantByteCount {
			t.Fatalf("counted %d packets of %d bytes, want %d of %d", packetCount, byteCount, wantPacketCount, wantByteCount)
		}
	}
	if acceptCount < 2000 || refuseCount < 2000 {
		t.Fatalf("%d accepted and %d refused do not exercise both", acceptCount, refuseCount)
	}
}
