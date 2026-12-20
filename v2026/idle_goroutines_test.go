package connect

// Goroutine counts for the idle goroutine tests (the 2026-12-16 idle goroutine
// inventory of the phone). A count is a stack scan scoped to the calling
// test's synctest bubble, as memoryBoundBubbleGoroutines is, and names the
// function a goroutine waits in: the first frame of its stack outside the
// runtime and the standard library's synchronization, so a goroutine that
// merely called, or was created by, a function with the name does not count.

import (
	"context"
	"strings"
	"testing"
)

// The frames a parked goroutine's stack starts with before its own code.
var idleGoroutineSkippedFramePrefixes = []string{
	"runtime.",
	"internal/",
	"sync.",
	"time.",
	"context.",
	"reflect.",
	"github.com/urnetwork/connect/v2026.HandleError",
	"github.com/urnetwork/connect/v2026.(*Monitor).",
	"github.com/urnetwork/connect/v2026.(*MonitorValue[",
}

// The function a goroutine's stack waits in: its first frame that is not one
// of idleGoroutineSkippedFramePrefixes. Frame lines alternate with their file
// lines, which start with a tab.
func idleGoroutineWaitFrame(goroutine string) string {
	lines := strings.Split(goroutine, "\n")
	for _, line := range lines[1:] {
		if line == "" || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "created by ") {
			continue
		}
		skipped := false
		for _, prefix := range idleGoroutineSkippedFramePrefixes {
			if strings.HasPrefix(line, prefix) {
				skipped = true
				break
			}
		}
		if !skipped {
			return line
		}
	}
	return ""
}

// The goroutines of the caller's synctest bubble that wait in a function whose
// name starts with any of the prefixes, each counted once. Panics outside a
// bubble.
func idleBubbleGoroutinesWaitingIn(prefixes ...string) int {
	callerHeader, _, _ := strings.Cut(memoryBoundDialStacks(false), "\n")
	bubbleTag := memoryBoundDialBubbleTag.FindString(callerHeader)
	if bubbleTag == "" {
		panic("idleBubbleGoroutinesWaitingIn needs a synctest bubble")
	}
	goroutineCount := 0
	for _, goroutine := range strings.Split(memoryBoundDialStacks(true), "\n\n") {
		header, _, _ := strings.Cut(goroutine, "\n")
		if !strings.HasSuffix(header, bubbleTag+":") {
			continue
		}
		waitFrame := idleGoroutineWaitFrame(goroutine)
		for _, prefix := range prefixes {
			if strings.HasPrefix(waitFrame, prefix) {
				goroutineCount += 1
				break
			}
		}
	}
	return goroutineCount
}

// Every goroutine of the caller's synctest bubble, by the function it waits
// in, for a failure message.
func idleBubbleGoroutineWaitFrames() map[string]int {
	callerHeader, _, _ := strings.Cut(memoryBoundDialStacks(false), "\n")
	bubbleTag := memoryBoundDialBubbleTag.FindString(callerHeader)
	waitFrames := map[string]int{}
	for _, goroutine := range strings.Split(memoryBoundDialStacks(true), "\n\n") {
		header, _, _ := strings.Cut(goroutine, "\n")
		if bubbleTag == "" || !strings.HasSuffix(header, bubbleTag+":") {
			continue
		}
		waitFrame, _, _ := strings.Cut(idleGoroutineWaitFrame(goroutine), "(0x")
		waitFrames[waitFrame] += 1
	}
	return waitFrames
}

// The goroutines of the caller's synctest bubble for which match, given the
// function a goroutine waits in and its whole stack, is true. Panics outside a
// bubble.
func idleBubbleGoroutinesMatching(match func(waitFrame string, stack string) bool) int {
	callerHeader, _, _ := strings.Cut(memoryBoundDialStacks(false), "\n")
	bubbleTag := memoryBoundDialBubbleTag.FindString(callerHeader)
	if bubbleTag == "" {
		panic("idleBubbleGoroutinesMatching needs a synctest bubble")
	}
	goroutineCount := 0
	for _, goroutine := range strings.Split(memoryBoundDialStacks(true), "\n\n") {
		header, _, _ := strings.Cut(goroutine, "\n")
		if !strings.HasSuffix(header, bubbleTag+":") {
			continue
		}
		if match(idleGoroutineWaitFrame(goroutine), goroutine) {
			goroutineCount += 1
		}
	}
	return goroutineCount
}

// The platform url of the in-memory platform transports of the idle tests.
const transportIdlePlatformEndpoint = "ws://platform.example/endpoint"

// A connected H1 transport of the target mode over the in-memory platform, in
// the caller's bubble. The cleanup joins it.
func newIdleH1Transport(t *testing.T, ctx context.Context, peers *memoryBoundPlatformPeers, settings *PlatformTransportSettings) *PlatformTransport {
	t.Helper()
	strategy := newMemoryBoundPlatformStrategy(ctx, peers)
	transport := NewPlatformTransportWithTargetMode(
		ctx,
		strategy,
		NewRouteManagerWithLogger(ctx, "idle-goroutines", NewNoopLogger()),
		transportIdlePlatformEndpoint,
		&ClientAuth{ByJwt: "synthetic-test-token", InstanceId: NewId()},
		TransportModeH1,
		settings,
	)
	t.Cleanup(func() {
		if err := transport.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
		strategy.Close()
	})
	memoryBoundPlatformSettle(t, "connect", transport.IsConnected)
	return transport
}
