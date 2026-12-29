package connect

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// The scrub's own table and its cost. The lines it is given are in
// log_secret_scrub_lines_test.go.

const testingSecret = "7QKD2M4XWZ5RTLB3VNCJ6HYPAG"

// Lines as a device's log has them, none with a secret.
var testingLinesWithoutASecret = []string{
	"I1208 12:00:00.123456   42 transfer.go:1234] [t]send window 128 rtt 23ms backlog 0 drops 0 since 2026-12-08T12:00:00Z\n",
	"I1208 12:00:00.123458   42 net_http.go:2733] [net]http parallel GET https://api.example = 200 OK\n",
	"I1208 12:00:00.123459   42 device_local.go:455] [device]client 01a25961-bacb-45d7-89cc-9817ca582cac up\n",
	"I1208 12:00:00.123460   42 net.go:10] [net]dial 203.0.113.5:443 and [2001:db8::5]:443 for synthetic-site.example\n",
	"I1208 12:00:00.123461   42 api.go:10] [api]open https://api.example/x?state=%7B%22country_code%22%3A%22US%22%7D\n",
	"\tgithub.com/urnetwork/connect.(*Transport).run(0x14000123456)\n",
}

func testingScrubbedSecrets(line string) string {
	return string(ScrubLogSecretsFunc([]byte(line), func([]byte) []byte { return []byte("<secret:0123456789ab>") }))
}

// Every name takes each of its places, however it is written.
func TestLogSecretNamesAreReadInEveryPlace(t *testing.T) {
	for name, kind := range logSecretNameKinds() {
		if logSecretNameMaxLength < len(name) || strings.ContainsAny(name, "_-ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
			t.Errorf("%s can't be looked up", name)
		}
		lines := []string{"https://ur.invalid/x?" + name + "=%s", "https://ur.invalid/x?a=1&" + strings.ToUpper(name[:1]) + name[1:] + "=%s"}
		if kind != logSecretKindLinkParameter {
			lines = append(lines, `{"`+name+`":"%s"}`, "{"+strings.ToUpper(name[:1])+name[1:]+":%s}", "("+name+"=%s)", name+": %s", "a "+name+" = %s", name+" : '%s'",
				"https://ur.invalid/x?state=%%7B%%22"+name+"%%22%%3A%%22%s%%22%%7D", "https://ur.invalid/x?state={%%22"+name+"%%22:%%22%s%%22}")
		}
		for _, line := range lines {
			if masked := testingScrubbedSecrets(fmt.Sprintf(line, testingSecret)); strings.Contains(masked, testingSecret) {
				t.Errorf("%s: %s", name, masked)
			}
		}
	}
}

// A line without a secret costs no allocation, and a line's cost follows its
// length alone, however its names and marks are nested.
func TestLogSecretsCostOnePass(t *testing.T) {
	token := func([]byte) []byte { return []byte("<secret:0123456789ab>") }
	for _, line := range testingLinesWithoutASecret {
		text := []byte(line)
		if allocs := testing.AllocsPerRun(100, func() { ScrubLogSecretsFunc(text, token) }); allocs != 0 {
			t.Errorf("%v allocations for %q", allocs, line)
		}
		if masked := ScrubLogSecretsFunc(text, token); &masked[0] != &text[0] {
			t.Errorf("%q was copied", line)
		}
	}
	// 1 MB in one line; an export takes 4 MB. Read again from each of its marks, one of
	// these would take minutes; read once, it takes a moment.
	for _, part := range []string{
		"token=", "?code=", "&token=", "%3Fcode%3D", `"secret":"`, `\"secret\":\"`, `\\\"secret\\\":\\\"`, "_secret_", "pi_abcdefgh1_secret_", "ur-invite-", "urn_",
		"{token:", "Seedphrase:a ", "=", "\\", "\"", "%3D", "a_", "password=x,",
		"_token:", "_token:.", "_token=:", "password: ", "password : A:", "password=eyJ", "token='", `\token: \"`, "Authorization: Bearer ", "authorization:[", "Bearer ", "Basic YTpi",
		"Cookie: ", "Cookie:a=", "cookie=", "cookie:[\"", "Cookie: path=", "=\"", "password_history:", "password_history:[", "password_history:[\"", "a22", "v2_key=",
		"://a:", "://a:b@", "a:", ":\\/\\/a:", "%3A%2F%2Fa%3A", "%3A", "://abcdefghijklmnopqrstuvwxyz234567:", "%3A%2F%2Fabcdefghijklmnopqrstuvwxyz234567%3A", "a.", ".",
		"%22:", "%22token%22:%22", "%22token%22%3A%22", "%5C%22token%22%3A%22", "%22password%22%3A", "%22password%22%3A%20", "%5C", "%22%3A",
		"%22token%22%3Ax%20", "%22token%22%3Ax", "%22token%22:x%20", "%22token%22%3A%22x%20", "%22token%22%3A+", "%22token%22%3A%5C%22x%20",
	} {
		text := []byte(strings.Repeat(part, 1024*1024/len(part)))
		startTime := time.Now()
		done := make(chan struct{})
		go func() {
			defer close(done)
			ScrubLogSecretsFunc(text, token)
		}()
		select {
		case <-done:
			if d := time.Since(startTime); time.Second < d {
				t.Logf("a line of %q took %s", part, d)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("a line of %q was not read in 30 s", part)
		}
	}
}
