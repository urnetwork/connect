package releasesig

import (
	"regexp"
	"sync"
	"testing"
)

// The package's patterns compile on first use rather than at init (the ios
// network extension's memory budget). Each test below covers all of them, so
// a new one is added here.

// Each lazily compiled pattern is the pattern that was compiled at init, so it
// matches exactly as it did. The literals are the ones the package compiled
// at init before.
func TestLazyPatternsAreTheInitPatterns(t *testing.T) {
	for _, c := range []struct {
		name    string
		pattern func() *regexp.Regexp
		source  string
	}{
		{"sigLinePattern", sigLinePattern, `^([a-z0-9][a-z0-9-]{0,31}) ([0-9a-f]{16}) ([A-Za-z0-9+/]+={0,2})$`},
		{"versionPattern", versionPattern, `^v?(\d{4})\.(\d{1,2})\.(\d{1,2})(?:[-+](\d+))?$`},
	} {
		if source := c.pattern().String(); source != c.source {
			t.Errorf("%s is %q, expected %q", c.name, source, c.source)
		}
	}
}

// Callers that reach a pattern at the same time all get the one pattern, and
// match with it while others compile or use it. Released together at a
// barrier; run alone (go test -race -run TestLazyInitConcurrentFirstUse) it is
// each pattern's first use, and the race detector watches the compile.
func TestLazyInitConcurrentFirstUse(t *testing.T) {
	const callerCount = 16
	type values struct {
		patterns []*regexp.Regexp
		sigLines []SigLine
		sigsErr  error
		version  version
		err      error
	}
	sigs := []byte(SigsHeader + "\nsynthetic-key 0123456789abcdef AAEC\n")
	start := make(chan struct{})
	results := make([]values, callerCount)
	var wait sync.WaitGroup
	for i := 0; i < callerCount; i += 1 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			result := values{
				patterns: []*regexp.Regexp{sigLinePattern(), versionPattern()},
			}
			result.sigLines, result.sigsErr = ParseSigs(sigs)
			result.version, result.err = parseVersion("2026.12.16-7")
			results[i] = result
		}()
	}
	close(start)
	wait.Wait()

	first := results[0]
	if first.sigsErr != nil || len(first.sigLines) != 1 || first.sigLines[0].Name != "synthetic-key" ||
		first.sigLines[0].KeyId != "0123456789abcdef" || string(first.sigLines[0].Signature) != "\x00\x01\x02" {
		t.Errorf("parsed signatures are %+v, %v", first.sigLines, first.sigsErr)
	}
	if first.err != nil || first.version != (version{parts: [4]uint64{2026, 12, 16, 7}}) {
		t.Errorf("parsed version is %+v, %v", first.version, first.err)
	}
	for i, result := range results {
		for j, pattern := range result.patterns {
			if pattern == nil || pattern != first.patterns[j] {
				t.Errorf("caller %d got pattern %d %p, expected the one %p", i, j, pattern, first.patterns[j])
			}
		}
		if result.sigsErr != nil || len(result.sigLines) != 1 || result.version != first.version || result.err != nil {
			t.Errorf("caller %d parsed differently", i)
		}
	}
}
