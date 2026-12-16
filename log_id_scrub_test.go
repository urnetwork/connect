package connect

import (
	"bytes"
	"encoding/base64"
	"regexp"
	"strings"
	"testing"
	"time"
)

// A visibly synthetic key: test data never holds a deployment's key.
func testingLogIdHasher() *LogIdHasher {
	settings := DefaultLogIdHashSettings()
	settings.Key = []byte("synthetic-log-id-key-for-tests-only-0123456789")
	return NewLogIdHasher(settings)
}

var testingLogIdNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

var logIdTokenPattern = regexp.MustCompile(`^h:[0-9a-f]{12}$`)

// Every place an id appears in a line, in either case, becomes the id's
// token, and nothing else in the line changes.
func TestLogIdHasherHashesEveryIdShape(t *testing.T) {
	hasher := testingLogIdHasher()
	id := NewId()
	other := NewId()
	idText := id.String()
	token := hasher.HashId(id, testingLogIdNow)
	otherToken := hasher.HashId(other, testingLogIdNow)
	if !logIdTokenPattern.MatchString(token) {
		t.Fatalf("token %q is not h: and 12 hex digits", token)
	}

	cases := []struct {
		in   string
		want string
	}{
		{in: "network " + idText + " created\n", want: "network " + token + " created\n"},
		{in: "network " + strings.ToUpper(idText) + " created\n", want: "network " + token + " created\n"},
		{in: "logs/network_" + idText + "/feedback.zip", want: "logs/network_" + token + "/feedback.zip"},
		{in: `{"client_id":"` + idText + `"}`, want: `{"client_id":"` + token + `"}`},
		{in: "/network/" + idText + "/provider", want: "/network/" + token + "/provider"},
		{in: "id=" + idText + ".", want: "id=" + token + "."},
		{in: idText, want: token},
		{in: "route " + idText + "-" + other.String() + " open", want: "route " + token + "-" + otherToken + " open"},
		{in: "x" + idText + "y", want: "x" + token + "y"},
		{in: "[" + idText + "]:" + other.String(), want: "[" + token + "]:" + otherToken},
	}
	for _, c := range cases {
		got := string(hasher.Scrub([]byte(c.in), testingLogIdNow))
		if got != c.want {
			t.Errorf("Scrub(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
		if strings.Contains(strings.ToLower(got), idText) {
			t.Errorf("Scrub(%q) kept the raw id: %q", c.in, got)
		}
	}
}

// An email becomes one token whatever its case, in every context a line can
// hold it, and a masked email helper (HashEmail) gives the same token.
func TestLogIdHasherHashesEmails(t *testing.T) {
	hasher := testingLogIdHasher()
	email := "synthetic.buyer+tag@example.com"
	token := hasher.HashEmail(email, testingLogIdNow)
	if !logIdTokenPattern.MatchString(token) {
		t.Fatalf("token %q is not h: and 12 hex digits", token)
	}
	if hasher.HashEmail("  Synthetic.Buyer+Tag@EXAMPLE.com ", testingLogIdNow) != token {
		t.Fatal("an email's token depends on its case or surrounding space")
	}

	cases := []struct {
		in   string
		want string
	}{
		{in: "[sub]create balance code: " + email + " {}\n", want: "[sub]create balance code: " + token + " {}\n"},
		{in: "to <Synthetic.Buyer+Tag@Example.COM>", want: "to <" + token + ">"},
		{in: "mailto:" + email + "?subject=x", want: "mailto:" + token + "?subject=x"},
		{in: "sent to " + email + ".", want: "sent to " + token + "."},
		{in: `"email":"` + email + `"`, want: `"email":"` + token + `"`},
		{in: "owner=" + email + ",", want: "owner=" + token + ","},
	}
	for _, c := range cases {
		got := string(hasher.Scrub([]byte(c.in), testingLogIdNow))
		if got != c.want {
			t.Errorf("Scrub(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}

	// a subdomain and a hyphenated domain are emails too
	for _, other := range []string{"synthetic@mail.example.org", "synthetic_user@example-mail.example", "a@b.co"} {
		got := string(hasher.Scrub([]byte("to "+other), testingLogIdNow))
		if got != "to "+hasher.HashEmail(other, testingLogIdNow) {
			t.Errorf("Scrub kept or misread %q: %q", other, got)
		}
	}
}

// An id that is the local part of an email goes with the email, as one token.
func TestLogIdHasherHashesAnIdInsideAnEmailAsTheEmail(t *testing.T) {
	hasher := testingLogIdHasher()
	email := NewId().String() + "@example.com"
	got := string(hasher.Scrub([]byte("to "+email), testingLogIdNow))
	if got != "to "+hasher.HashEmail(email, testingLogIdNow) {
		t.Fatalf("got %q", got)
	}
}

// Without a key nothing is hashed and nothing raw is kept: each identifier is
// replaced by its kind's marker.
func TestLogIdHasherWithoutKeyDropsIdentifiers(t *testing.T) {
	hasher := NewLogIdHasher(DefaultLogIdHashSettings())
	if hasher.HasKey() {
		t.Fatal("a hasher without a key reports one")
	}
	id := NewId()
	in := "network " + id.String() + " buyer synthetic@example.com\n"
	got := string(hasher.Scrub([]byte(in), testingLogIdNow))
	if got != "network [id] buyer [email]\n" {
		t.Fatalf("got %q", got)
	}
	if hasher.HashId(id, testingLogIdNow) != "[id]" || hasher.HashEmail("synthetic@example.com", testingLogIdNow) != "[email]" {
		t.Fatal("a hasher without a key hashed")
	}
}

// Text that only looks like an identifier is left exactly as written: commit
// and content hashes, timestamps, versions, module paths, addresses, stack
// offsets, and uuid-like runs that are not an id's canonical form.
func TestLogIdScrubKeepsLookalikes(t *testing.T) {
	hasher := testingLogIdHasher()
	for _, line := range []string{
		"build 3f9c1e0d7a4b6c2e8f1a5d3b7c9e2f4a6b8d0c1e (commit)\n",
		"short commit 3f9c1e0 and 3f9c1e0d7a4b\n",
		"sha256 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08\n",
		"md5 d41d8cd98f00b204e9800998ecf8427e\n",
		"image sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08\n",
		"at 2026-12-08T12:00:00.123Z took 1.234s\n",
		"I1208 12:00:00.123456   42 server.go:123] ready\n",
		"go golang.org/x/net@v0.50.0 and github.com/urnetwork/connect@v0.0.0-20261208120000-3f9c1e0d7a4b\n",
		"version 2026.12.8-123456789\n",
		"peer 2001:db8::7 and 192.0.2.23:443\n",
		"main.handle(0xc000123456, 0x1a) +0x1a\n",
		"not hex 3f9c1e0g-1234-4abc-8def-0123456789ab\n",
		"three groups 3f9c1e0d-1234-4abc\n",
		"user@localhost and git@host and path@v1.2.3 and x@192.0.2.23\n",
		"a@b.c and @example.com and trailing@\n",
		"the [id] and [email] markers stay\n",
	} {
		if got := string(hasher.Scrub([]byte(line), testingLogIdNow)); got != line {
			t.Errorf("rewrote a lookalike\n got %q\nwant %q", got, line)
		}
	}
}

// An id that a hex digit touches on either side is hashed: its dashes fix its
// groups, so the digit stays as text beside its token. A touching digit used
// to leave it raw, and an address scrub then took its first digits with an
// address glued on before it (`/x/192.0.2.1<id>` logged
// `[scrubbed]234567-89ab-...`), or kept it whole beside an address glued on
// after it when it ended in a digit (2026-12-09 reviews).
func TestLogIdScrubHashesAnIdThatHexTouches(t *testing.T) {
	hasher := testingLogIdHasher()
	id := "01234567-89ab-cdef-0123-456789abcdef"
	parsed, err := ParseId(id)
	if err != nil {
		t.Fatal(err)
	}
	token := string(hasher.Token(LogIdKindId, parsed[:], testingLogIdNow))
	// an id that ends in a decimal digit, as 10 of 16 do
	digitId := "01234567-89ab-cdef-0123-456789abcde7"
	parsedDigit, err := ParseId(digitId)
	if err != nil {
		t.Fatal(err)
	}
	digitToken := string(hasher.Token(LogIdKindId, parsedDigit[:], testingLogIdNow))
	nine, err := ParseId("f9c1e0d7-1234-4abc-8def-0123456789ab")
	if err != nil {
		t.Fatal(err)
	}
	thirteen, err := ParseId("3f9c1e0d-1234-4abc-8def-0123456789ab")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		line string
		want string
	}{
		{"/x/a" + id, "/x/a" + token},
		{"/x/" + id + "a", "/x/" + token + "a"},
		{"/x/192.0.2.1" + id, "/x/192.0.2.1" + token},
		{"nine digit first group 3f9c1e0d7-1234-4abc-8def-0123456789ab", "nine digit first group 3" + string(hasher.Token(LogIdKindId, nine[:], testingLogIdNow))},
		{"thirteen digit last group 3f9c1e0d-1234-4abc-8def-0123456789abc", "thirteen digit last group " + string(hasher.Token(LogIdKindId, thirteen[:], testingLogIdNow)) + "c"},
		{"/x/" + id + "192.0.2.1", "/x/" + token + "192.0.2.1"},
		{"/x/" + digitId + "192.0.2.1", "/x/" + digitToken + "192.0.2.1"},
	} {
		if got := string(hasher.Scrub([]byte(test.line), testingLogIdNow)); got != test.want {
			t.Errorf("%q scrubbed to %q, want %q", test.line, got, test.want)
		}
	}
}

// A token is the same for every instant of one period and changes at the
// period boundary, which is aligned to the Unix epoch. A different key or a
// different period length gives different tokens.
func TestLogIdHasherRotatesWithThePeriod(t *testing.T) {
	hasher := testingLogIdHasher()
	id := NewId()
	periodStart := hasher.PeriodStart(testingLogIdNow)
	if periodStart.UnixNano()%int64(7*24*time.Hour) != 0 || testingLogIdNow.Before(periodStart) || !testingLogIdNow.Before(periodStart.Add(7*24*time.Hour)) {
		t.Fatalf("period start %s does not hold %s on an epoch-aligned week", periodStart, testingLogIdNow)
	}
	first := hasher.HashId(id, periodStart)
	last := hasher.HashId(id, periodStart.Add(7*24*time.Hour-time.Nanosecond))
	next := hasher.HashId(id, periodStart.Add(7*24*time.Hour))
	if first != last {
		t.Fatal("the token changed within one period")
	}
	if first == next {
		t.Fatal("the token did not change at the period boundary")
	}

	otherKeySettings := DefaultLogIdHashSettings()
	otherKeySettings.Key = []byte("another-synthetic-log-id-key-for-tests-0123456")
	if NewLogIdHasher(otherKeySettings).HashId(id, periodStart) == first {
		t.Fatal("two keys gave one token")
	}
	dailySettings := DefaultLogIdHashSettings()
	dailySettings.Key = []byte("synthetic-log-id-key-for-tests-only-0123456789")
	dailySettings.RotationPeriod = 24 * time.Hour
	if NewLogIdHasher(dailySettings).HashId(id, periodStart) == first {
		t.Fatal("two period lengths gave one token")
	}

	neverSettings := DefaultLogIdHashSettings()
	neverSettings.Key = dailySettings.Key
	neverSettings.RotationPeriod = 0
	never := NewLogIdHasher(neverSettings)
	if never.HashId(id, periodStart) != never.HashId(id, periodStart.Add(1000*24*time.Hour)) {
		t.Fatal("a hasher without rotation rotated")
	}
}

// An id and an email with the same bytes never share a token: kinds are
// separate hash inputs.
func TestLogIdHasherSeparatesKinds(t *testing.T) {
	hasher := testingLogIdHasher()
	value := []byte("0123456789abcdef")
	if bytes.Equal(hasher.Token(LogIdKindId, value, testingLogIdNow), hasher.Token(LogIdKindEmail, value, testingLogIdNow)) {
		t.Fatal("two kinds gave one token")
	}
}

// A stream cut at LogIdCarryStart never splits an identifier: every id and
// email in the text, wherever the forced flush falls, is hashed whole when
// the forwarded part and the carried part are scrubbed separately.
func TestLogIdCarryStartNeverSplitsAnIdentifier(t *testing.T) {
	hasher := testingLogIdHasher()
	id := NewId()
	email := "synthetic.person@example.com"
	for _, identifier := range []string{id.String(), email, "+1 555-555-0100", "cus_Syn7heticBuyer01"} {
		for prefixLength := 0; prefixLength < 2*len(identifier)+8; prefixLength++ {
			// apart from the text before it, and run into it
			for _, separator := range []string{" ", ""} {
				text := []byte(strings.Repeat("x", prefixLength) + separator + identifier + " tail")
				want := string(hasher.Scrub(text, testingLogIdNow))
				for end := 1; end <= len(text); end++ {
					// a flush forced after end bytes have arrived
					cut := LogIdCarryStart(text[:end])
					forwarded := hasher.Scrub(text[:cut], testingLogIdNow)
					rest := hasher.Scrub(text[cut:], testingLogIdNow)
					if joined := string(forwarded) + string(rest); joined != want {
						t.Fatalf("cut %d of %q\n got %q\nwant %q", cut, text[:end], joined, want)
					}
				}
			}
		}
	}
}

// The carry is bounded: LogIdMaxTokenLength bytes from the end, or all of a
// shorter text.
func TestLogIdCarryStartIsBounded(t *testing.T) {
	text := []byte(strings.Repeat("x", 10*LogIdMaxTokenLength))
	if carried := len(text) - LogIdCarryStart(text); carried != LogIdMaxTokenLength {
		t.Fatalf("carried %d bytes, want %d", carried, LogIdMaxTokenLength)
	}
	if LogIdCarryStart([]byte("a short text ")) != 0 {
		t.Fatal("forwarded part of a text shorter than the carry")
	}
}

// A glog file name keeps its program, severity, time and pid, and loses the
// host and account it was written under.
func TestScrubGlogFileNameMasksHostAndUser(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "urnetworkd.Synthetic-Owners-Laptop.synthetic_owner.log.INFO.20261208-120000.4242", want: "urnetworkd.host.user.log.INFO.20261208-120000.4242"},
		{in: "com.example.app.synthetic-host.synthetic.log.ERROR.20261208-120000.7", want: "com.example.app.host.user.log.ERROR.20261208-120000.7"},
		{in: "urnetwork.host.user.log.INFO.20260901-000000.101", want: "urnetwork.host.user.log.INFO.20260901-000000.101"},
		{in: "exit-diagnostics.txt", want: "exit-diagnostics.txt"},
		{in: "go-crash.log", want: "go-crash.log"},
	}
	for _, c := range cases {
		if got := ScrubGlogFileName(c.in); got != c.want {
			t.Errorf("ScrubGlogFileName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// A device log line loses the host of glog's header, the previous log's path
// and the account in a home folder, and keeps everything else.
func TestScrubDeviceLogLineMasksTheOwner(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "Running on machine: Synthetic-Owners-Laptop\n", want: "Running on machine: <host>\n"},
		{in: "Previous log: /Users/synthetic_owner/Library/Logs/urnetworkd.Synthetic-Owners-Laptop.synthetic_owner.log.INFO.20261208-110000.4241\n", want: "Previous log: urnetworkd.host.user.log.INFO.20261208-110000.4241\n"},
		{in: `Previous log: C:\Users\SyntheticOwner\AppData\urnetworkd.SYNTHETIC-PC.SyntheticOwner.log.INFO.20261208-110000.9` + "\r\n", want: "Previous log: urnetworkd.host.user.log.INFO.20261208-110000.9\r\n"},
		{in: "Previous log: \n", want: "Previous log: \n"},
		{in: "I1208 12:00:00.000000 1 config.go:10] read /home/synthetic_owner/.config/urnetwork/settings.json\n", want: "I1208 12:00:00.000000 1 config.go:10] read /home/<user>/.config/urnetwork/settings.json\n"},
		{in: `open C:\Users\SyntheticOwner\AppData\Local\URnetwork` + "\n", want: `open C:\Users\<user>\AppData\Local\URnetwork` + "\n"},
		{in: "Log file created at: 2026/12/08 12:00:00\n", want: "Log file created at: 2026/12/08 12:00:00\n"},
		{in: "Binary: Built with gc go1.27.4 for darwin/arm64\n", want: "Binary: Built with gc go1.27.4 for darwin/arm64\n"},
		{in: "users online 4\n", want: "users online 4\n"},
	}
	for _, c := range cases {
		if got := string(ScrubDeviceLogLine([]byte(c.in))); got != c.want {
			t.Errorf("ScrubDeviceLogLine(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

// Visibly synthetic values in each shape the scrubber recognizes beside ids
// and emails.
var (
	testingEvmAddress      = "0x" + strings.Repeat("5ec7e7", 7)[:40]
	testingChainHash       = "0x" + strings.Repeat("5ec7e7", 11)[:64]
	testingSolanaAddress   = strings.Repeat("Syn7hetic", 5)[:44]
	testingSs58Address     = "5" + strings.Repeat("Syn7hetic", 6)[:47]
	testingSolanaSignature = strings.Repeat("Syn7hetic", 10)[:88]
	// bech32 characters only: no 1, b, i or o after the separator
	testingBech32Address  = "bc1q" + strings.Repeat("synthet", 6)[:38]
	testingTaprootAddress = "bc1p" + strings.Repeat("synthet", 9)[:58]
)

// Wallets, chain hashes and keys, payment ids and phone numbers become tokens
// of their kind, in the contexts a line holds them, and nothing else in the
// line changes.
func TestLogIdHasherHashesWalletPaymentAndPhoneShapes(t *testing.T) {
	hasher := testingLogIdHasher()
	cases := []struct {
		prefix string
		value  string
		suffix string
		kind   LogIdKind
	}{
		{prefix: "address ", value: testingEvmAddress, suffix: " is wallet", kind: LogIdKindWallet},
		{prefix: "x402 tx ", value: testingChainHash, suffix: " settled", kind: LogIdKindChain},
		{prefix: "coldkey=", value: testingChainHash, suffix: "\n", kind: LogIdKindChain},
		{prefix: "payout to ", value: testingSolanaAddress, suffix: " on solana", kind: LogIdKindWallet},
		{prefix: "hotkey ", value: testingSs58Address, suffix: ": stale", kind: LogIdKindWallet},
		{prefix: "signature ", value: testingSolanaSignature, suffix: " confirmed", kind: LogIdKindChain},
		{prefix: "reference=", value: testingSolanaAddress, suffix: ",", kind: LogIdKindWallet},
		{prefix: "payout to ", value: testingBech32Address, suffix: " on bitcoin", kind: LogIdKindWallet},
		{prefix: "address=", value: testingTaprootAddress, suffix: ",", kind: LogIdKindWallet},
		{prefix: "QR ", value: strings.ToUpper(testingBech32Address), suffix: "\n", kind: LogIdKindWallet},
		{prefix: "faucet sent to ", value: "tb1q" + strings.Repeat("synthet", 6)[:38], suffix: "", kind: LogIdKindWallet},
		{prefix: "regtest ", value: "bcrt1q" + strings.Repeat("synthet", 6)[:38], suffix: " funded", kind: LogIdKindWallet},
		{prefix: "customer ", value: "cus_Syn7heticBuyer01", suffix: " charged", kind: LogIdKindPayment},
		{prefix: "session ", value: "cs_test_a1Syn7heticSession0001", suffix: "/1", kind: LogIdKindPayment},
		{prefix: "session ", value: "cs_live_b2Syn7heticSession0002", suffix: " paid", kind: LogIdKindPayment},
		{prefix: "subscription=", value: "sub_1Syn7heticSub0001", suffix: " renewed", kind: LogIdKindPayment},
		{prefix: "invoice ", value: "in_1Syn7heticInvoice01", suffix: ": paid", kind: LogIdKindPayment},
		{prefix: "event ", value: "evt_1Syn7heticEvent0001", suffix: "", kind: LogIdKindPayment},
		{prefix: "order ", value: "GPA.0000-0000-0000-00001", suffix: " acknowledged", kind: LogIdKindPayment},
		{prefix: "order ", value: "GPA.0000-0000-0000-00001..0", suffix: " renewed", kind: LogIdKindPayment},
		{prefix: "token ", value: "syntheticplaytoken.AO-J1OxSyntheticTokenBody0123456789abcdefABCDEF", suffix: " expired", kind: LogIdKindPayment},
		{prefix: "transaction ", value: "2000000000001101", suffix: " restored", kind: LogIdKindPayment},
		{prefix: "original=", value: "1000000000000001", suffix: ",", kind: LogIdKindPayment},
		{prefix: `"user_auth":"`, value: "+1 555-555-0100", suffix: `"`, kind: LogIdKindPhone},
		{prefix: "sms to ", value: "+15555550100", suffix: " sent", kind: LogIdKindPhone},
		{prefix: "(", value: "+44 20 7946 0000", suffix: ")", kind: LogIdKindPhone},
	}
	for _, c := range cases {
		in := c.prefix + c.value + c.suffix
		want := c.prefix + string(hasher.Token(c.kind, []byte(c.value), testingLogIdNow)) + c.suffix
		if got := string(hasher.Scrub([]byte(in), testingLogIdNow)); got != want {
			t.Errorf("Scrub(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

// Text that only looks like a wallet, a payment id or a phone number is left
// exactly as written: catalog ids, snake case words, offsets and counts with
// units, short hex, identifiers in code, digests without 0x, and numbers that
// are not an Apple transaction id.
func TestLogIdScrubKeepsWalletPaymentAndPhoneLookalikes(t *testing.T) {
	hasher := testingLogIdHasher()
	for _, line := range []string{
		"price price_1Syn7heticPrice01 of product prod_Syn7heticProduct01\n",
		"coupon_Syn7heticCoupon01 and promo_Syn7heticPromo01\n",
		"3 in_progress requests, sign_in_attempts=2, card_declined\n",
		"offset +0100, uptime +86400000ms, a+12345678b, version 1.2.3+build5\n",
		"main.handle(0xc000123456, 0x1a) and 0x" + strings.Repeat("a", 41) + "\n",
		"func github.com/urnetwork/server/controller.stripeFulfillCheckoutLineItemsForSale\n",
		"TestStripeCheckoutFulfillsEveryLineAndQuantity passed\n",
		"digest sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08\n",
		"upper hex 9F86D081884C7D659A2FEAA0C55AD015 and lower abcdefghijkmnopqrstuvwxyzabcdefghijk\n",
		"at 1765195200123 ms, 1765195200123456789 ns, 1765195200000000 us\n",
		"bytes 2000000000000000000 and 20000000000000 and 3000000000000001\n",
		"phone +1 555 but short\n",
		"abc1q" + strings.Repeat("synthet", 6)[:38] + " and bc1q" + strings.Repeat("synthet", 3) + " are no address\n",
		"bc1qsynthetbo" + strings.Repeat("synthet", 4) + " holds a b\n",
	} {
		if got := string(hasher.Scrub([]byte(line), testingLogIdNow)); got != line {
			t.Errorf("rewrote a lookalike\n got %q\nwant %q", got, line)
		}
	}
}

// The glog footer that names the next file, and a glog file name anywhere in
// a line, lose the host and account too.
func TestScrubDeviceLogLineMasksGlogNamesInLines(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "Next log: /Users/synthetic_owner/Library/Logs/urnetwork.Synthetic-Laptop.synthetic_owner.log.INFO.20261208-130000.42\n", want: "Next log: urnetwork.host.user.log.INFO.20261208-130000.42\n"},
		{in: "I1208 12:00:00.000000 1 sdk.go:145] removing urnetwork.Synthetic-Laptop.synthetic_owner.log.WARNING.20261201-000000.7\n", want: "I1208 12:00:00.000000 1 sdk.go:145] removing urnetwork.host.user.log.WARNING.20261201-000000.7\n"},
		{in: "kept urnetwork.INFO and notes.log.txt\n", want: "kept urnetwork.INFO and notes.log.txt\n"},
	}
	for _, c := range cases {
		if got := string(ScrubDeviceLogLine([]byte(c.in))); got != c.want {
			t.Errorf("ScrubDeviceLogLine(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

// The cost of scrubbing one log line with the production hasher, for a line
// with no identifier (most lines) and for one with two ids and an email.
func BenchmarkLogIdHasherScrub(b *testing.B) {
	hasher := testingLogIdHasher()
	plain := []byte("I1208 12:00:00.123456   42 transfer.go:1234] [t]send window 128 rtt 23ms backlog 0 drops 0 since 2026-12-08T12:00:00Z\n")
	withIds := []byte("I1208 12:00:00.123456   42 auth.go:287] [auth]email changed network_id=" + NewId().String() + " user_id=" + NewId().String() + " to synthetic@example.com\n")
	for _, c := range []struct {
		name string
		line []byte
	}{
		{name: "no-identifier", line: plain},
		{name: "two-ids-and-an-email", line: withIds},
	} {
		line := c.line
		b.Run(c.name, func(b *testing.B) {
			b.SetBytes(int64(len(line)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				hasher.Scrub(line, testingLogIdNow)
			}
		})
	}
}

// The most work a scan may do per byte of text (scanLogIdSpans): each
// recognizer examines a byte a few times at most, and the merge compares each
// span with a few others. The bound is far below what a quadratic scan does on
// any of the lines below.
const testingLogIdScanWorkPerByte = 64

// A scan's work is linear in the length of the text, whatever the text holds.
// An uploaded log's lines reach the server's scrubber at up to 64 KiB each, so
// a scan that does quadratic work lets a tiny upload burn minutes of the api's
// cpu. A run of Play token markers used to rescan the whole run once per
// marker, and every recognized span was compared with every span before it.
func TestLogIdScanWorkIsLinear(t *testing.T) {
	const length = 64 * 1024
	repeat := func(unit string) []byte {
		return bytes.Repeat([]byte(unit), length/len(unit)+1)[:length]
	}
	id := "01a25961-bacb-45d7-89cc-9817ca582cac"
	mixed := "AO-J1O a@b.co +15555550100 2000000000001101 " + id + " cus_Syn7heticBuyer01 GPA.0000-0000-0000-00001 " +
		testingEvmAddress + " " + testingSolanaAddress + " " + testingJsonToken(`{"n":"`+id+`"}`) + " " + testingBech32Address + " " +
		testingMoneroAddress + " " + testingZcashSaplingAddress + " " + testingZcashUnifiedAddress + " (555) 555-0100 1-555-555-0100 00 44 20 7946 0958 "
	for _, c := range []struct {
		name string
		line []byte
	}{
		{name: "play token markers", line: repeat("AO-J1O")},
		{name: "play token markers in one long run", line: repeat("x.AO-J1O_")},
		{name: "short emails", line: repeat("a@b.co ")},
		{name: "local parts and at signs", line: repeat("a.b@")},
		{name: "phones", line: repeat("+15555550100 ")},
		{name: "phone groups", line: repeat("+1 2 3 4 5 6 7 8 9 ")},
		{name: "apple transaction ids", line: repeat("2000000000001101 ")},
		{name: "ids", line: repeat(id + " ")},
		{name: "near ids", line: repeat("0123456789ab-cdef-0123-4567-89abcdef0123x")},
		{name: "dashes", line: repeat("-")},
		{name: "stripe ids", line: repeat("cus_Syn7heticBuyer01 ")},
		{name: "underscores", line: repeat("cus_")},
		{name: "order ids", line: repeat("GPA.0000-0000-0000-00001 ")},
		{name: "evm addresses", line: repeat(testingEvmAddress + " ")},
		{name: "base58 runs", line: repeat(testingSolanaAddress + " ")},
		{name: "token starts", line: repeat("eyJ ")},
		{name: "token starts in a run", line: repeat("xeyJ")},
		{name: "short tokens", line: repeat("eyJabc. ")},
		{name: "one long dotted token", line: repeat("eyJa.")},
		{name: "dots", line: repeat(".")},
		{name: "tokens", line: repeat(testingJsonToken(`{"n":"`+id+`"}`) + " ")},
		{name: "bech32 separators", line: repeat("1")},
		{name: "bech32 prefixes", line: repeat("bc1")},
		{name: "bech32 prefixes and data", line: repeat("bc1q")},
		{name: "bech32 addresses", line: repeat(testingBech32Address + " ")},
		{name: "zcash prefixes", line: repeat("zs1")},
		{name: "unified prefixes", line: repeat("u1")},
		{name: "unified prefixes and data", line: repeat("zutest1q")},
		{name: "unified addresses", line: repeat(testingZcashLongUnifiedAddress + " ")},
		{name: "monero addresses", line: repeat(testingMoneroIntegratedAddress + " ")},
		{name: "transparent addresses", line: repeat(testingZcashTestnetTransparentAddress + " ")},
		{name: "formatted phones", line: repeat("(555) 555-0100 ")},
		{name: "dashed phones", line: repeat("1-555-555-0100 ")},
		{name: "phone prefixes", line: repeat("1 (")},
		{name: "parentheses", line: repeat("(")},
		{name: "ones", line: repeat("1 ")},
		{name: "international phones", line: repeat("00 44 20 7946 0958 ")},
		{name: "international prefixes", line: repeat("00 1 ")},
		{name: "zeros", line: repeat("0 ")},
		{name: "digit groups", line: repeat("00 12 345 ")},
		{name: "every shape", line: repeat(mixed)},
	} {
		_, work := scanLogIdSpans(c.line)
		if limit := testingLogIdScanWorkPerByte * len(c.line); limit < work {
			t.Errorf("%s: a scan of %d bytes did %d work, more than %d", c.name, len(c.line), work, limit)
		}
	}
}

// A phone number followed by another number is still hashed: the span ends at
// the last group that keeps the number to 15 digits. The recognizer counted
// digits across the spaces, so a timestamp or a count after the number pushed
// it past 15 and the whole number was kept as written. A number written
// without spaces is complete in its first group, so a count after it is not
// taken into its token, and a last group that runs into a word is taken whole
// rather than left as written.
func TestLogIdHasherHashesAPhoneFollowedByANumber(t *testing.T) {
	hasher := testingLogIdHasher()
	cases := []struct {
		prefix string
		phone  string
		suffix string
	}{
		{prefix: "sms to ", phone: "+15555550100", suffix: " 1765195200"},
		{prefix: "user_auth ", phone: "+1 555-555-0100", suffix: " 1700000000000"},
		{prefix: "", phone: "+15555550100", suffix: " 200"},
		{prefix: "verify ", phone: "+44 20 7946 0000", suffix: " 1765195200"},
		{prefix: "call ", phone: "+1 (555) 555-0100", suffix: " 1765195200123"},
		{prefix: "user_auth ", phone: "+1 555 555 0100", suffix: " 12345678901234567890"},
		{prefix: "to ", phone: "+1 555 555 0100", suffix: "x"},
	}
	for _, c := range cases {
		in := c.prefix + c.phone + c.suffix
		want := c.prefix + string(hasher.Token(LogIdKindPhone, []byte(c.phone), testingLogIdNow)) + c.suffix
		if got := string(hasher.Scrub([]byte(in), testingLogIdNow)); got != want {
			t.Errorf("Scrub(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

// A base64url JSON token of claims in the shape a JWT has: a header, the
// claims and a signature, each base64url, joined by dots. The signature is
// synthetic.
func testingJsonToken(claims string) string {
	encode := base64.RawURLEncoding.EncodeToString
	return encode([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + encode([]byte(claims)) + "." + encode([]byte("synthetic-signature-for-tests-01"))
}

// A base64url JSON token is hashed whole, in the contexts a line holds one:
// an onboarding link's token in a request path, a JWT as a bearer or in JSON
// or a query, one a sentence ends with, and a JWS longer than any other
// identifier. Its encoding hid the network id inside, and no shape matched it.
func TestLogIdHasherHashesABase64UrlJsonTokenWhole(t *testing.T) {
	hasher := testingLogIdHasher()
	id := "01234567-89ab-cdef-0123-456789abcdef"
	jwt := testingJsonToken(`{"network_id":"` + id + `","user_id":"` + id + `"}`)
	onboarding := strings.SplitN(testingJsonToken(`{"n":"`+id+`","s":"e1","e":1765195200}`), ".", 2)[1]
	encode := base64.RawURLEncoding.EncodeToString
	jws := encode([]byte(`{"alg":"ES256","x5c":["`+strings.Repeat("MIIBsynthetic", 400)+`"]}`)) + "." +
		encode([]byte(`{"appAccountToken":"`+id+`"}`)) + "." + encode([]byte("synthetic-signature-for-tests-01"))
	if len(jws) <= LogIdMaxTokenLength {
		t.Fatalf("the JWS is %d bytes, no longer than other identifiers", len(jws))
	}
	cases := []struct {
		prefix string
		token  string
		suffix string
	}{
		{prefix: "GET /onboarding/feedback/", token: onboarding, suffix: " HTTP/1.1"},
		{prefix: "Authorization: Bearer ", token: jwt, suffix: "\n"},
		{prefix: `{"by_jwt":"`, token: jwt, suffix: `"}`},
		{prefix: "/auth?token=", token: jwt, suffix: "&next=1"},
		{prefix: "verify failed for ", token: jwt, suffix: ". retrying"},
		{prefix: "signedTransactionInfo=", token: jws, suffix: "\n"},
		{prefix: "", token: jwt, suffix: ""},
	}
	for _, c := range cases {
		in := c.prefix + c.token + c.suffix
		want := c.prefix + string(hasher.Token(LogIdKindToken, []byte(c.token), testingLogIdNow)) + c.suffix
		if got := string(hasher.Scrub([]byte(in), testingLogIdNow)); got != want {
			t.Errorf("Scrub(%.80q...)\n got %.120q\nwant %.120q", in, got, want)
		}
	}
}

// Text that only looks like a token is left as written: "eyJ" inside a longer
// run of base64url, a run too short to hold an identifier, the prefix alone,
// and the prefix in another case.
func TestLogIdScrubKeepsTokenLookalikes(t *testing.T) {
	hasher := testingLogIdHasher()
	for _, line := range []string{
		"blob abceyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9 inside a run\n",
		"keyJar_eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9 after an underscore\n",
		"eyJ9 eyJhbGciOiJ. and the eyJ prefix\n",
		"EYJHBGCIOIJIUZI1NIISINR5CCI6IKPXVCJ9 upper case\n",
	} {
		if got := string(hasher.Scrub([]byte(line), testingLogIdNow)); got != line {
			t.Errorf("rewrote a lookalike\n got %q\nwant %q", got, line)
		}
	}
}

// A cut never splits a token, however long: LogIdSafeCut moves a cut inside
// one to its start, past the window it scans for the other shapes, and a
// forced flush (LogIdCarryStart) carries an unfinished token whole.
func TestLogIdSafeCutKeepsATokenWholeHoweverLong(t *testing.T) {
	hasher := testingLogIdHasher()
	token := testingJsonToken(`{"network_id":"01234567-89ab-cdef-0123-456789abcdef","note":"` + strings.Repeat("synthetic ", 200) + `"}`)
	prefix := "verify failed for "
	text := []byte(prefix + token + " after a retry\n")
	start := len(prefix)
	end := start + len(token)
	if len(token) <= 4*LogIdMaxTokenLength {
		t.Fatalf("the token is %d bytes, too short to reach past the window", len(token))
	}
	for _, offset := range []int{start + 1, start + LogIdMaxTokenLength/2, start + 2*LogIdMaxTokenLength, end - 1} {
		if cut := LogIdSafeCut(text, offset); cut != start {
			t.Errorf("a cut at %d moved to %d, want the token's start %d", offset, cut, start)
		}
	}
	for _, offset := range []int{start, end} {
		if cut := LogIdSafeCut(text, offset); cut != offset {
			t.Errorf("a cut at %d, which splits nothing, moved to %d", offset, cut)
		}
	}
	want := string(hasher.Scrub(text, testingLogIdNow))
	for flushEnd := start + 1; flushEnd <= len(text); flushEnd += 97 {
		cut := LogIdCarryStart(text[:flushEnd])
		if start < cut && cut < end {
			t.Fatalf("a flush after %d bytes cut the token at %d", flushEnd, cut)
		}
		joined := string(hasher.Scrub(text[:cut], testingLogIdNow)) + string(hasher.Scrub(text[cut:], testingLogIdNow))
		if joined != want {
			t.Fatalf("a flush after %d bytes cut at %d\n got %.120q\nwant %.120q", flushEnd, cut, joined, want)
		}
	}
}

// Visibly synthetic Monero and Zcash addresses: the shape of each, in base58
// or bech32 characters, with no valid checksum, so none is a wallet.
var (
	testingMoneroAddress           = "4A" + strings.Repeat("Syn7hetic", 11)[:93]
	testingMoneroSubaddress        = "8B" + strings.Repeat("Syn7hetic", 11)[:93]
	testingMoneroIntegratedAddress = "4L" + strings.Repeat("Syn7hetic", 12)[:104]
	testingMoneroStagenetAddress   = "5B" + strings.Repeat("Syn7hetic", 11)[:93]
	testingMoneroTestnetSubaddress = "BZ" + strings.Repeat("Syn7hetic", 11)[:93]
	testingZcashSproutAddress      = "zc" + strings.Repeat("Syn7hetic", 11)[:93]
	testingZcashTransparentAddress = "t1" + strings.Repeat("Syn7hetic", 4)[:33]
	testingZcashP2shAddress        = "t3" + strings.Repeat("Syn7hetic", 4)[:33]
	// lower case alone, with no digit after its prefix
	testingZcashTestnetTransparentAddress = "tm" + strings.Repeat("synthetic", 4)[:33]
	// bech32 characters only: no 1, b, i or o after the separator
	testingZcashSaplingAddress        = "zs1" + strings.Repeat("synthet", 11)[:75]
	testingZcashTestnetSaplingAddress = "ztestsapling1" + strings.Repeat("synthet", 11)[:75]
	testingZcashUnifiedAddress        = "u1" + strings.Repeat("synthet", 16)[:104]
	testingZcashLongUnifiedAddress    = "u1" + strings.Repeat("synthet", 31)[:211]
	testingZcashTestnetUnifiedAddress = "utest1" + strings.Repeat("synthet", 16)[:104]
	testingZcashTransparentUnified    = "tu1" + strings.Repeat("synthet", 10)[:67]
	testingZcashShieldedUnifiedTest   = "zutest1" + strings.Repeat("synthet", 16)[:104]
	testingZcashTexAddress            = "tex1" + strings.Repeat("synthet", 6)[:38]
)

// Monero addresses (standard, subaddress, integrated, and the test networks')
// and Zcash addresses (transparent, Sprout, Sapling, unified and TEX) become
// wallet tokens in the contexts a line holds them. Monero's were longer than
// any base58 run the scrubber took, and no bech32 part but Bitcoin's was
// known, so each passed as written.
func TestLogIdHasherHashesMoneroAndZcashAddresses(t *testing.T) {
	hasher := testingLogIdHasher()
	cases := []struct {
		prefix string
		value  string
		suffix string
	}{
		{prefix: "xmr payout to ", value: testingMoneroAddress, suffix: " confirmed"},
		{prefix: `{"address":"`, value: testingMoneroSubaddress, suffix: `"}`},
		{prefix: "integrated=", value: testingMoneroIntegratedAddress, suffix: ","},
		{prefix: "stagenet ", value: testingMoneroStagenetAddress, suffix: "\n"},
		{prefix: "testnet ", value: testingMoneroTestnetSubaddress, suffix: "."},
		{prefix: "sprout ", value: testingZcashSproutAddress, suffix: " funded"},
		{prefix: "zec to ", value: testingZcashTransparentAddress, suffix: " sent"},
		{prefix: "p2sh ", value: testingZcashP2shAddress, suffix: ""},
		{prefix: "faucet ", value: testingZcashTestnetTransparentAddress, suffix: " paid"},
		{prefix: "shielded to ", value: testingZcashSaplingAddress, suffix: " sent"},
		{prefix: "QR ", value: strings.ToUpper(testingZcashSaplingAddress), suffix: "\n"},
		{prefix: "testnet ", value: testingZcashTestnetSaplingAddress, suffix: ","},
		{prefix: "ua=", value: testingZcashUnifiedAddress, suffix: "&amount=1"},
		{prefix: "ua ", value: testingZcashLongUnifiedAddress, suffix: " (three receivers)"},
		{prefix: "", value: testingZcashTestnetUnifiedAddress, suffix: ""},
		{prefix: "revision 2 ", value: testingZcashTransparentUnified, suffix: " ok"},
		{prefix: "revision 2 testnet ", value: testingZcashShieldedUnifiedTest, suffix: " ok"},
		{prefix: "tex ", value: testingZcashTexAddress, suffix: " from binance"},
	}
	for _, c := range cases {
		in := c.prefix + c.value + c.suffix
		want := c.prefix + string(hasher.Token(LogIdKindWallet, []byte(c.value), testingLogIdNow)) + c.suffix
		if got := string(hasher.Scrub([]byte(in), testingLogIdNow)); got != want {
			t.Errorf("Scrub(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

// Runs that only look like a Monero or a Zcash address are left as written:
// a base58 run of a Monero length without a Monero prefix, or of a length
// next to one; bech32 runs one character short of or past a Zcash address's
// length; a Zcash part inside a word; and a transparent prefix on a run of
// another length.
func TestLogIdScrubKeepsMoneroAndZcashLookalikes(t *testing.T) {
	hasher := testingLogIdHasher()
	for _, line := range []string{
		"wrong prefix 3A" + strings.Repeat("Syn7hetic", 11)[:93] + "\n",
		"one long 4A" + strings.Repeat("Syn7hetic", 11)[:94] + "\n",
		"integrated prefix 8L" + strings.Repeat("Syn7hetic", 12)[:104] + "\n",
		"short zs1" + strings.Repeat("synthet", 11)[:74] + " and long zs1" + strings.Repeat("synthet", 11)[:76] + "\n",
		"short u1" + strings.Repeat("synthet", 10)[:66] + " and long u1" + strings.Repeat("synthet", 50)[:301] + "\n",
		"menu1" + strings.Repeat("synthet", 16)[:104] + " is a word\n",
		"short tex1" + strings.Repeat("synthet", 6)[:37] + " and long tex1" + strings.Repeat("synthet", 6)[:39] + "\n",
		"tm" + strings.Repeat("synthetic", 4)[:34] + " is too long\n",
		"zs1" + strings.Repeat("synthet", 11)[:40] + "b" + strings.Repeat("synthet", 11)[:34] + " holds a b\n",
	} {
		if got := string(hasher.Scrub([]byte(line), testingLogIdNow)); got != line {
			t.Errorf("rewrote a lookalike\n got %q\nwant %q", got, line)
		}
	}
}

// A phone number written without + becomes a phone token in the shapes only a
// phone number has: a North American number with its separators, with or
// without a leading 1, and an international number dialed with 00. Each used
// to pass as written, since the scrubber knew a phone only by its +.
func TestLogIdHasherHashesAFormattedPhoneWithoutPlus(t *testing.T) {
	hasher := testingLogIdHasher()
	cases := []struct {
		prefix string
		phone  string
		suffix string
	}{
		{prefix: "call ", phone: "(555) 555-0100", suffix: "."},
		{prefix: `"phone":"`, phone: "(555)555-0123", suffix: `"`},
		{prefix: "phone=", phone: "555-555-0100", suffix: ","},
		{prefix: "to ", phone: "555.555.0199", suffix: " sent"},
		{prefix: "", phone: "1-555-555-0100", suffix: ""},
		{prefix: "dial ", phone: "1 (555) 555-0100", suffix: " now"},
		{prefix: "dial ", phone: "1(555)555-0100", suffix: "\n"},
		{prefix: "dial ", phone: "1.555.555.0100", suffix: " now"},
		{prefix: "dial ", phone: "1 555-555-0100", suffix: " now"},
		{prefix: "(", phone: "555-555-0100", suffix: ")"},
		{prefix: "user_auth ", phone: "555-555-0100", suffix: " 1765195200123"},
		{prefix: "sms to ", phone: "00 44 20 7946 0958", suffix: " sent"},
		{prefix: "sms to ", phone: "0044 20 7946 0958", suffix: "\n"},
		{prefix: "sms to ", phone: "00-44-20-7946-0958", suffix: ";"},
		{prefix: "sms to ", phone: "00 1 555 555 0100", suffix: ""},
		{prefix: "verify ", phone: "00 44 20 7946 0958", suffix: " 1765195200123"},
		{prefix: "verify ", phone: "00 44 20 7946 0958", suffix: " 3times"},
	}
	for _, c := range cases {
		in := c.prefix + c.phone + c.suffix
		want := c.prefix + string(hasher.Token(LogIdKindPhone, []byte(c.phone), testingLogIdNow)) + c.suffix
		if got := string(hasher.Scrub([]byte(in), testingLogIdNow)); got != want {
			t.Errorf("Scrub(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

// Numbers that are not phone numbers are left exactly as written, whatever
// their digits: timestamps in seconds, milliseconds and RFC 3339, byte counts
// with and without thousands separators, ip:port, version and release
// strings, durations, dates, hex and MAC dumps, and the shapes a phone can
// have that ordinary numbers have too, which are deliberately not taken: a
// run of digits without separators, three numbers separated by spaces, a
// national number with a trunk 0 and a local number.
func TestLogIdScrubKeepsNumbersThatAreNoPhone(t *testing.T) {
	hasher := testingLogIdHasher()
	for _, line := range []string{
		"at 1765195200123 ms since 1765195200 and 1765195200123456789 ns\n",
		"release 1088438700 rollback 1087220180\n",
		"number 15555550100 and 5555550100 without separators\n",
		"at 2026-12-16T10:05:33.123Z and 2026-12-16 10:05:33.123456 +0000 UTC\n",
		"I1216 10:05:33.123456   4242 server.go:123] ready\n",
		"read 1048576 bytes, 1,048,576 bytes, 1 048 576 bytes, 1.048.576 bytes\n",
		"buffers 512 256 1024 and 555 555 0100\n",
		"peer 192.0.2.1:443 and 198.51.100.200:5555 and 203.0.113.10:10100 and [2001:db8::1]:8080\n",
		"version v1.2.3 2026.12.15-1088438700 go1.27.5 1.123.456 2026.12.8-123456789\n",
		"took 1m30.5s, 123.456ms, 1h2m3.004s, 555.123456ms\n",
		"date 2026-12-16 12/16/2026 20261216-100533 16.12.2026\n",
		"dump 00 44 20 79 46 09 58 12 34 and 00-44-20-79-46-09 and 00 00 00 01 23 45 6789\n",
		"trunk 020 7946 0958 and local 555-0100 and 0207 946 0958\n",
		"range 100-200-3000 and 155-555-0100 and 555-155-0100\n",
		"glued x555-555-0100 and 555-555-0100x and 555-555-01001 and 555-555-0100-2 and 1.555-555-0100.5\n",
		"mixed 555-555.0100 and 555.555-0100 and (555)-555-0100\n",
		"dotted 00.44.20.7946.0958 and mixed 00 44-20-7946-0958\n",
		"units 0044ms 20 7946 0958\n",
	} {
		if got := string(hasher.Scrub([]byte(line), testingLogIdNow)); got != line {
			t.Errorf("rewrote a number that is no phone\n got %q\nwant %q", got, line)
		}
	}
}

// Every shape but a token fits within LogIdMaxTokenLength, the most a stream
// carries at a forced flush (LogIdCarryStart): one longer could start before
// the carry and be cut.
func TestLogIdAddressShapesFitTheCarry(t *testing.T) {
	for _, hrp := range logBech32Hrps {
		if longest := len(hrp.hrp) + 1 + hrp.maxDataLength; LogIdMaxTokenLength < longest {
			t.Errorf("a %s address can be %d bytes, more than %d", hrp.hrp, longest, LogIdMaxTokenLength)
		}
	}
	for _, length := range []int{logBase58MaxLength, logBase58MoneroAddressLength, logBase58MoneroIntegratedAddressLength, logPhoneMaxLength} {
		if LogIdMaxTokenLength < length {
			t.Errorf("a shape can be %d bytes, more than %d", length, LogIdMaxTokenLength)
		}
	}
}

// A cut never splits a Monero or Zcash address or a phone written without +:
// wherever LogIdSafeCut is asked to cut, and wherever a forced flush falls
// (LogIdCarryStart), the two parts scrubbed apart read as the whole text
// scrubbed. Each text is longer than the carry, so the cut falls inside the
// identifier.
func TestLogIdSafeCutNeverSplitsAMoneroZcashOrFormattedPhone(t *testing.T) {
	hasher := testingLogIdHasher()
	filler := strings.Repeat("filler ", LogIdMaxTokenLength/len("filler ")+2)
	for _, identifier := range []string{
		testingMoneroAddress,
		testingMoneroIntegratedAddress,
		testingZcashSproutAddress,
		testingZcashTestnetTransparentAddress,
		testingZcashSaplingAddress,
		testingZcashLongUnifiedAddress,
		testingZcashShieldedUnifiedTest,
		testingZcashTexAddress,
		"(555) 555-0100",
		"1-555-555-0100",
		"1 (555) 555-0100",
		"00 44 20 7946 0958",
		"00 44 20 7946 0958 3",
	} {
		text := []byte(filler + identifier + " " + filler)
		want := string(hasher.Scrub(text, testingLogIdNow))
		if strings.Contains(want, identifier) {
			t.Fatalf("%q is not hashed in the whole text", identifier)
		}
		start := len(filler)
		end := start + len(identifier)
		for offset := 0; offset <= len(text); offset++ {
			cut := LogIdSafeCut(text, offset)
			if start < cut && cut < end {
				t.Fatalf("a cut at %d of %q moved to %d, inside it", offset, identifier, cut)
			}
			if joined := string(hasher.Scrub(text[:cut], testingLogIdNow)) + string(hasher.Scrub(text[cut:], testingLogIdNow)); joined != want {
				t.Fatalf("a cut at %d of %q moved to %d\n got %q\nwant %q", offset, identifier, cut, joined, want)
			}
		}
		for flushEnd := 1; flushEnd <= len(text); flushEnd++ {
			cut := LogIdCarryStart(text[:flushEnd])
			if joined := string(hasher.Scrub(text[:cut], testingLogIdNow)) + string(hasher.Scrub(text[cut:], testingLogIdNow)); joined != want {
				t.Fatalf("a flush after %d bytes of %q cut at %d\n got %q\nwant %q", flushEnd, identifier, cut, joined, want)
			}
		}
	}
}
