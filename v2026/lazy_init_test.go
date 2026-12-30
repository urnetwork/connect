package connect

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"testing"
)

// The package's patterns and tables that are built on first use rather than
// at init (the ios network extension's memory budget). Each test below covers
// all of them, so a new one is added here.

// Each lazily compiled pattern is the pattern that was compiled at init, so it
// matches exactly as it did. The literals are the ones the package compiled
// at init before.
func TestLazyPatternsAreTheInitPatterns(t *testing.T) {
	for _, c := range []struct {
		name    string
		pattern func() *regexp.Regexp
		source  string
	}{
		{"logWindowsUserFolderPattern", logWindowsUserFolderPattern, `(?i)\b([A-Z]:[\\/]Users[\\/])[^\\/:*?"<>|\r\n]+`},
		{"logUnixUserFolderPattern", logUnixUserFolderPattern, `(/(?:home|Users)/)[^/\s"']+`},
		{"logGlogNamePattern", logGlogNamePattern, `\.[^./\\\s"':]+\.[A-Za-z0-9_]+\.log\.(INFO|WARNING|ERROR|FATAL)\.`},
		{"extenderErrorAddressToken", extenderErrorAddressToken, `[0-9A-Fa-f:.]*[:.][0-9A-Fa-f:.]*(?:%[0-9A-Za-z_.-]+)?`},
	} {
		if source := c.pattern().String(); source != c.source {
			t.Errorf("%s is %q, expected %q", c.name, source, c.source)
		}
	}
}

// The lazily filled synthetic speed chunk holds the bytes the init fill held:
// the digest is of the chunk as it was filled at init.
func TestLazySyntheticSpeedChunkIsTheInitChunk(t *testing.T) {
	chunk := syntheticSpeedChunk()
	if len(chunk) != syntheticSpeedChunkByteCount {
		t.Fatalf("chunk is %d bytes, expected %d", len(chunk), syntheticSpeedChunkByteCount)
	}
	digest := sha256.Sum256(chunk)
	if hex.EncodeToString(digest[:]) != "653f5cec98c039706a34d4a6d36ac73eedd26cf31dd0daac69656ab776b3ed33" {
		t.Fatalf("chunk digest is %x, expected the init chunk's", digest)
	}
}

// The lazily built country table is the table built at init: the digest is of
// its 244 points as they were, code by code.
func TestLazyCountryPointsAreTheInitTable(t *testing.T) {
	countryPoints := extenderCountryPoints()
	countryCodes := []string{}
	for countryCode := range countryPoints {
		countryCodes = append(countryCodes, countryCode)
	}
	slices.Sort(countryCodes)
	digest := sha256.New()
	for _, countryCode := range countryCodes {
		point := countryPoints[countryCode]
		fmt.Fprintf(
			digest,
			"%s %s %s\n",
			countryCode,
			strconv.FormatFloat(point.Lat, 'g', -1, 64),
			strconv.FormatFloat(point.Lon, 'g', -1, 64),
		)
	}
	if len(countryCodes) != 244 {
		t.Fatalf("table has %d points, expected 244", len(countryCodes))
	}
	if hex.EncodeToString(digest.Sum(nil)) != "7ad0cf583277949c13549ff6b72330ab799c25fe08ea2d9a3913ae6617c3efb5" {
		t.Fatalf("table digest is %x, expected the init table's", digest.Sum(nil))
	}
}

// Callers that reach a lazy value at the same time all get the one value, and
// use it while others build or read it. Released together at a barrier; run
// alone (go test -race -run TestLazyInitConcurrentFirstUse) it is each value's
// first use, and the race detector watches the build.
func TestLazyInitConcurrentFirstUse(t *testing.T) {
	const callerCount = 16
	type values struct {
		patterns      []*regexp.Regexp
		chunk         *byte
		countryPoints uintptr
		spoofDomains  []string
		scrubbed      string
		errorText     string
		point         *LocationCoordinates
	}
	start := make(chan struct{})
	results := make([]values, callerCount)
	var wait sync.WaitGroup
	for i := 0; i < callerCount; i += 1 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			results[i] = values{
				patterns: []*regexp.Regexp{
					logWindowsUserFolderPattern(),
					logUnixUserFolderPattern(),
					logGlogNamePattern(),
					extenderErrorAddressToken(),
				},
				chunk:         &syntheticSpeedChunk()[0],
				countryPoints: reflect.ValueOf(extenderCountryPoints()).Pointer(),
				spoofDomains:  SpoofDomains(),
				scrubbed:      string(ScrubDeviceLogLine([]byte(`open C:\Users\synthetic\app.example.synthetic.log.INFO.1 /home/synthetic/x`))),
				errorText:     extenderErrorText(fmt.Errorf("dial tcp 192.0.2.1:443: refused")),
				point:         extenderCountryPoint("jp"),
			}
		}()
	}
	close(start)
	wait.Wait()

	first := results[0]
	if first.scrubbed != `open C:\Users\<user>\app.host.user.log.INFO.1 /home/<user>/x` {
		t.Errorf("scrubbed line is %q", first.scrubbed)
	}
	if first.errorText != "dial tcp <address>: refused" {
		t.Errorf("error text is %q", first.errorText)
	}
	if first.point == nil || *first.point != (LocationCoordinates{Lat: 35.69, Lon: 139.69}) {
		t.Errorf("point of jp is %v", first.point)
	}
	for i, result := range results {
		for j, pattern := range result.patterns {
			if pattern == nil || pattern != first.patterns[j] {
				t.Errorf("caller %d got pattern %d %p, expected the one %p", i, j, pattern, first.patterns[j])
			}
		}
		if result.chunk != first.chunk {
			t.Errorf("caller %d got another chunk", i)
		}
		if result.countryPoints != first.countryPoints {
			t.Errorf("caller %d got another country table", i)
		}
		if !slices.Equal(result.spoofDomains, first.spoofDomains) {
			t.Errorf("caller %d got another spoof list", i)
		}
		if result.scrubbed != first.scrubbed || result.errorText != first.errorText || *result.point != *first.point {
			t.Errorf("caller %d matched differently", i)
		}
	}
}
