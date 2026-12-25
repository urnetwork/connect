package extender

// The lag API's upload keystream (extender_lag_api_stream.go, M6) against
// crypto/cipher's CTR over crypto/aes. A browser sends upload stream k as
// AES-128-CTR keystream under the session's upload key, from the counter block
// of k then the block number, each a big-endian uint64, and the extender
// regenerates it: read by read with AES instructions, a chosen message at a
// time without. The counter steps at every 16-byte boundary. Its low half
// would wrap only past the greatest offset a uint64 holds, so the whole-block
// step of cipher.NewCTR and the 64-bit counter of WebCrypto never part; the
// tests go up to the last block before it.

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"io"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// byteCount bytes of the keystream of stream k from byte offset o on, by
// crypto/cipher: the counter is k*2^64 + o/16 as one 128-bit big-endian
// number, and the first o%16 bytes of its block are passed over.
func vettedLagKeystream(t *testing.T, uploadKey []byte, streamIndex uint64, offset uint64, byteCount int) []byte {
	t.Helper()
	block, err := aes.NewCipher(uploadKey)
	if err != nil {
		t.Fatal(err)
	}
	counter := new(big.Int).Lsh(new(big.Int).SetUint64(streamIndex), 64)
	counter.Add(counter, new(big.Int).SetUint64(offset/aes.BlockSize))
	iv := counter.FillBytes(make([]byte, aes.BlockSize))
	keystream := make([]byte, int(offset%aes.BlockSize)+byteCount)
	cipher.NewCTR(block, iv).XORKeyStream(keystream, keystream)
	return keystream[offset%aes.BlockSize:]
}

// The bytes from offset o to the end of a uint64's offsets, at most
// byteCount.
func vettedLagRemaining(offset uint64, byteCount int) int {
	if offset != 0 && math.MaxUint64-offset < uint64(byteCount) {
		return int(math.MaxUint64 - offset + 1)
	}
	return byteCount
}

// The counter block of stream k at offset o, run through crypto/cipher's CTR
// with the first o%16 bytes passed over, is the keystream at o. Against one
// stream run from offset 0: at every offset of its first blocks, at random
// offsets, and across the carries of the counter's two low bytes. Against the
// counter as one 128-bit number: across the carry of every byte of its low
// half, up to the last block an offset reaches, and at random offsets. For
// streams at the edges of a uint64 and at random.
func TestLagApiCounterBlockMatchesVettedCtr(t *testing.T) {
	parityRand := newVettedParityRand(t)
	productKeystream := func(block cipher.Block, streamIndex uint64, offset uint64, byteCount int) []byte {
		counterBlock := lagApiCounterBlock(streamIndex, offset)
		keystream := make([]byte, int(offset%aes.BlockSize)+byteCount)
		cipher.NewCTR(block, counterBlock[:]).XORKeyStream(keystream, keystream)
		return keystream[offset%aes.BlockSize:]
	}
	streamIndexes := []uint64{0, 1, lagApiMaxStreamCount - 1, 255, 256, math.MaxUint32, math.MaxUint32 + 1, 1 << 63, math.MaxUint64, parityRand.Uint64()}
	// the stream run from offset 0, past block 65536
	const streamedByteCount = 1<<20 + 256
	checkedCount := 0
	for _, streamIndex := range streamIndexes {
		uploadKey := parityRand.bytes(16)
		block, err := aes.NewCipher(uploadKey)
		if err != nil {
			t.Fatal(err)
		}
		streamed := vettedLagKeystream(t, uploadKey, streamIndex, 0, streamedByteCount)
		offsets := []uint64{}
		for offset := range uint64(64) {
			offsets = append(offsets, offset)
		}
		for _, blockNumber := range []uint64{1 << 8, 1 << 16} {
			for offset := 16*blockNumber - 33; offset <= 16*blockNumber+16; offset += 1 {
				offsets = append(offsets, offset)
			}
		}
		for range 64 {
			offsets = append(offsets, parityRand.Uint64N(streamedByteCount-64))
		}
		for _, offset := range offsets {
			byteCount := 1 + parityRand.IntN(48)
			if keystream := productKeystream(block, streamIndex, offset, byteCount); !bytes.Equal(keystream, streamed[offset:offset+uint64(byteCount)]) {
				t.Fatalf("stream %d at %d: %x, the stream from 0 has %x", streamIndex, offset, keystream, streamed[offset:offset+uint64(byteCount)])
			}
			checkedCount += 1
		}

		offsets = offsets[:0]
		// the carry into each byte of the low half, and the last block
		for byteIndex := 1; byteIndex < 8; byteIndex += 1 {
			blockNumber := uint64(1) << (8 * byteIndex)
			if math.MaxUint64/16 < blockNumber {
				break
			}
			for offset := 16*blockNumber - 33; offset <= 16*blockNumber+16; offset += 1 {
				offsets = append(offsets, offset)
			}
		}
		for offset := uint64(math.MaxUint64) - 48; offset != 0; offset += 1 {
			offsets = append(offsets, offset)
		}
		for range 256 {
			offsets = append(offsets, parityRand.Uint64())
		}
		for _, offset := range offsets {
			byteCount := vettedLagRemaining(offset, 1+parityRand.IntN(48))
			if keystream, expected := productKeystream(block, streamIndex, offset, byteCount), vettedLagKeystream(t, uploadKey, streamIndex, offset, byteCount); !bytes.Equal(keystream, expected) {
				t.Fatalf("stream %d at %d: %x, crypto/cipher has %x", streamIndex, offset, keystream, expected)
			}
			checkedCount += 1
		}
	}
	t.Logf("%d offsets checked", checkedCount)
}

// A message that arrives in reads of the sizes readSize draws, then ends.
type vettedLagReader struct {
	message  []byte
	readSize func() int
}

func (self *vettedLagReader) Read(buffer []byte) (int, error) {
	if len(self.message) == 0 {
		return 0, io.EOF
	}
	n := copy(buffer[:min(self.readSize(), len(buffer))], self.message)
	self.message = self.message[n:]
	return n, nil
}

// An upload stream's verifier, exact and sampled with every message chosen,
// takes in the keystream crypto/cipher makes for its stream and refuses any
// other: one with a bit changed anywhere, another stream's, another key's, its
// own from a byte or a block further on, or its own restarted at each message.
// Messages are 65536 bytes, the last possibly shorter, and arrive in reads of
// random sizes, so reads start at every offset inside a block; some streams run
// past 1 MiB, across the carries of the counter's two low bytes, and sampled
// streams go on from an offset they are given, up to the end of a uint64's
// offsets, as a stream that had already carried that much.
func TestLagApiUploadVerifierMatchesVettedCtr(t *testing.T) {
	parityRand := newVettedParityRand(t)
	upload := func(exact bool, streamIndex int, uploadKey [16]byte, startOffset uint64, messages [][]byte, readSizes func() func() int) (lagApiPhaseEnd, uint64) {
		api := &extenderLagApi{budget: newLagApiBudget(0)}
		phase := newLagApiPhase(api, context.Background(), lagApiDirectionUpload,
			time.Hour, lagApiInterval, lagApiMaxStreamCount, 1<<40, time.Hour, func() {})
		defer phase.finish(lagApiPhaseEndClosed)
		phase.openStream(streamIndex)
		startTime := time.Now()
		phase.window(startTime)
		stream, err := newLagApiUploadStream(phase, uploadKey, streamIndex, exact, func() bool {
			return true
		})
		if err != nil {
			t.Fatal(err)
		}
		// without AES instructions, what the verifier keeps of a stream's
		// earlier messages is how many bytes they carried
		stream.offset = startOffset
		now := testLagStepClock(startTime, time.Microsecond)
		for _, message := range messages {
			if err := stream.readMessage(websocket.BinaryMessage, &vettedLagReader{message: message, readSize: readSizes()}, now); err != nil {
				t.Fatal(err)
			}
		}
		_, _, end := phase.state()
		return end, phase.consumed()
	}
	split := func(keystream []byte) [][]byte {
		messages := [][]byte{}
		for 0 < len(keystream) {
			n := min(lagApiBufferByteCount, len(keystream))
			messages = append(messages, keystream[:n])
			keystream = keystream[n:]
		}
		return messages
	}
	acceptedCount, refusedCount := 0, 0
	for trial := range 90 {
		exact := trial%2 == 0
		var uploadKey [16]byte
		copy(uploadKey[:], parityRand.bytes(16))
		streamIndex := parityRand.IntN(lagApiMaxStreamCount)
		messageCount := 1 + parityRand.IntN(4)
		if trial%10 < 2 {
			// past 1 MiB, block 65536
			messageCount = 20
		}
		startOffset := uint64(0)
		if !exact {
			switch parityRand.IntN(4) {
			case 1:
				// the carry into a byte of the counter's low half
				startOffset = uint64(16)<<(8*(2+parityRand.IntN(6))) - lagApiBufferByteCount*uint64(1+parityRand.IntN(min(messageCount, 16)))
			case 2:
				// the last messages a uint64's offsets hold
				startOffset = -(lagApiBufferByteCount * uint64(messageCount))
			case 3:
				startOffset = lagApiBufferByteCount * parityRand.Uint64N(math.MaxUint64/lagApiBufferByteCount-uint64(messageCount))
			}
		}
		byteCount := lagApiBufferByteCount * messageCount
		if parityRand.IntN(2) == 0 {
			byteCount -= 1 + parityRand.IntN(lagApiBufferByteCount-1)
		}
		// the sizes of the reads of one message
		readSizes := func() func() int {
			return func() int {
				return lagApiBufferByteCount
			}
		}
		switch trial % 3 {
		case 0:
			// 17 bytes each at first, so reads start at every offset inside a
			// block, then small and large across the ends of blocks
			readSizes = func() func() int {
				readCount := 0
				return func() int {
					readCount += 1
					if readCount <= aes.BlockSize {
						return 17
					}
					if parityRand.IntN(2) == 0 {
						return 1 + parityRand.IntN(33)
					}
					return 1 + parityRand.IntN(4096)
				}
			}
		case 1:
			readSizes = func() func() int {
				return func() int {
					return []int{1, 7, 15, 16, 17, 1000, 4095, 16384, 16385, lagApiBufferByteCount}[parityRand.IntN(10)]
				}
			}
		}

		keystream := vettedLagKeystream(t, uploadKey[:], uint64(streamIndex), startOffset, byteCount)
		if end, consumed := upload(exact, streamIndex, uploadKey, startOffset, split(keystream), readSizes); end != lagApiPhaseRunning || consumed != uint64(byteCount) {
			t.Fatalf("exact %t, stream %d from %d, %d bytes: the keystream ended %d with %d taken in", exact, streamIndex, startOffset, byteCount, end, consumed)
		}
		acceptedCount += 1

		otherKey := uploadKey
		otherKey[parityRand.IntN(16)] ^= byte(1 + parityRand.IntN(255))
		type other struct {
			name      string
			keystream []byte
		}
		others := []other{
			{"a bit changed", parityRand.flipBit(keystream)},
			{"another stream", vettedLagKeystream(t, uploadKey[:], uint64((streamIndex+1+parityRand.IntN(lagApiMaxStreamCount-1))%lagApiMaxStreamCount), startOffset, byteCount)},
			{"another key", vettedLagKeystream(t, otherKey[:], uint64(streamIndex), startOffset, byteCount)},
		}
		// further on, where the offsets reach
		if uint64(byteCount)+15 <= math.MaxUint64-startOffset {
			others = append(others,
				other{"a byte on", vettedLagKeystream(t, uploadKey[:], uint64(streamIndex), startOffset+1, byteCount)},
				other{"a block on", vettedLagKeystream(t, uploadKey[:], uint64(streamIndex), startOffset+16, byteCount)},
			)
		}
		if 1 < messageCount {
			restarted := []byte{}
			for _, message := range split(keystream) {
				restarted = append(restarted, keystream[:len(message)]...)
			}
			others = append(others, other{"restarted at each message", restarted})
		}
		for _, refused := range others {
			if end, _ := upload(exact, streamIndex, uploadKey, startOffset, split(refused.keystream), readSizes); end != lagApiPhaseEndMismatch {
				t.Fatalf("exact %t, stream %d from %d, %d bytes: %s ended %d", exact, streamIndex, startOffset, byteCount, refused.name, end)
			}
			refusedCount += 1
		}
	}
	t.Logf("%d streams taken in, %d refused", acceptedCount, refusedCount)
}
