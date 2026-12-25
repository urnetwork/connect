package connect

// Goroutine counts for the memory-bound tests of the dial, DNS, DoH and
// platform transport paths. A count is a stack scan scoped to the calling
// test's synctest bubble, so a goroutine another test left behind, or one of a
// test running beside it, never counts. Each test names the creation sites or
// frames it bounds; a frame that is renamed makes the count zero, so every
// test also asserts that the count it bounds was reached while the work was
// in flight.

import (
	"regexp"
	"runtime"
	"strings"
)

// The bubble tag at the end of a goroutine header,
// "goroutine 7 [select, synctest bubble 3]:".
var memoryBoundDialBubbleTag = regexp.MustCompile(`, synctest bubble \d+\]`)

// A complete goroutine dump (all) or the caller's stack, grown past the first
// buffer instead of truncated.
func memoryBoundDialStacks(all bool) string {
	for byteCount := 64 * 1024; ; byteCount *= 2 {
		stackBytes := make([]byte, byteCount)
		writtenByteCount := runtime.Stack(stackBytes, all)
		if writtenByteCount < len(stackBytes) {
			return string(stackBytes[:writtenByteCount])
		}
	}
}

// The goroutines of the caller's synctest bubble whose stack contains any of
// the signatures, each counted once. Panics outside a bubble, where the count
// could include other tests' goroutines.
func memoryBoundBubbleGoroutines(signatures ...string) int {
	callerHeader, _, _ := strings.Cut(memoryBoundDialStacks(false), "\n")
	bubbleTag := memoryBoundDialBubbleTag.FindString(callerHeader)
	if bubbleTag == "" {
		panic("memoryBoundBubbleGoroutines needs a synctest bubble")
	}
	goroutineCount := 0
	for _, goroutine := range strings.Split(memoryBoundDialStacks(true), "\n\n") {
		header, _, _ := strings.Cut(goroutine, "\n")
		if !strings.HasSuffix(header, bubbleTag+":") {
			continue
		}
		for _, signature := range signatures {
			if strings.Contains(goroutine, signature) {
				goroutineCount += 1
				break
			}
		}
	}
	return goroutineCount
}
