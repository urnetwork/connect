package connect_test

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/logsecretlines"
)

// Each secret is replaced whole and alone, wherever a source writes one, and what
// stands for it is not replaced again.
func TestScrubLogSecretsReplacesEachSecretAlone(t *testing.T) {
	const mask = "<secret:0123456789ab>"
	for _, c := range logsecretlines.WithSecret() {
		if !strings.Contains(c.Line, c.Before+c.Secret+c.After) {
			t.Fatalf("no secret in %q", c.Line)
		}
		values := []string{}
		scrub := func(line string) string {
			return string(connect.ScrubLogSecretsFunc([]byte(line), func(value []byte) []byte {
				values = append(values, string(value))
				return []byte(mask)
			}))
		}
		scrubbed := scrub(c.Line)
		if want := strings.ReplaceAll(c.Line, c.Before+c.Secret+c.After, c.Before+mask+c.After); scrubbed != want {
			t.Errorf("%q\n  became %q\n  want   %q", c.Line, scrubbed, want)
		}
		if len(values) != 1 || values[0] != c.Secret {
			t.Errorf("%q: the secrets %q, want %q", c.Line, values, c.Secret)
		}
		if again := scrub(scrubbed); again != scrubbed {
			t.Errorf("%q\n  scrubbed again %q", scrubbed, again)
		}
	}
}

// A link's login whose name is a hosted proxy's signed id has two secrets, the name
// and the password, and each is replaced by itself.
func TestScrubLogSecretsReplacesALoginsNameAndPassword(t *testing.T) {
	values := []string{}
	line := "proxy socks5h://" + logsecretlines.SignedProxyId + ":x@proxy.example:1080"
	scrubbed := string(connect.ScrubLogSecretsFunc([]byte(line), func(value []byte) []byte {
		values = append(values, string(value))
		return []byte("<secret:0123456789ab>")
	}))
	if want := "proxy socks5h://<secret:0123456789ab>:<secret:0123456789ab>@proxy.example:1080"; scrubbed != want {
		t.Errorf("%q\n  became %q\n  want   %q", line, scrubbed, want)
	}
	if !slices.Equal(values, []string{logsecretlines.SignedProxyId, "x"}) {
		t.Errorf("the secrets %q", values)
	}
}

// A line without a secret comes back itself, not a copy.
func TestScrubLogSecretsLeavesOtherLines(t *testing.T) {
	for _, line := range logsecretlines.WithoutSecret() {
		text := []byte(line)
		scrubbed := connect.ScrubLogSecretsFunc(text, func(value []byte) []byte { return []byte("<secret:0123456789ab>") })
		if !bytes.Equal(scrubbed, text) || &scrubbed[0] != &text[0] {
			t.Errorf("%q\n  became %q", line, scrubbed)
		}
	}
}
