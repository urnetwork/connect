package connect

// Keyed hashing of identifiers in log text, so that no log line carries an
// unhashed identifier of a person or their device (owner 2026-12-08: "Make no
// logs true - logs should not include unhashed ids. We need to update this
// everywhere.").
//
// Identifiers are recognized by their shape at the boundary where text leaves
// a process or a device: the server's descriptor scrubber (server scrub.go),
// the server's copy of an uploaded log, and the sdk's log upload. Recognizing
// at the boundary rather than at each call site means a log line added later
// cannot leak an id by forgetting to hash it. The shapes:
//
//   - id: the canonical text form of Id, 8-4-4-4-12 hex digits in either case,
//     wherever it stands: its dashes fix its groups, so a hex digit touching
//     it, as an address glued on before or after it (`192.0.2.1<id>`,
//     `<id>192.0.2.1`), stays as text beside its token, and the address scrubs
//     start an address right after a token (server scrub_addrs.go, the lb's
//     nginx_log_scrub.go). Every network, user, client, device, provider,
//     contract and transfer id prints this way, and any other uuid in a line
//     is hashed with them.
//   - email: local@domain.tld, the local part at most 64 characters of
//     [A-Za-z0-9._%+-] and the top level domain a letter followed by letters,
//     digits or hyphens. A module version such as path@v1.2.3 and an address
//     literal such as user@192.0.2.1 are not emails by that rule.
//   - phone: + and a country code, then groups of digits with spaces, dashes
//     or parentheses between them, 8 to 15 digits in all: E.164 and the
//     international format user auth is stored in. The number ends at the
//     last group that keeps it to 15 digits, so a number after it, such as a
//     timestamp, never makes it fail to be one. Without +, only the shapes
//     no other number has (logFormattedPhoneSpans): a North American number
//     with its separators, (555) 555-0100, 555-555-0100, 555.555.0100 or
//     1-555-555-0100, and an international one dialed with 00 and spaces or
//     dashes, 00 44 20 7946 0958. A run of digits without separators is left
//     as written, since a timestamp, a count or a release number has the
//     same shape.
//   - wallet and chain: 0x and 40 hex digits (an EVM address) or 64 (a hash or
//     a 32-byte key, such as a coldkey); a base58 run of 32 to 90 characters
//     with a digit, a capital and a small letter (Solana addresses and payment
//     references, SS58 hotkeys and coldkeys, Zcash transparent addresses,
//     Solana signatures); a Monero address (95 base58 characters starting 4
//     or 8, an integrated one 106 starting 4, and the test networks'
//     prefixes) and a Zcash Sprout address (95 starting zc); and a bech32 or
//     bech32m address in one case: Bitcoin's, bc1 (tb1 or bcrt1 on a test
//     network) and 39 to 59 characters, and Zcash's Sapling (zs1), unified
//     (u1, and zu1 or tu1 from ZIP 316 revision 2) and TEX (tex1) addresses,
//     with their test networks' prefixes. Hex digests without 0x and commit
//     hashes have no capitals and survive, and so does a transaction id
//     written as bare hex (Bitcoin's, Monero's, Zcash's), which no shape can
//     tell from a sha256 digest.
//   - payment: a Stripe object id (cus_, sub_, cs_, pi_, in_, ch_ and the other
//     objects a payment or a customer has; never price_ or prod_), a Google
//     Play order id (GPA.) or purchase token, and an Apple transaction id (16
//     digits starting 1000000 or 2000000).
//   - token: a base64url JSON token, such as a JWT, a JWS or an onboarding
//     link's token: base64url segments joined by single dots, the first
//     starting eyJ (the base64 of `{"`) with no base64url character before it,
//     16 characters or more. Its encoding hides the ids it carries, so the
//     whole token is hashed, however long it is.
//
// Where two shapes overlap, the one found by the earlier recognizer
// (logIdRecognizers) wins: an id inside an email goes with the email, and any
// shape inside a token goes with the token.
//
// Each recognized value becomes a token. LogIdHasher's token is "h:" and the
// first 12 hex digits of an HMAC-SHA256 of the value under a period key, which
// is derived from the deployment's key (LogIdHashSettings) for each rotation
// period. One identifier reads as one token for a whole period, so a flow can
// still be followed through the logs, and operations can find the lines of an
// identifier they already know by computing its token with the same key
// (server bringyourctl `log id-hash`). Without a key nothing is hashed: every
// identifier is replaced by a fixed marker, so a missing key never logs a raw
// identifier.

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The kind of an identifier found in log text. It separates the hash inputs of
// different kinds and names the marker an identifier becomes without a key.
type LogIdKind string

const (
	LogIdKindId      LogIdKind = "id"
	LogIdKindEmail   LogIdKind = "email"
	LogIdKindPhone   LogIdKind = "phone"
	LogIdKindWallet  LogIdKind = "wallet"
	LogIdKindChain   LogIdKind = "chain"
	LogIdKindPayment LogIdKind = "payment"
	// A device share or adopt code: six bip39 words (server model newCode),
	// hashed in lower case joined by single spaces, as the server stores one.
	// No shape here finds one in text, where six short words are as often a
	// sentence; warp's lb finds them in nginx's request paths, joined as a
	// url joins them, and hashes them under this kind.
	LogIdKindCode LogIdKind = "code"
	// A base64url JSON token: a JWT, a JWS, or an onboarding link's token
	// (server onboarding SignToken). Its encoding hides the ids it carries,
	// so it is hashed whole, as written.
	LogIdKindToken LogIdKind = "token"
)

// The token format: "h:" and 12 lowercase hex digits, the first 48 bits of the
// hmac. 48 bits keep a collision between two of the distinct identifiers one
// period logs unlikely (about one in 500 for a million), and a collision only
// adds another identifier's lines to a search; it never hides one.
const (
	logIdTokenPrefix    = "h:"
	logIdTokenHexLength = 12
)

// Bounds of an email address as recognized in log text: the local part and the
// domain at most the lengths a deliverable address can have (RFC 5321).
const (
	logEmailMaxLocalLength  = 64
	logEmailMaxDomainLength = 253
)

// The longest run of bytes a recognized identifier but a token can span: an
// email of the longest local part and domain. A token (LogIdKindToken) can be
// longer, and LogIdSafeCut finds the start of one however long it is. A
// stream that holds back an incomplete identifier at a forced flush
// (LogIdCarryStart) holds back this much, or an unfinished token whole.
const LogIdMaxTokenLength = logEmailMaxLocalLength + 1 + logEmailMaxDomainLength

// The length of an id's canonical text form.
const logUuidLength = 36

// The derivation label of a period key, so a key used for anything else never
// yields these hashes.
const logIdPeriodKeyLabel = "urnetwork log id hash v1"

type LogIdHashSettings struct {
	// The deployment's secret, from its secret configuration (the server reads
	// vault log.yml). Empty means no key: identifiers are never hashed and each
	// is replaced by its kind's fixed marker, such as "[id]". Never logged.
	Key []byte
	// How long one period key lasts. Periods are counted from the Unix epoch in
	// UTC, so every process holding the key derives the same period key without
	// coordinating. One week by default: logs are kept 7 days, so the lines of
	// a known identifier anywhere in the retained window are found with at most
	// two tokens, while lines more than a period apart cannot be linked to one
	// identifier without the key. Non-positive: one period that never ends.
	RotationPeriod time.Duration
}

func DefaultLogIdHashSettings() *LogIdHashSettings {
	return &LogIdHashSettings{
		RotationPeriod: 7 * 24 * time.Hour,
	}
}

// Hashes identifiers in log text with a deployment key that rotates every
// period (LogIdHashSettings). Safe for concurrent use.
type LogIdHasher struct {
	key            []byte
	rotationPeriod time.Duration

	stateLock sync.Mutex
	// the period key of the period most recently hashed in, and its index
	periodKeyValid bool
	periodIndex    int64
	periodKey      []byte
}

func NewLogIdHasher(settings *LogIdHashSettings) *LogIdHasher {
	return &LogIdHasher{
		key:            bytes.Clone(settings.Key),
		rotationPeriod: settings.RotationPeriod,
	}
}

// Reports whether identifiers are hashed. Without a key each is replaced by a
// fixed marker instead.
func (self *LogIdHasher) HasKey() bool {
	return 0 < len(self.key)
}

// The rotation period the hasher was made with.
func (self *LogIdHasher) RotationPeriod() time.Duration {
	return self.rotationPeriod
}

// The start of the period now falls in. A token is the same for every instant
// of one period.
func (self *LogIdHasher) PeriodStart(now time.Time) time.Time {
	_, start := self.period(now)
	return start
}

// The index of the period now falls in, and the period's start.
func (self *LogIdHasher) period(now time.Time) (int64, time.Time) {
	if self.rotationPeriod <= 0 {
		return 0, time.Unix(0, 0).UTC()
	}
	nanos := now.UnixNano()
	periodNanos := int64(self.rotationPeriod)
	index := nanos / periodNanos
	if nanos < 0 && nanos%periodNanos != 0 {
		index -= 1
	}
	return index, time.Unix(0, index*periodNanos).UTC()
}

func (self *LogIdHasher) periodKeyAt(now time.Time) []byte {
	index, _ := self.period(now)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.periodKeyValid && self.periodIndex == index {
		return self.periodKey
	}
	// the rotation period is part of the input, so the same index under a
	// different period length never derives the same key
	var input [len(logIdPeriodKeyLabel) + 1 + 8 + 8]byte
	copy(input[:], logIdPeriodKeyLabel)
	binary.BigEndian.PutUint64(input[len(logIdPeriodKeyLabel)+1:], uint64(self.rotationPeriod))
	binary.BigEndian.PutUint64(input[len(logIdPeriodKeyLabel)+1+8:], uint64(index))
	mac := hmac.New(sha256.New, self.key)
	mac.Write(input[:])
	// a fresh slice each period: a caller may still hold the previous one
	self.periodKey = mac.Sum(nil)
	self.periodIndex = index
	self.periodKeyValid = true
	return self.periodKey
}

// The token for an identifier of kind with value (an id's 16 bytes, an email
// as written), at now. An email is compared without case. Without a key, the
// kind's marker.
func (self *LogIdHasher) Token(kind LogIdKind, value []byte, now time.Time) []byte {
	if !self.HasKey() {
		return []byte(logIdMarker(kind))
	}
	if kind == LogIdKindEmail {
		value = bytes.ToLower(value)
	}
	mac := hmac.New(sha256.New, self.periodKeyAt(now))
	mac.Write([]byte(kind))
	mac.Write([]byte{0})
	mac.Write(value)
	var sum [sha256.Size]byte
	digest := mac.Sum(sum[:0])
	token := make([]byte, len(logIdTokenPrefix)+logIdTokenHexLength)
	copy(token, logIdTokenPrefix)
	hex.Encode(token[len(logIdTokenPrefix):], digest[:logIdTokenHexLength/2])
	return token
}

// The token of an id, as a line that prints the id gets it.
func (self *LogIdHasher) HashId(id Id, now time.Time) string {
	return string(self.Token(LogIdKindId, id[:], now))
}

// The token of an email address, as a line that prints the address gets it.
// The address is compared without case and surrounding space. Any text is
// hashed, including text that is not a well formed address, so a caller can
// mask a value it knows to be an email without depending on its shape.
func (self *LogIdHasher) HashEmail(email string, now time.Time) string {
	return string(self.Token(LogIdKindEmail, []byte(strings.TrimSpace(email)), now))
}

// Replaces every identifier recognized in text with its token at now. The
// result can share text's storage when there is nothing to replace.
func (self *LogIdHasher) Scrub(text []byte, now time.Time) []byte {
	return ScrubLogIdsFunc(text, func(kind LogIdKind, value []byte) []byte {
		return self.Token(kind, value, now)
	})
}

// The marker an identifier of kind becomes when there is no key.
func logIdMarker(kind LogIdKind) string {
	return "[" + string(kind) + "]"
}

// Replaces every identifier recognized in text (the shapes in this file's
// header) with what token returns for its kind and value: an id's 16 bytes, or
// any other identifier as written. A token is never rescanned. The result can
// share text's storage when there is nothing to replace, and token must not
// retain value.
func ScrubLogIdsFunc(text []byte, token func(kind LogIdKind, value []byte) []byte) []byte {
	spans := logIdSpans(text)
	if len(spans) == 0 {
		return text
	}
	scrubbed := make([]byte, 0, len(text))
	copied := 0
	for _, span := range spans {
		scrubbed = append(scrubbed, text[copied:span.start]...)
		switch span.kind {
		case LogIdKindId:
			value, _ := logUuidAt(text, span.start, span.start)
			scrubbed = append(scrubbed, token(span.kind, value[:])...)
		default:
			scrubbed = append(scrubbed, token(span.kind, text[span.start:span.end])...)
		}
		copied = span.end
	}
	return append(scrubbed, text[copied:]...)
}

// Where a stream that has to forward part of an unfinished line (server
// scrub.go) can cut text without splitting an identifier: LogIdMaxTokenLength
// bytes from the end, which holds the beginning of any identifier that more
// text could still complete (a phone number has spaces in it, so no shorter
// run of identifier bytes can be trusted to), moved back to the start of any
// identifier text already holds that the cut would otherwise split, which for
// a token can be further back. Forward text[:cut] and keep the rest.
func LogIdCarryStart(text []byte) int {
	return LogIdSafeCut(text, max(0, len(text)-LogIdMaxTokenLength))
}

// offset, or the start of the identifier text holds across offset, so that
// neither text[:cut] nor text[cut:] holds part of an identifier.
func LogIdSafeCut(text []byte, offset int) int {
	// a token has no bound on its length, so its start can lie before the
	// window the other shapes are found in
	if start := logJsonTokenStartAcross(text, offset); start < offset {
		return start
	}
	// an identifier of any other shape across offset lies within this window
	low := max(0, offset-LogIdMaxTokenLength)
	if 0 < low && isLogBase64UrlByte(text[low-1]) && bytes.HasPrefix(text[low:], logJsonTokenPrefix) {
		// the byte before the window shows that the prefix at its start
		// starts no token
		low -= 1
	}
	high := min(len(text), offset+LogIdMaxTokenLength)
	for _, span := range logIdSpans(text[low:high]) {
		if low+span.start < offset && offset < low+span.end {
			return low + span.start
		}
	}
	return offset
}

// One identifier in text: text[start:end], of kind.
type logIdSpan struct {
	start int
	end   int
	kind  LogIdKind
}

// The recognizers, in priority order: where two spans overlap, the one found
// by the earlier recognizer is the identifier. Each returns its spans in order
// and disjoint, and its work: the bytes it examined, so a test can bound the
// work of a scan by the length of the text (TestLogIdScanWorkIsLinear).
var logIdRecognizers = []func(text []byte) ([]logIdSpan, int){
	logEmailSpans,
	logPlayPurchaseTokenSpans,
	logJsonTokenSpans,
	logStripeIdSpans,
	logPlayOrderIdSpans,
	logHexChainSpans,
	logUuidSpans,
	logBech32AddressSpans,
	logBase58Spans,
	logPhoneSpans,
	logFormattedPhoneSpans,
	logAppleTransactionIdSpans,
}

// The identifiers in text, in order and disjoint. Nil when there are none.
func logIdSpans(text []byte) []logIdSpan {
	spans, _ := scanLogIdSpans(text)
	return spans
}

// logIdSpans, and the work of the scan: the bytes the recognizers examined and
// the spans merged.
//
// Each recognizer's spans are in order and disjoint, and so are the spans kept
// so far, so one pass over both merges them: a found span is kept unless it
// overlaps the first kept span that ends after it starts.
func scanLogIdSpans(text []byte) ([]logIdSpan, int) {
	var spans []logIdSpan
	work := 0
	for _, recognize := range logIdRecognizers {
		found, recognizeWork := recognize(text)
		work += recognizeWork
		if len(found) == 0 {
			continue
		}
		if len(spans) == 0 {
			spans = found
			continue
		}
		work += len(spans) + len(found)
		merged := make([]logIdSpan, 0, len(spans)+len(found))
		i := 0
		for _, span := range found {
			for i < len(spans) && spans[i].end <= span.start {
				merged = append(merged, spans[i])
				i += 1
			}
			if i < len(spans) && spans[i].start < span.end {
				// an earlier recognizer's identifier holds this one's text
				continue
			}
			merged = append(merged, span)
		}
		spans = append(merged, spans[i:]...)
	}
	return spans, work
}

// Every id in text, in order.
func logUuidSpans(text []byte) ([]logIdSpan, int) {
	var spans []logIdSpan
	work := 0
	// no id starts before floor
	floor := 0
	searchFrom := 0
	for searchFrom < len(text) {
		i := bytes.IndexByte(text[searchFrom:], '-')
		if i < 0 {
			work += len(text) - searchFrom
			break
		}
		work += i + 1
		// an id's first dash follows its first 8 digits
		start := searchFrom + i - 8
		_, ok, uuidWork := logUuidAtWork(text, floor, start)
		work += uuidWork
		if !ok {
			searchFrom += i + 1
			continue
		}
		spans = append(spans, logIdSpan{start: start, end: start + logUuidLength, kind: LogIdKindId})
		floor = start + logUuidLength
		searchFrom = floor
	}
	return spans, work
}

// Every email in text, in order.
func logEmailSpans(text []byte) ([]logIdSpan, int) {
	var spans []logIdSpan
	work := 0
	// no email starts before floor
	floor := 0
	searchFrom := 0
	for searchFrom < len(text) {
		i := bytes.IndexByte(text[searchFrom:], '@')
		if i < 0 {
			work += len(text) - searchFrom
			break
		}
		work += i + 1
		at := searchFrom + i
		start, end, ok, emailWork := logEmailSpan(text, floor, at)
		work += emailWork
		if !ok {
			searchFrom = at + 1
			continue
		}
		spans = append(spans, logIdSpan{start: start, end: end, kind: LogIdKindEmail})
		floor = end
		searchFrom = end
	}
	return spans, work
}

// The bounds of the email whose @ is at, with its local part starting no
// earlier than floor, and the bytes examined to find them.
func logEmailSpan(text []byte, floor int, at int) (int, int, bool, int) {
	work := 0
	start := at
	for floor < start && at-start < logEmailMaxLocalLength && isLogEmailLocalByte(text[start-1]) {
		start -= 1
	}
	work += at - start + 1
	// a local part neither starts nor ends with a dot
	for start < at && text[start] == '.' {
		start += 1
	}
	if start == at || text[at-1] == '.' {
		return 0, 0, false, work
	}

	end := at + 1
	for end < len(text) && end-(at+1) < logEmailMaxDomainLength && isLogEmailDomainByte(text[end]) {
		end += 1
	}
	// the scan, and the searches of the domain below
	work += 3 * (end - at)
	// punctuation that ends a sentence or a list is not part of the domain
	for at+1 < end && (text[end-1] == '.' || text[end-1] == '-') {
		end -= 1
	}
	domain := text[at+1 : end]
	lastDot := bytes.LastIndexByte(domain, '.')
	if lastDot <= 0 || bytes.Contains(domain, []byte("..")) {
		return 0, 0, false, work
	}
	topLevel := domain[lastDot+1:]
	if len(topLevel) < 2 || !isLogAsciiLetter(topLevel[0]) {
		return 0, 0, false, work
	}
	return start, end, true, work
}

func isLogEmailLocalByte(b byte) bool {
	switch {
	case isLogAsciiLetter(b), '0' <= b && b <= '9':
		return true
	case b == '.', b == '_', b == '%', b == '+', b == '-':
		return true
	}
	return false
}

func isLogEmailDomainByte(b byte) bool {
	return isLogAsciiLetter(b) || '0' <= b && b <= '9' || b == '.' || b == '-'
}

func isLogAsciiLetter(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

func isLogHexByte(b byte) bool {
	return '0' <= b && b <= '9' || 'a' <= b && b <= 'f' || 'A' <= b && b <= 'F'
}

// Bounds of the shapes recognized beside ids and emails (this file's header).
// They are facts of the formats, not tunables.
const (
	// a Play purchase token is about 150 characters; 40 keeps a bare "AO-J1O"
	// in other text from counting as one
	logPlayTokenMinLength = 40
	// a Stripe object id after its prefix: 14 to 24 characters of base62
	logStripeIdMinLength = 10
	// base58 addresses are 32 to 48 characters, signatures 86 to 88
	logBase58MinLength = 32
	logBase58MaxLength = 90
	// a base58 run longer than this is a signature, not an address
	logBase58MaxWalletLength = 50
	// a Monero standard address or subaddress, and a Zcash Sprout address
	logBase58MoneroAddressLength = 95
	// a Monero integrated address: a standard address and an 8-byte payment id
	logBase58MoneroIntegratedAddressLength = 106
	// a Zcash transparent address, t1 or t3 (tm or t2 on testnet)
	logBase58ZcashTransparentLength = 35
	// E.164: a country code and at most 15 digits; 8 keeps short counts and
	// offsets such as +0100 out
	logPhoneMinDigits = 8
	logPhoneMaxDigits = 15
	// the longest a phone's text runs with its spaces, dashes and parentheses
	logPhoneMaxLength = 24
	// an Apple transaction id: 16 digits starting 1000000 or 2000000
	logAppleTransactionIdLength = 16
	// the shortest base64url JSON token that can hold an identifier: an
	// object of one short email, {"e":"a@b.co"}, is 19 characters
	logJsonTokenMinLength = 16
	// a bech32 Bitcoin address after its separator: a witness version, the
	// program (32 characters for 20 bytes, 52 for 32) and a 6 character
	// checksum
	logBech32BitcoinMinDataLength = 39
	logBech32BitcoinMaxDataLength = 59
	// a Zcash Sapling address after its separator: 43 bytes (69 characters)
	// and the checksum
	logBech32SaplingDataLength = 75
	// a Zcash unified address after its separator (ZIP 316): at least 38
	// bytes (61 characters) and the checksum. One with every receiver known
	// now (Orchard, Sapling and transparent) is 211 characters; metadata and
	// receivers a later revision defines make one longer, and 300 keeps the
	// longest within LogIdMaxTokenLength with its human readable part
	logBech32UnifiedMinDataLength = 67
	logBech32UnifiedMaxDataLength = 300
	// a Zcash TEX address after its separator (ZIP 320): 20 bytes (32
	// characters) and the checksum
	logBech32TexDataLength = 38
)

// The start of a base64url JSON token: the base64 of `{"`, which every JSON
// object with a member starts with.
var logJsonTokenPrefix = []byte("eyJ")

// The human readable part of a bech32 or bech32m address, and how many data
// characters follow its separator.
type logBech32Hrp struct {
	hrp           []byte
	minDataLength int
	maxDataLength int
}

// The human readable parts of the bech32 and bech32m addresses recognized, on
// mainnet, testnet and regtest: Bitcoin's, and Zcash's Sapling, unified (u,
// and zu and tu from ZIP 316 revision 2) and TEX addresses. Where one is the
// end of another (utest of zutest), the longer is the address's.
var logBech32Hrps = []logBech32Hrp{
	{hrp: []byte("bc"), minDataLength: logBech32BitcoinMinDataLength, maxDataLength: logBech32BitcoinMaxDataLength},
	{hrp: []byte("tb"), minDataLength: logBech32BitcoinMinDataLength, maxDataLength: logBech32BitcoinMaxDataLength},
	{hrp: []byte("bcrt"), minDataLength: logBech32BitcoinMinDataLength, maxDataLength: logBech32BitcoinMaxDataLength},
	{hrp: []byte("zs"), minDataLength: logBech32SaplingDataLength, maxDataLength: logBech32SaplingDataLength},
	{hrp: []byte("ztestsapling"), minDataLength: logBech32SaplingDataLength, maxDataLength: logBech32SaplingDataLength},
	{hrp: []byte("zregtestsapling"), minDataLength: logBech32SaplingDataLength, maxDataLength: logBech32SaplingDataLength},
	{hrp: []byte("u"), minDataLength: logBech32UnifiedMinDataLength, maxDataLength: logBech32UnifiedMaxDataLength},
	{hrp: []byte("utest"), minDataLength: logBech32UnifiedMinDataLength, maxDataLength: logBech32UnifiedMaxDataLength},
	{hrp: []byte("uregtest"), minDataLength: logBech32UnifiedMinDataLength, maxDataLength: logBech32UnifiedMaxDataLength},
	{hrp: []byte("zu"), minDataLength: logBech32UnifiedMinDataLength, maxDataLength: logBech32UnifiedMaxDataLength},
	{hrp: []byte("zutest"), minDataLength: logBech32UnifiedMinDataLength, maxDataLength: logBech32UnifiedMaxDataLength},
	{hrp: []byte("tu"), minDataLength: logBech32UnifiedMinDataLength, maxDataLength: logBech32UnifiedMaxDataLength},
	{hrp: []byte("tutest"), minDataLength: logBech32UnifiedMinDataLength, maxDataLength: logBech32UnifiedMaxDataLength},
	{hrp: []byte("tex"), minDataLength: logBech32TexDataLength, maxDataLength: logBech32TexDataLength},
	{hrp: []byte("textest"), minDataLength: logBech32TexDataLength, maxDataLength: logBech32TexDataLength},
}

// The prefixes of the Stripe objects that a payment or a customer has. The
// catalog's objects (price_, prod_, coupon_, promo_) name no one and are left
// as written.
// Made on first use, not at init, which has a budget in the phones' network extension. Read-only once returned.
var logStripeIdPrefixes = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"acct": true, "ba": true, "card": true, "ch": true, "cn": true, "cs": true,
		"cus": true, "dp": true, "evt": true, "ii": true, "il": true, "in": true,
		"li": true, "pi": true, "pm": true, "po": true, "py": true, "pyr": true,
		"re": true, "req": true, "seti": true, "si": true, "src": true, "sub": true,
		"tr": true, "txn": true,
	}
})

func isLogAlnumByte(b byte) bool {
	return isLogAsciiLetter(b) || '0' <= b && b <= '9'
}

func isLogDigitByte(b byte) bool {
	return '0' <= b && b <= '9'
}

// Reports whether text[start:end] stands apart from the word around it: no
// letter, digit or underscore touches it on either side.
func logStandsApart(text []byte, start int, end int) bool {
	if 0 < start && (isLogAlnumByte(text[start-1]) || text[start-1] == '_') {
		return false
	}
	if end < len(text) && (isLogAlnumByte(text[end]) || text[end] == '_') {
		return false
	}
	return true
}

// Every Google Play purchase token in text: an opaque run of letters, digits,
// dots, dashes and underscores holding "AO-J1O", as Play mints them.
func logPlayPurchaseTokenSpans(text []byte) ([]logIdSpan, int) {
	var spans []logIdSpan
	work := 0
	marker := []byte("AO-J1O")
	floor := 0
	searchFrom := 0
	for searchFrom < len(text) {
		i := bytes.Index(text[searchFrom:], marker)
		if i < 0 {
			work += len(text) - searchFrom
			break
		}
		work += i + len(marker)
		at := searchFrom + i
		isTokenByte := func(b byte) bool {
			return isLogAlnumByte(b) || b == '.' || b == '-' || b == '_'
		}
		start := at
		for floor < start && isTokenByte(text[start-1]) {
			start -= 1
		}
		end := at + len(marker)
		for end < len(text) && isTokenByte(text[end]) {
			end += 1
		}
		work += end - start
		// every marker in this run has the same run around it, so a run that
		// is not a token is passed whole: each byte is examined once
		floor = end
		searchFrom = end
		if end-start < logPlayTokenMinLength || LogIdMaxTokenLength < end-start {
			continue
		}
		spans = append(spans, logIdSpan{start: start, end: end, kind: LogIdKindPayment})
	}
	return spans, work
}

func isLogBase64UrlByte(b byte) bool {
	return isLogAlnumByte(b) || b == '-' || b == '_'
}

// Every base64url JSON token in text: base64url segments joined by single
// dots, the first starting logJsonTokenPrefix with no base64url byte before
// it, logJsonTokenMinLength bytes or more, and no bound on its length. JWTs,
// JWSs and the onboarding links' tokens (server onboarding SignToken) have
// this shape.
func logJsonTokenSpans(text []byte) ([]logIdSpan, int) {
	var spans []logIdSpan
	work := 0
	searchFrom := 0
	for searchFrom < len(text) {
		i := bytes.Index(text[searchFrom:], logJsonTokenPrefix)
		if i < 0 {
			work += len(text) - searchFrom
			break
		}
		work += i + len(logJsonTokenPrefix)
		start := searchFrom + i
		searchFrom = start + len(logJsonTokenPrefix)
		if 0 < start && isLogBase64UrlByte(text[start-1]) {
			// inside a longer run, which starts no token here
			continue
		}
		end := searchFrom
		for end < len(text) {
			if isLogBase64UrlByte(text[end]) {
				end += 1
			} else if text[end] == '.' && end+1 < len(text) && isLogBase64UrlByte(text[end+1]) {
				end += 2
			} else {
				break
			}
		}
		work += end - searchFrom
		searchFrom = end
		if end-start < logJsonTokenMinLength {
			continue
		}
		spans = append(spans, logIdSpan{start: start, end: end, kind: LogIdKindToken})
	}
	return spans, work
}

// The start of the token that holds both text[offset-1] and text[offset], or
// offset when no token does. A token has no bound on its length, so this scans
// the whole run of base64url bytes and dots around offset, which no byte of a
// token borders: the run is all of the text a scan of the whole text sees a
// token in.
func logJsonTokenStartAcross(text []byte, offset int) int {
	isRunByte := func(b byte) bool {
		return isLogBase64UrlByte(b) || b == '.'
	}
	if offset <= 0 || len(text) <= offset || !isRunByte(text[offset-1]) || !isRunByte(text[offset]) {
		return offset
	}
	start := offset - 1
	for 0 < start && isRunByte(text[start-1]) {
		start -= 1
	}
	end := offset + 1
	for end < len(text) && isRunByte(text[end]) {
		end += 1
	}
	spans, _ := logJsonTokenSpans(text[start:end])
	for _, span := range spans {
		if start+span.start < offset && offset < start+span.end {
			return start + span.start
		}
	}
	return offset
}

// Every Stripe object id in text that a payment or a customer has
// (logStripeIdPrefixes), with its test_ or live_ mode when it has one.
func logStripeIdSpans(text []byte) ([]logIdSpan, int) {
	var spans []logIdSpan
	work := 0
	searchFrom := 0
	for searchFrom < len(text) {
		i := bytes.IndexByte(text[searchFrom:], '_')
		if i < 0 {
			work += len(text) - searchFrom
			break
		}
		work += i + 1
		underscore := searchFrom + i
		searchFrom = underscore + 1
		start := underscore
		for 0 < start && 'a' <= text[start-1] && text[start-1] <= 'z' {
			start -= 1
		}
		// the scan back, and the prefix's lookup
		work += 2 * (underscore - start)
		if start == underscore || 0 < start && (isLogAlnumByte(text[start-1]) || text[start-1] == '_') {
			continue
		}
		if !logStripeIdPrefixes()[string(text[start:underscore])] {
			continue
		}
		idStart := underscore + 1
		for _, mode := range []string{"test_", "live_"} {
			if bytes.HasPrefix(text[idStart:], []byte(mode)) {
				idStart += len(mode)
				break
			}
		}
		end := idStart
		hasDigitOrCapital := false
		for end < len(text) && isLogAlnumByte(text[end]) {
			if isLogDigitByte(text[end]) || 'A' <= text[end] && text[end] <= 'Z' {
				hasDigitOrCapital = true
			}
			end += 1
		}
		work += end - underscore
		// a word in snake case, such as in_progress, is no id
		if end-idStart < logStripeIdMinLength || !hasDigitOrCapital || end < len(text) && text[end] == '_' {
			continue
		}
		spans = append(spans, logIdSpan{start: start, end: end, kind: LogIdKindPayment})
		searchFrom = end
	}
	return spans, work
}

// Every Google Play order id in text: GPA.dddd-dddd-dddd-ddddd, with the
// ..n of a renewal when it has one.
func logPlayOrderIdSpans(text []byte) ([]logIdSpan, int) {
	var spans []logIdSpan
	work := 0
	marker := []byte("GPA.")
	searchFrom := 0
	for searchFrom < len(text) {
		i := bytes.Index(text[searchFrom:], marker)
		if i < 0 {
			work += len(text) - searchFrom
			break
		}
		work += i + len(marker)
		start := searchFrom + i
		searchFrom = start + len(marker)
		end := start + len(marker)
		ok := true
		for group, groupLength := range []int{4, 4, 4, 5} {
			if 0 < group {
				if len(text) <= end || text[end] != '-' {
					ok = false
					break
				}
				end += 1
			}
			for n := 0; n < groupLength; n += 1 {
				if len(text) <= end || !isLogDigitByte(text[end]) {
					ok = false
					break
				}
				end += 1
			}
			if !ok {
				break
			}
		}
		if !ok {
			continue
		}
		if bytes.HasPrefix(text[end:], []byte("..")) && end+2 < len(text) && isLogDigitByte(text[end+2]) {
			end += 2
			for end < len(text) && isLogDigitByte(text[end]) {
				end += 1
			}
		}
		work += end - start
		if !logStandsApart(text, start, end) {
			continue
		}
		spans = append(spans, logIdSpan{start: start, end: end, kind: LogIdKindPayment})
		searchFrom = end
	}
	return spans, work
}

// Every 0x hex value in text of 40 digits (an EVM address) or 64 (a hash, or
// a 32-byte key such as a coldkey).
func logHexChainSpans(text []byte) ([]logIdSpan, int) {
	var spans []logIdSpan
	work := 0
	marker := []byte("0x")
	searchFrom := 0
	for searchFrom < len(text) {
		i := bytes.Index(text[searchFrom:], marker)
		if i < 0 {
			work += len(text) - searchFrom
			break
		}
		start := searchFrom + i
		end := start + len(marker)
		for end < len(text) && isLogHexByte(text[end]) {
			end += 1
		}
		work += end - searchFrom
		searchFrom = max(end, start+1)
		digits := end - start - len(marker)
		if digits != 40 && digits != 64 || !logStandsApart(text, start, end) {
			continue
		}
		kind := LogIdKindChain
		if digits == 40 {
			kind = LogIdKindWallet
		}
		spans = append(spans, logIdSpan{start: start, end: end, kind: kind})
	}
	return spans, work
}

// Whether b is a bech32 data character in the given case: a digit but 1, or a
// letter but b, i and o.
func isLogBech32Byte(b byte, upper bool) bool {
	switch {
	case '0' <= b && b <= '9':
		return b != '1'
	case upper && 'A' <= b && b <= 'Z':
		return b != 'B' && b != 'I' && b != 'O'
	case !upper && 'a' <= b && b <= 'z':
		return b != 'b' && b != 'i' && b != 'o'
	}
	return false
}

// Every bech32 or bech32m address in text, standing apart: a human readable
// part of logBech32Hrps, the separator 1, and as many data characters as an
// address with that part has, all in the case of the first. The checksum is
// not checked: no other text has these lengths of bech32 characters after one
// of these parts.
func logBech32AddressSpans(text []byte) ([]logIdSpan, int) {
	var spans []logIdSpan
	work := 0
	searchFrom := 0
	for searchFrom < len(text) {
		i := bytes.IndexByte(text[searchFrom:], '1')
		if i < 0 {
			work += len(text) - searchFrom
			break
		}
		work += i + 1
		separator := searchFrom + i
		searchFrom = separator + 1
		start := -1
		var match logBech32Hrp
		for _, hrp := range logBech32Hrps {
			hrpStart := separator - len(hrp.hrp)
			if hrpStart < 0 || 0 <= start && start <= hrpStart {
				continue
			}
			if bytes.EqualFold(text[hrpStart:separator], hrp.hrp) {
				start = hrpStart
				match = hrp
			}
		}
		if start < 0 {
			continue
		}
		upper := 'A' <= text[start] && text[start] <= 'Z'
		sameCase := true
		for _, b := range text[start:separator] {
			sameCase = sameCase && upper == ('A' <= b && b <= 'Z')
		}
		end := searchFrom
		for end < len(text) && isLogBech32Byte(text[end], upper) {
			end += 1
		}
		work += separator - start + end - searchFrom
		searchFrom = end
		dataLength := end - separator - 1
		if !sameCase || dataLength < match.minDataLength || match.maxDataLength < dataLength || !logStandsApart(text, start, end) {
			continue
		}
		spans = append(spans, logIdSpan{start: start, end: end, kind: LogIdKindWallet})
	}
	return spans, work
}

// Every base58 run in text of logBase58MinLength to logBase58MaxLength
// characters that has a digit, a capital and a small letter: a Solana address
// or payment reference, an SS58 key, a Zcash transparent address, or (longer)
// a Solana signature. Two longer lengths are addresses when they start as one
// does: 95 characters starting 4 or 8 (on stagenet 5 or 7, on testnet 9 or B)
// is a Monero standard address or subaddress, and starting zc (zt on testnet)
// a Zcash Sprout address; and 106 starting 4 (5, A) is a Monero integrated
// address. Monero's base58 has Bitcoin's alphabet. A Zcash transparent
// address, 35 characters starting t1 or t3 (tm or t2), needs no capital or
// digit of its own: about one tm address in 260 has no digit.
func logBase58Spans(text []byte) ([]logIdSpan, int) {
	if len(text) < logBase58MinLength {
		return nil, 0
	}
	var spans []logIdSpan
	work := len(text)
	i := 0
	for i < len(text) {
		if !isLogAlnumByte(text[i]) {
			i += 1
			continue
		}
		start := i
		for i < len(text) && isLogAlnumByte(text[i]) {
			i += 1
		}
		run := text[start:i]
		switch {
		case len(run) == logBase58MoneroAddressLength:
			if !bytes.ContainsAny(run[:1], "4857B9") && !bytes.HasPrefix(run, []byte("zc")) && !bytes.HasPrefix(run, []byte("zt")) {
				continue
			}
		case len(run) == logBase58MoneroIntegratedAddressLength:
			if !bytes.ContainsAny(run[:1], "45A") {
				continue
			}
		case len(run) < logBase58MinLength, logBase58MaxLength < len(run):
			continue
		}
		zcashTransparent := len(run) == logBase58ZcashTransparentLength && run[0] == 't' && bytes.ContainsAny(run[1:2], "13m2")
		work += i - start
		hasDigit := false
		hasCapital := false
		hasSmall := false
		base58 := true
		for _, b := range text[start:i] {
			switch {
			case '1' <= b && b <= '9':
				hasDigit = true
			case 'A' <= b && b <= 'Z' && b != 'I' && b != 'O':
				hasCapital = true
			case 'a' <= b && b <= 'z' && b != 'l':
				hasSmall = true
			default:
				base58 = false
			}
		}
		if !base58 || !zcashTransparent && (!hasDigit || !hasCapital || !hasSmall) {
			continue
		}
		kind := LogIdKindWallet
		if logBase58MaxWalletLength < len(run) && len(run) <= logBase58MaxLength {
			kind = LogIdKindChain
		}
		spans = append(spans, logIdSpan{start: start, end: i, kind: kind})
	}
	return spans, work
}

// Every phone number in text written with its country code: + and groups of
// digits, with spaces, dashes or parentheses between them. The number ends at
// the last group that keeps it to logPhoneMaxDigits digits and within
// logPhoneMaxLength bytes, so a timestamp or a count after it is neither taken
// in nor makes the number fail to be one. A first group of logPhoneMinDigits
// or more is a number written without spaces, complete in that group. A first
// group that runs into a word is a count with its unit, such as +86400000ms,
// and no number; a later one is taken whole and ends the number.
func logPhoneSpans(text []byte) ([]logIdSpan, int) {
	var spans []logIdSpan
	work := 0
	searchFrom := 0
	for searchFrom < len(text) {
		i := bytes.IndexByte(text[searchFrom:], '+')
		if i < 0 {
			work += len(text) - searchFrom
			break
		}
		work += i + 1
		start := searchFrom + i
		searchFrom = start + 1
		if 0 < start && (isLogAlnumByte(text[start-1]) || text[start-1] == '+') {
			continue
		}
		digits := 0
		end := start
		j := start + 1
		for {
			groupStart := j
			for j < len(text) && j-start <= logPhoneMaxLength && isLogDigitByte(text[j]) {
				j += 1
			}
			work += j - groupStart + 1
			groupDigits := j - groupStart
			if groupDigits == 0 || logPhoneMaxDigits < digits+groupDigits {
				break
			}
			if j < len(text) && isLogDigitByte(text[j]) {
				// the group runs past the longest phone
				break
			}
			intoWord := j < len(text) && (isLogAsciiLetter(text[j]) || text[j] == '_')
			if intoWord && digits == 0 {
				break
			}
			digits += groupDigits
			end = j
			if intoWord || digits == groupDigits && logPhoneMinDigits <= digits {
				break
			}
			separatorStart := j
			for j < len(text) && j-start <= logPhoneMaxLength && isLogPhoneSeparatorByte(text[j]) {
				j += 1
			}
			work += j - separatorStart
			if j == separatorStart || len(text) <= j || !isLogDigitByte(text[j]) {
				break
			}
		}
		if digits < logPhoneMinDigits {
			continue
		}
		spans = append(spans, logIdSpan{start: start, end: end, kind: LogIdKindPhone})
		searchFrom = end
	}
	return spans, work
}

func isLogPhoneSeparatorByte(b byte) bool {
	return b == ' ' || b == '-' || b == '(' || b == ')'
}

// Every phone number in text written without + in a shape only a phone number
// has, standing apart from any digit, letter, dot, dash or + before it and any
// digit, letter, or dot or dash and digit after it:
//
//   - a North American number with its separators: 555-555-0100 or
//     555.555.0100 (one separator throughout), or (555) 555-0100, each with a
//     leading 1 when it has one (1-555-555-0100, 1 (555) 555-0100). The area
//     code and the exchange start 2 to 9, as they do in every such number.
//   - an international number dialed with 00: 00 44 20 7946 0958,
//     0044 20 7946 0958 or with dashes, at least two separators of one kind
//     and logPhoneMinDigits to logPhoneMaxDigits digits after the 00, a
//     country code that does not start with 0, and a group of three digits
//     or more. The number ends at the last group that keeps it to
//     logPhoneMaxDigits digits and within logPhoneMaxLength bytes, as one
//     written with + does (logPhoneSpans).
//
// Everything else stays as written, so that ordinary numbers are never hashed,
// which would ruin the logs: a run of digits without separators (15555550100)
// is a timestamp (10 digits in seconds, 13 in milliseconds), a byte count, a
// port or a release number (10 digits) as often as a phone, and no shape tells
// them apart; three numbers separated by spaces alone (555 555 0100) are as
// often three counts (512 256 1024); a group of two digits throughout after
// 00 is a hex or a MAC address dump (00 44 20 79 46 09); a dotted 00 number
// is a version; and a national number with a trunk 0 (020 7946 0958) or a
// local one (555-0100) is a pair or a triple of counts.
func logFormattedPhoneSpans(text []byte) ([]logIdSpan, int) {
	var spans []logIdSpan
	work := len(text)
	i := 0
	for i < len(text) {
		if !isLogDigitByte(text[i]) && text[i] != '(' {
			i += 1
			continue
		}
		if 0 < i && (isLogAlnumByte(text[i-1]) || text[i-1] == '_' || text[i-1] == '.' || text[i-1] == '-' || text[i-1] == '+') {
			// no phone starts inside a word or a longer number: pass the
			// parenthesis, whose digits can still start one, or the run
			if text[i] == '(' {
				i += 1
				continue
			}
			for i < len(text) && isLogDigitByte(text[i]) {
				i += 1
			}
			continue
		}
		end, phoneWork := logFormattedPhoneEnd(text, i)
		work += phoneWork
		if 0 < end {
			spans = append(spans, logIdSpan{start: i, end: end, kind: LogIdKindPhone})
			i = end
			continue
		}
		if text[i] == '(' {
			// the digits after it can still start a phone: (555-555-0100)
			i += 1
			continue
		}
		for i < len(text) && isLogDigitByte(text[i]) {
			i += 1
		}
	}
	return spans, work
}

// The end of the phone number written without + (logFormattedPhoneSpans) that
// starts at start, or 0 when none does, and the bytes examined.
func logFormattedPhoneEnd(text []byte, start int) (int, int) {
	work := 0
	digitsAt := func(at int, n int) bool {
		if at < 0 || len(text) < at+n {
			return false
		}
		for _, b := range text[at : at+n] {
			work += 1
			if !isLogDigitByte(b) {
				return false
			}
		}
		return true
	}
	byteAt := func(at int) byte {
		if at < len(text) {
			work += 1
			return text[at]
		}
		return 0
	}
	// the area code or the exchange: three digits, the first 2 to 9
	nanpGroupAt := func(at int) bool {
		return digitsAt(at, 3) && '2' <= text[at]
	}
	// 555-555-0100, or 555.555.0100; separator 0 takes either
	nanpDashedEnd := func(at int, separator byte) int {
		s := byteAt(at + 3)
		if !nanpGroupAt(at) || s != '-' && s != '.' || separator != 0 && s != separator {
			return 0
		}
		if !nanpGroupAt(at+4) || byteAt(at+7) != s || !digitsAt(at+8, 4) {
			return 0
		}
		return at + 12
	}
	// (555) 555-0100, or (555)555.0100
	nanpParenthesizedEnd := func(at int) int {
		if byteAt(at) != '(' || !nanpGroupAt(at+1) || byteAt(at+4) != ')' {
			return 0
		}
		exchange := at + 5
		if byteAt(exchange) == ' ' {
			exchange += 1
		}
		s := byteAt(exchange + 3)
		if !nanpGroupAt(exchange) || s != '-' && s != '.' || !digitsAt(exchange+4, 4) {
			return 0
		}
		return exchange + 8
	}
	// 00 44 20 7946 0958, 0044 20 7946 0958, or with dashes
	internationalEnd := func(at int) int {
		j := at + 2
		var separator byte
		// the separators between the 00 and the last group taken
		separators := 0
		if s := byteAt(j); s == ' ' || s == '-' {
			separator = s
			separators += 1
			j += 1
		}
		// the country code does not start with 0
		if c := byteAt(j); c < '1' || '9' < c {
			return 0
		}
		digits := 0
		end := 0
		longGroup := false
		for {
			groupStart := j
			for j < len(text) && j-at <= logPhoneMaxLength && isLogDigitByte(text[j]) {
				j += 1
			}
			work += j - groupStart + 1
			groupDigits := j - groupStart
			if groupDigits == 0 || logPhoneMaxDigits < digits+groupDigits {
				break
			}
			if j < len(text) && isLogDigitByte(text[j]) {
				// the group runs past the longest phone
				break
			}
			if j < len(text) && (isLogAsciiLetter(text[j]) || text[j] == '_') {
				if digits == 0 {
					// a count with its unit, and no phone
					return 0
				}
				// the number ends before a group that runs into a word
				break
			}
			if 0 < digits {
				separators += 1
			}
			digits += groupDigits
			end = j
			if 3 <= groupDigits {
				longGroup = true
			}
			s := byteAt(j)
			if s != ' ' && s != '-' || !isLogDigitByte(byteAt(j+1)) {
				break
			}
			if separator == 0 {
				separator = s
			} else if s != separator {
				break
			}
			j += 1
		}
		if digits < logPhoneMinDigits || separators < 2 || !longGroup {
			return 0
		}
		return end
	}
	// a number of each shape ends before a digit or a letter, and before a dot
	// or a dash that a digit follows, which would make it part of a longer one
	endsApart := func(end int) bool {
		switch b := byteAt(end); {
		case isLogAlnumByte(b), b == '_':
			return false
		case b == '.' || b == '-':
			return !isLogDigitByte(byteAt(end + 1))
		}
		return true
	}

	end := 0
	switch {
	case text[start] == '(':
		end = nanpParenthesizedEnd(start)
	case text[start] == '1':
		switch s := byteAt(start + 1); {
		case s == '(':
			end = nanpParenthesizedEnd(start + 1)
		case s == ' ' || s == '-' || s == '.':
			if byteAt(start+2) == '(' {
				end = nanpParenthesizedEnd(start + 2)
			} else if s == ' ' {
				end = nanpDashedEnd(start+2, 0)
			} else {
				end = nanpDashedEnd(start+2, s)
			}
		}
	case text[start] == '0' && byteAt(start+1) == '0':
		end = internationalEnd(start)
	default:
		end = nanpDashedEnd(start, 0)
	}
	if end == 0 || !endsApart(end) {
		return 0, work
	}
	return end, work
}

// Every Apple transaction id in text: 16 digits starting 1000000 or 2000000,
// standing apart.
func logAppleTransactionIdSpans(text []byte) ([]logIdSpan, int) {
	var spans []logIdSpan
	work := len(text)
	i := 0
	for i < len(text) {
		if !isLogDigitByte(text[i]) {
			i += 1
			continue
		}
		start := i
		for i < len(text) && isLogDigitByte(text[i]) {
			i += 1
		}
		if i-start != logAppleTransactionIdLength || !logStandsApart(text, start, i) {
			continue
		}
		if !bytes.HasPrefix(text[start:], []byte("1000000")) && !bytes.HasPrefix(text[start:], []byte("2000000")) {
			continue
		}
		spans = append(spans, logIdSpan{start: start, end: i, kind: LogIdKindPayment})
	}
	return spans, work
}

// The id whose canonical text starts at start, when one does and starts no
// earlier than floor.
func logUuidAt(text []byte, floor int, start int) ([16]byte, bool) {
	value, ok, _ := logUuidAtWork(text, floor, start)
	return value, ok
}

// logUuidAt, and the bytes examined.
func logUuidAtWork(text []byte, floor int, start int) ([16]byte, bool, int) {
	var value [16]byte
	end := start + logUuidLength
	if start < floor || len(text) < end {
		return value, false, 1
	}
	n := 0
	for i := start; i < end; {
		switch i - start {
		case 8, 13, 18, 23:
			if text[i] != '-' {
				return value, false, 2 + i - start
			}
			i += 1
			continue
		}
		high, highOk := logHexValue(text[i])
		low, lowOk := logHexValue(text[i+1])
		if !highOk || !lowOk {
			return value, false, 2 + i - start
		}
		value[n] = high<<4 | low
		n += 1
		i += 2
	}
	return value, true, 2 + logUuidLength
}

func logHexValue(b byte) (byte, bool) {
	switch {
	case '0' <= b && b <= '9':
		return b - '0', true
	case 'a' <= b && b <= 'f':
		return b - 'a' + 10, true
	case 'A' <= b && b <= 'F':
		return b - 'A' + 10, true
	}
	return 0, false
}

// What else identifies a device's owner in a device's log, beyond identifiers:
// glog names each file <program>.<host>.<user>.log.<severity>.<time>.<pid>
// and heads it with the host and the previous file's path, and paths name the
// account's home folder. On a desktop the host is often the owner's name
// ("Firstname's MacBook") and the account is theirs. A log that leaves the
// device (the sdk's upload, and the server's copy of one) masks them.
//
// Each pattern compiles on first use, so a process that never scrubs a log
// does not carry it from init (the ios network extension's memory budget).
var (
	// C:\Users\<name>\, or with forward slashes
	logWindowsUserFolderPattern = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)\b([A-Z]:[\\/]Users[\\/])[^\\/:*?"<>|\r\n]+`)
	})
	// /home/<name>/, /Users/<name>/ (macos)
	logUnixUserFolderPattern = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(/(?:home|Users)/)[^/\s"']+`)
	})
	// the host and user fields of a glog file name, wherever it is written:
	// the host has no dot (glog keeps a host name up to its first) and the
	// user is sanitized to letters, digits and underscores, so they are the
	// two fields before ".log.<severity>."
	logGlogNamePattern = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`\.[^./\\\s"':]+\.[A-Za-z0-9_]+\.log\.(INFO|WARNING|ERROR|FATAL)\.`)
	})
)

// The glog header lines that name the host, and the footer and header lines
// that name the next and the previous file by path.
const (
	glogHostHeader     = "Running on machine: "
	glogPreviousHeader = "Previous log: "
	glogNextFooter     = "Next log: "
)

// name with the host and user fields of a glog file name replaced by "host"
// and "user", or name as it is when it is not a glog file name.
func ScrubGlogFileName(name string) string {
	return string(logGlogNamePattern().ReplaceAll([]byte(name), []byte(".host.user.log.${1}.")))
}

// One line of a device's log with the owner's host and account masked: the
// host of glog's header, the previous and the next log's paths (only their
// file names are kept), glog file names wherever a line names one, and the
// account name in a home folder path.
func ScrubDeviceLogLine(line []byte) []byte {
	if bytes.HasPrefix(line, []byte(glogHostHeader)) {
		return append([]byte(glogHostHeader+"<host>"), logLineEnding(line)...)
	}
	for _, header := range []string{glogPreviousHeader, glogNextFooter} {
		if bytes.HasPrefix(line, []byte(header)) {
			path := strings.TrimRight(string(line[len(header):]), "\r\n")
			if path != "" {
				path = ScrubGlogFileName(filepath.Base(strings.ReplaceAll(path, `\`, "/")))
			}
			return append([]byte(header+path), logLineEnding(line)...)
		}
	}
	if bytes.Contains(line, []byte(".log.")) {
		line = logGlogNamePattern().ReplaceAll(line, []byte(".host.user.log.${1}."))
	}
	if !bytes.Contains(line, []byte("Users")) && !bytes.Contains(line, []byte("users")) && !bytes.Contains(line, []byte("USERS")) && !bytes.Contains(line, []byte("/home/")) {
		return line
	}
	line = logWindowsUserFolderPattern().ReplaceAll(line, []byte("${1}<user>"))
	return logUnixUserFolderPattern().ReplaceAll(line, []byte("${1}<user>"))
}

// The newline line ends with, if any.
func logLineEnding(line []byte) []byte {
	switch {
	case bytes.HasSuffix(line, []byte("\r\n")):
		return []byte("\r\n")
	case bytes.HasSuffix(line, []byte("\n")):
		return []byte("\n")
	}
	return nil
}
