package connect

import (
	"testing"
	"time"
)

// The tokens of a synthetic key's ids, email, code and onboarding token at a
// fixed time, and the markers without a key. warp's lb hashes nginx's logs with this hasher (warp
// lb main.go), and its test pins these same values (warp lb
// TestLogIdScrubberIsConnectsHasher): a change here must change both, or one
// identifier reads as two tokens in the lb's and the services' logs.
func TestLogIdHasherTokenVector(t *testing.T) {
	key := []byte("synthetic-log-id-key-for-tests-only-0123456789")
	hasher := NewLogIdHasher(&LogIdHashSettings{
		Key:            key,
		RotationPeriod: 7 * 24 * time.Hour,
	})
	noKey := NewLogIdHasher(&LogIdHashSettings{
		RotationPeriod: 7 * 24 * time.Hour,
	})
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	id, err := ParseId("01234567-89ab-cdef-0123-456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	code := []byte("abandon ability able about above absent")
	// an onboarding link's token (server onboarding SignToken) for the id
	// above, with a synthetic signature
	onboardingToken := "eyJuIjoiMDEyMzQ1NjctODlhYi1jZGVmLTAxMjMtNDU2Nzg5YWJjZGVmIiwicyI6ImUxIiwiZSI6MTc2NTE5NTIwMH0.c3ludGhldGljLXNpZ25hdHVyZS1mb3ItdGVzdHMtMDE"
	for _, test := range []struct {
		got  string
		want string
	}{
		{hasher.HashId(id, now), "h:c0ace005ca49"},
		{hasher.HashEmail("Synthetic.Owner@Example.com", now), "h:bbbc348b6925"},
		{hasher.HashId(id, now.Add(7*24*time.Hour)), "h:7e2028629a55"},
		{
			string(hasher.Scrub([]byte("GET /key/01234567-89AB-CDEF-0123-456789ABCDEF/history?to=synthetic.owner@example.com network_01234567-89ab-cdef-0123-456789abcdef"), now)),
			"GET /key/h:c0ace005ca49/history?to=h:bbbc348b6925 network_h:c0ace005ca49",
		},
		// the lb's vector, as its test writes it
		{string(hasher.Scrub([]byte("/key/01234567-89ab-cdef-0123-456789abcdef"), now)), "/key/h:c0ace005ca49"},
		{string(hasher.Scrub([]byte("Synthetic.Owner@Example.com"), now)), "h:bbbc348b6925"},
		{string(hasher.Scrub([]byte("01234567-89ab-cdef-0123-456789abcdef"), now.Add(7*24*time.Hour))), "h:7e2028629a55"},
		{string(hasher.Token(LogIdKindCode, code, now)), "h:1febfeb2a599"},
		{string(noKey.Scrub([]byte("/key/01234567-89ab-cdef-0123-456789abcdef/+14155550123"), now)), "/key/[id]/[phone]"},
		{string(noKey.Token(LogIdKindCode, code, now)), "[code]"},
		{string(hasher.Token(LogIdKindToken, []byte(onboardingToken), now)), "h:455e54ad44e3"},
		{string(hasher.Scrub([]byte("/onboarding/feedback/"+onboardingToken), now)), "/onboarding/feedback/h:455e54ad44e3"},
		{string(noKey.Scrub([]byte("/onboarding/feedback/"+onboardingToken), now)), "/onboarding/feedback/[token]"},
	} {
		if test.got != test.want {
			t.Errorf("token %q, want %q", test.got, test.want)
		}
	}
}
