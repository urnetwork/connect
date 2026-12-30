// Pacing work over a service's 24 KiB sample ring runs on each send
// sequence's own goroutine, once per acknowledgement and per window
// measurement. A copy of the ring in a frame reserves that much stack on
// every call, taken or not, so each acknowledged sequence held a 64 KiB
// stack. These tests run the work in a child process under a stack ceiling:
// a frame that copies the ring overflows it, and the runtime kills the child.
package connect

import (
	"context"
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Names the one test a child process runs; unset in the parent.
const windowPacingStackChildEnv = "CONNECT_WINDOW_PACING_STACK_CHILD"

// The ring work alone, from a fresh goroutine. The fixed frames need under
// 8 KiB; a ring copy needs 32 KiB.
const windowPacingRingWorkStackBound = 16 * 1024

// A whole client acknowledging one sequence. Every goroutine of the client
// stays within it once no pacing frame copies the ring; a ring copy pushes
// the acknowledged sequence to 64 KiB.
const sendSequenceAckStackBound = 32 * 1024

// Runs the named test alone in a fresh process and fails with its output when
// the child fails, including when the runtime kills it for overflowing the
// ceiling. Adaptive initial stacks are off, so every goroutine starts at the
// minimum and grows only by the frames it calls.
func runWindowPacingStackChild(t *testing.T, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+name+"$", "-test.count=1", "-test.v")
	godebug := "adaptivestackstart=0"
	if inherited := os.Getenv("GODEBUG"); inherited != "" {
		godebug = inherited + "," + godebug
	}
	command.Env = append(os.Environ(), windowPacingStackChildEnv+"="+name, "GODEBUG="+godebug)
	output, err := command.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "--- PASS: "+name) {
		text := string(output)
		if 8*1024 < len(text) {
			text = text[:8*1024]
		}
		t.Fatalf("child %s: %v\n%s", name, err, text)
	}
}

// The ring rebucket and the epoch byte count must fit a small stack. On a
// stack ceiling of 16 KiB the 24 KiB ring copy overflowed every time.
func TestWindowPacingRingWorkFitsSmallStack(t *testing.T) {
	if os.Getenv(windowPacingStackChildEnv) != t.Name() {
		runWindowPacingStackChild(t, t.Name())
		return
	}
	start := time.Unix(1700000000, 0)
	// Built before the ceiling: the service itself lives on the heap.
	service := &windowPacingService{}
	service.observeRoundTrip(620*time.Millisecond, 0, start)
	for i := range 32 {
		service.observe(1000, start.Add(time.Duration(i)*5*time.Millisecond))
	}
	now := start.Add(160 * time.Millisecond)
	type ringWork struct {
		interval time.Duration
		retained ByteCount
		bytes    ByteCount
	}
	results := make(chan ringWork, 1)
	previous := debug.SetMaxStack(windowPacingRingWorkStackBound)
	go func() {
		service.stateLock.Lock()
		defer service.stateLock.Unlock()
		// Doubling the round trip doubles the bucket width: a rebucket.
		service.observeRoundTripWithLock(1240*time.Millisecond, 0, now, true)
		retained := ByteCount(0)
		for i := range service.samples {
			retained += service.samples[i].bytes
		}
		results <- ringWork{
			interval: service.bucketInterval,
			retained: retained,
			bytes:    service.serviceByteCountAfterWithLock(start),
		}
	}()
	result := <-results
	debug.SetMaxStack(previous)
	if result.interval != 20*time.Millisecond || result.retained != 32000 {
		t.Fatalf("rebucket did not run: interval=%s retained=%d, want 20ms/32000", result.interval, result.retained)
	}
	if result.bytes != kib(4) {
		t.Fatalf("epoch byte count=%d, want %d", result.bytes, kib(4))
	}
}

// A sequence acknowledged many times, with production client settings, keeps
// every client stack within 32 KiB. Its run loop sizes the window from the
// pacing service after each ack; that measurement copied the ring and
// overflowed this ceiling on the sequence's own goroutine.
func TestSendSequenceStackAfterAcksStaysBounded(t *testing.T) {
	if os.Getenv(windowPacingStackChildEnv) != t.Name() {
		runWindowPacingStackChild(t, t.Name())
		return
	}
	assertMessagePoolOwnership(t)
	previous := debug.SetMaxStack(sendSequenceAckStackBound)
	defer debug.SetMaxStack(previous)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		destination := NewId()
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		route := make(Route, 8)
		defer func() {
			cancel()
			client.CloseAndWait(context.Background())
			for len(route) > 0 {
				MessagePoolReturn(<-route)
			}
		}()
		client.ContractManager().AddNoContractPeer(destination)
		client.RouteManager().UpdateTransport(&h1SendClientTransportForGroupTest{sendClientTransport: NewSendClientTransport(DestinationId(destination))}, []Route{route})
		const ackCount = 64
		for i := range ackCount {
			frame := &protocol.Frame{MessageType: protocol.MessageType_TransferExchangeSignals, MessageBytes: MessagePoolGet(1000)}
			if !client.SendWithTimeout(frame, destination, func(error) {}, time.Second) {
				MessagePoolReturn(frame.MessageBytes)
				t.Fatalf("pack %d not admitted", i)
			}
			wire := <-route
			pack := decodeSendPackLifecycleWirePack(t, wire)
			MessagePoolReturn(wire)
			// Round trip, receiver delay and compression vary per ack.
			time.Sleep(time.Duration(40+i%5*30) * time.Millisecond)
			delay := uint32(2000 + i%3*1000)
			compression := uint32((60 + i%7*25) * 1000)
			capacity := uint64(2 * 1024 * 1024)
			ack := &protocol.Ack{
				MessageId:                pack.MessageId,
				SequenceId:               pack.SequenceId,
				Tag:                      pack.Tag,
				ReceiverAckDelayMicros:   &delay,
				AckCompressTimeoutMicros: &compression,
				ReceiveWindowByteCount:   &capacity,
			}
			if !client.sendBuffer.Ack(destination, ack, time.Second) {
				t.Fatalf("ack %d not admitted", i)
			}
			synctest.Wait()
		}
		var sequence *SendSequence
		hasService := false
		func() {
			client.sendBuffer.mutex.Lock()
			defer client.sendBuffer.mutex.Unlock()
			sequence = client.sendBuffer.sendSequences[sendSequenceId{Destination: destination}]
			hasService = sequence != nil && sequence.windowPacer.service != nil
		}()
		if !hasService {
			t.Fatal("production settings gave the sequence no pacing service")
		}
		if estimate := sequence.rttWindow.Estimate(); estimate.SampleCount == 0 {
			t.Fatalf("the sequence processed no acks: %+v", estimate)
		}
	})
}

// A service from the production constructor with a full ring of samples.
func newRingFilledWindowPacingService() (*windowPacingService, time.Time) {
	service := newWindowPacingService(DefaultSendBufferSettings())
	start := time.Unix(1700000000, 0)
	service.observeRoundTrip(620*time.Millisecond, 0, start)
	for i := range deliveredBytesRingSize {
		service.observe(1500, start.Add(time.Duration(i)*10*time.Millisecond))
	}
	return service, start.Add(time.Duration(deliveredBytesRingSize) * 10 * time.Millisecond)
}

// The bucket width alternates on every observation, so every call rebuckets
// the ring: the worst case for the copy's allocation.
func BenchmarkWindowPacingRoundTripRebucket(b *testing.B) {
	service, now := newRingFilledWindowPacingService()
	roundTrips := [2]time.Duration{1240 * time.Millisecond, 620 * time.Millisecond}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		service.stateLock.Lock()
		service.observeRoundTripWithLock(roundTrips[i%2], 0, now, true)
		service.stateLock.Unlock()
		i++
	}
}

// A steady round trip keeps the bucket width: the common observation.
func BenchmarkWindowPacingRoundTripSteady(b *testing.B) {
	service, now := newRingFilledWindowPacingService()
	b.ReportAllocs()
	for b.Loop() {
		service.stateLock.Lock()
		service.observeRoundTripWithLock(620*time.Millisecond, 0, now, true)
		service.stateLock.Unlock()
	}
}
