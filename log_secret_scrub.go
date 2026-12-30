package connect

// Finds the secrets in a log line that have no shape of their own: a sign-in
// code, a wallet's signature, a payment's client secret, a balance code. Every
// log that leaves a device goes through it (the sdk's exports and log uploads),
// and so does the server's copy of an uploaded log: the names below are the one
// list for all of them. A JWT is found by its form instead (LogIdKindToken).
//
// A secret is found by the name that the sources write it under, in the four
// ways they write one:
//
//   - a link's parameter, ?auth_code=<value>, also where the link is itself a
//     parameter (%3Fauth_code%3D) or in json (\u0026auth_code=)
//   - json, "auth_code":"<value>", also json quoted inside json, and json in a
//     link, %22auth_code%22%3A%22<value>%22 (encodedJsonSecret)
//   - a printed struct, AuthCodeLoginArgs{AuthCode:<value>,}, a bundle
//     {auth_code=<value>} or a data class (authCode=<value>)
//   - a line written by hand, or a config file's: password: <value>,
//     PrivateKey = <value>
//
// A name counts only whole, so country_code and "code = 13" are not read as a
// code, and a bare code or cs counts only as a link's parameter. A name that is
// also used for other things, such as token, needs a value that looks
// generated (isLogSecretGenerated).
//
// The rest are found by where they stand or how they begin: the password of a
// link's login, socks5://user:<password>@host, the credential of an
// Authorization header and the values of a Cookie or Set-Cookie header; a hosted
// proxy's signed id, which is a login's name or a host's; Stripe's client secrets,
// a Team's invitations, auth keys and SCIM bearers, and api keys.
//
// A private key over several lines is masked before this (LogPrivateKeyScrubber).
//
// One pass over the line, which allocates nothing when there is no secret, as
// in most lines.

import (
	"bytes"
	"encoding/base64"
	"sync"
)

type logSecretKind int

const (
	// the name says that the value is a secret: every value but a word for none
	logSecretKindAny logSecretKind = iota + 1
	// as any, and the value is words with a space between them
	logSecretKindWords
	// the name is used for other things too: only a value that looks generated
	logSecretKindGenerated
	// as generated, and only as a link's parameter
	logSecretKindLinkParameter
	// a header's scheme and its credential
	logSecretKindAuthorization
	// a header's cookies, each a name and a value
	logSecretKindCookie
	// several in brackets, which are one secret, or one that looks generated
	logSecretKindList
)

// The names, in lower case without "_" and "-", so that auth_code, authCode and
// AuthCode are one. symkey is the key of a WalletConnect link, wc:<topic>@2?symKey=.
// This table and the ones below are built on first use: what a package init
// allocates counts against the ios network extension
// (TestIosExtensionInitAllocationBudget).
var logSecretNameKinds = sync.OnceValue(func() map[string]logSecretKind {
	return map[string]logSecretKind{
		"adoptcode":                 logSecretKindWords,
		"adoptsecret":               logSecretKindAny,
		"authcode":                  logSecretKindAny,
		"awssecretaccesskey":        logSecretKindAny,
		"balancecode":               logSecretKindAny,
		"clientkeyseed":             logSecretKindAny,
		"clientprivatekey":          logSecretKindAny,
		"clientsecret":              logSecretKindAny,
		"codeverifier":              logSecretKindAny,
		"currentcode":               logSecretKindAny,
		"envsecret":                 logSecretKindAny,
		"ephemeralkeysecret":        logSecretKindAny,
		"extenderkeyseedhex":        logSecretKindAny,
		"extendermeasurementkeypem": logSecretKindAny,
		"httpsecret":                logSecretKindAny,
		"invitebearer":              logSecretKindAny,
		"keybase64":                 logSecretKindAny,
		"keyseed":                   logSecretKindAny,
		"mnemonic":                  logSecretKindWords,
		"newcode":                   logSecretKindAny,
		"onetimecode":               logSecretKindAny,
		"passphrase":                logSecretKindWords,
		"passwd":                    logSecretKindAny,
		"password":                  logSecretKindAny,
		"passwordhistory":           logSecretKindList,
		"paymentintentclientsecret": logSecretKindAny,
		"presharedkey":              logSecretKindAny,
		"privatekey":                logSecretKindAny,
		"providesecretkey":          logSecretKindAny,
		"providesecretkeybase64":    logSecretKindAny,
		"providetlsprivatekeypem":   logSecretKindAny,
		"recoverycode":              logSecretKindWords,
		"resetcode":                 logSecretKindAny,
		"scimbearer":                logSecretKindAny,
		"secretaccesskey":           logSecretKindAny,
		"secretbase32":              logSecretKindAny,
		"seedhex":                   logSecretKindAny,
		"seedphrase":                logSecretKindWords,
		"setupintentclientsecret":   logSecretKindAny,
		"setupsecret":               logSecretKindAny,
		"sharecode":                 logSecretKindWords,
		"symkey":                    logSecretKindAny,
		"tlscryptv2key":             logSecretKindAny,
		"verifycode":                logSecretKindAny,
		"wgpresharedkey":            logSecretKindAny,

		"accesstoken":       logSecretKindGenerated,
		"apikey":            logSecretKindGenerated,
		"authjwt":           logSecretKindGenerated,
		"authkey":           logSecretKindGenerated,
		"authtoken":         logSecretKindGenerated,
		"awssessiontoken":   logSecretKindGenerated,
		"byclientjwt":       logSecretKindGenerated,
		"byjwt":             logSecretKindGenerated,
		"childjwt":          logSecretKindGenerated,
		"clientkey":         logSecretKindGenerated,
		"clientsignature":   logSecretKindGenerated,
		"devicecode":        logSecretKindGenerated,
		"encryptionkey":     logSecretKindGenerated,
		"ephemeralkey":      logSecretKindGenerated,
		"hotkeysignature":   logSecretKindGenerated,
		"idtoken":           logSecretKindGenerated,
		"jwt":               logSecretKindGenerated,
		"purchasetoken":     logSecretKindGenerated,
		"refreshtoken":      logSecretKindGenerated,
		"secret":            logSecretKindGenerated,
		"secretkey":         logSecretKindGenerated,
		"sessiontoken":      logSecretKindGenerated,
		"signature":         logSecretKindGenerated,
		"signedproxyid":     logSecretKindGenerated,
		"signingkey":        logSecretKindGenerated,
		"sockettoken":       logSecretKindGenerated,
		"statustoken":       logSecretKindGenerated,
		"subjecttoken":      logSecretKindGenerated,
		"token":             logSecretKindGenerated,
		"totp":              logSecretKindGenerated,
		"totpsecret":        logSecretKindGenerated,
		"usertoken":         logSecretKindGenerated,
		"walletsignature":   logSecretKindGenerated,
		"xaccesstoken":      logSecretKindGenerated,
		"xamzsecuritytoken": logSecretKindGenerated,
		"xamzsignature":     logSecretKindGenerated,
		"xapikey":           logSecretKindGenerated,
		"xgoogsignature":    logSecretKindGenerated,

		"authorization":      logSecretKindAuthorization,
		"proxyauthorization": logSecretKindAuthorization,
		"cookie":             logSecretKindCookie,
		"setcookie":          logSecretKindCookie,

		// an oauth return's code, the pay page's client secret, a hosted proxy's signed
		// id, and what others' links call their keys and signatures
		"auth":  logSecretKindLinkParameter,
		"code":  logSecretKindLinkParameter,
		"cs":    logSecretKindLinkParameter,
		"key":   logSecretKindLinkParameter,
		"proxy": logSecretKindLinkParameter,
		"pwd":   logSecretKindLinkParameter,
		"sig":   logSecretKindLinkParameter,
	}
})

// The longest name as it is written, with its separators.
const logSecretNameMaxLength = 32

// The shortest value that looks generated: every code and token of ours, of
// Apple's, Google's, Microsoft's and Stripe's is longer.
const logSecretGeneratedMinLength = 16

// The name of a link's login is kept, unless it is as long as a token.
const logSecretUserMinLength = 32

// The longest name of a link's login that its password is looked for after.
const logSecretUserMaxLength = 256

// The length of a hosted proxy's signed id, which its host's name begins with.
const logSignedProxyIdLength = 58

// Words that stand for no value.
var logSecretNoValues = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"<nil>": true, "empty": true, "expired": true, "false": true, "invalid": true,
		"missing": true, "nil": true, "none": true, "null": true, "required": true,
		"true": true, "undefined": true, "unset": true,
	}
})

// Words that go on with a sentence, as in "password: must have 12 characters":
// they count only after a space.
var logSecretSentenceWords = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"can": true, "cannot": true, "changed": true, "didn": true, "doesn": true,
		"expected": true, "failed": true, "incorrect": true, "is": true, "isn": true,
		"must": true, "not": true, "refused": true, "rejected": true, "too": true,
		"unchanged": true, "was": true, "wasn": true, "wrong": true,
	}
})

// What a Set-Cookie header says of its cookie, in lower case.
var logSecretCookieAttributes = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"domain": true, "expires": true, "max-age": true, "path": true, "priority": true, "samesite": true,
	}
})

// The schemes of an Authorization header whose credential is one word.
var logSecretSchemes = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"apikey": true, "basic": true, "bearer": true, "negotiate": true, "token": true,
	}
})

// The bytes a secret is looked for at: what stands between a name and its
// value, and a byte of each secret that is found by its form.
var logSecretMarks = func() (marks [256]bool) {
	for _, b := range []byte("=:%_u.B") {
		marks[b] = true
	}
	return
}()

// text with every secret replaced by token(secret), and text itself when it has
// none. token must not keep value. What it gives can be scrubbed again and stays
// when it has the form of a mask, as <secret:0123456789ab> does (isLogMask).
func ScrubLogSecretsFunc(text []byte, token func(value []byte) []byte) []byte {
	var masked []byte
	copied := 0
	scan := logSecretScan{text: text}
	for i := 0; i < len(text); i += 1 {
		if !logSecretMarks[text[i]] {
			continue
		}
		start, end := scan.secretAt(copied, i)
		if start < 0 {
			continue
		}
		if masked == nil {
			masked = make([]byte, 0, len(text)+32)
		}
		masked = append(masked, text[copied:start]...)
		masked = append(masked, token(text[start:end])...)
		copied = end
		i = end - 1
	}
	if masked == nil {
		return text
	}
	return append(masked, text[copied:]...)
}

// One pass over a text.
type logSecretScan struct {
	text []byte
	// where the last value that did not look generated ends. A name inside it is
	// not read for another one, so no part of a long value is read twice.
	readEnd int
	// where the last header of cookies ends
	cookieEnd int
}

// The secret that the byte at i marks, [start, end), or -1, -1. Nothing before
// from is a part of it.
func (self *logSecretScan) secretAt(from int, i int) (int, int) {
	text := self.text
	switch text[i] {
	case '=':
		if i < self.cookieEnd {
			return logCookieSecret(text, from, i)
		}
		return self.namedSecret(from, i, i+1)
	case ':':
		if start, end := logLinkLogin(text, i, ":", "//", "@"); 0 <= start {
			return start, end
		}
		if start, end := logLinkLogin(text, i, ":", `\/\/`, "@"); 0 <= start {
			return start, end
		}
		if start, end := self.encodedJsonSecret(from, i, i+1); 0 <= start {
			return start, end
		}
		return self.namedSecret(from, i, i+1)
	case '%':
		if i+2 < len(text) && text[i+1] == '3' {
			switch text[i+2] | 0x20 {
			case 'd':
				// a parameter's = in a link that is itself a parameter
				return self.namedSecret(from, i, i+3)
			case 'a':
				if start, end := logLinkLogin(text, i, "%3a", "%2f%2f", "%40"); 0 <= start {
					return start, end
				}
				return self.encodedJsonSecret(from, i, i+3)
			}
		}
	case '_':
		return logStripeSecret(text, from, i)
	case 'u':
		return logPrefixedSecret(text, from, i)
	case '.':
		return logSignedProxyHost(text, from, i)
	case 'B':
		return logSchemeSecret(text, from, i)
	}
	return -1, -1
}

// The value from valueStart on of the name that ends before separatorStart, when
// the name is a secret's and the value can be one.
func (self *logSecretScan) namedSecret(from int, separatorStart int, valueStart int) (int, int) {
	text := self.text
	nameEnd := separatorStart
	for from < nameEnd && isLogBlank(text[nameEnd-1]) {
		nameEnd -= 1
	}
	// a json name's closing quote, and the backslashes before it when the json
	// is itself in a string
	quoted := from < nameEnd && isLogQuote(text[nameEnd-1])
	if quoted {
		nameEnd -= 1
		for from < nameEnd && text[nameEnd-1] == '\\' {
			nameEnd -= 1
		}
	}
	nameStart := logSecretNameStart(text, from, nameEnd)
	if nameStart < 0 {
		return -1, -1
	}
	place, nameStart := logSecretPlaceOf(text, from, nameStart)
	if place == logSecretPlaceNone || quoted && (nameStart == 0 || !isLogQuote(text[nameStart-1])) {
		return -1, -1
	}
	kind := logSecretNameKindOf(text[nameStart:nameEnd])
	if kind == 0 && nameStart+1 < nameEnd && 0 < nameStart && text[nameStart-1] == '\\' && isLogEscapedSpace(text[nameStart]) {
		// the first name of a line, in a text that is itself in a string: \npassword
		kind = logSecretNameKindOf(text[nameStart+1 : nameEnd])
	}
	if kind == 0 {
		return -1, -1
	}

	if place != logSecretPlaceStruct {
		start, end := valueStart, logLinkValueEnd(text, valueStart, place == logSecretPlaceEncodedLink)
		if nameEnd == separatorStart && isLogSecretValue(kind, text[start:end]) && !isLogTokenForm(text, start, end) {
			return start, end
		}
		return -1, -1
	}
	if kind == logSecretKindLinkParameter || text[separatorStart] == '%' {
		return -1, -1
	}
	switch kind {
	case logSecretKindAuthorization:
		return logAuthorizationSecret(text, valueStart)
	case logSecretKindCookie:
		if valueStart < self.cookieEnd {
			return -1, -1
		}
		start, end := logCookiesBounds(text, valueStart)
		self.cookieEnd = end
		if value := text[start:end]; bytes.IndexByte(value, '=') < 0 && isLogSecretGenerated(value) && !isLogMask(value) && !isLogTokenForm(text, start, end) {
			// one value without its cookie's name
			return start, end
		}
		return -1, -1
	case logSecretKindList:
		if start, end := logListSecret(text, valueStart); 0 <= start {
			return start, end
		}
		kind = logSecretKindGenerated
	}
	start := valueStart
	for start < len(text) && isLogBlank(text[start]) {
		start += 1
	}
	open := start
	for open < len(text) && text[open] == '\\' {
		open += 1
	}
	if open < len(text) && isLogQuote(text[open]) {
		escapeCount := open - start
		start = open + 1
		end := logQuotedValueEnd(text, start, escapeCount, text[open])
		value := text[start:end]
		if kind == logSecretKindGenerated && !isLogSecretGenerated(value) ||
			len(value) == 0 || isLogMask(value) || isLogTokenForm(text, start, end) {
			return -1, -1
		}
		return start, end
	}
	if kind == logSecretKindGenerated {
		if valueStart < self.readEnd {
			return -1, -1
		}
		end := logStructValueEnd(text, start)
		if isLogSecretGenerated(text[start:end]) && !isLogTokenForm(text, start, end) {
			return start, end
		}
		self.readEnd = end
		return -1, -1
	}
	end := logStructValueEndAny(text, start)
	value := text[start:end]
	if !isLogSecretValue(kind, value) || isLogTokenForm(text, start, end) {
		return -1, -1
	}
	if start != valueStart && (isLogSecretSentenceWord(value) || nameEnd == separatorStart && isLogNextField(text[nameStart], value, text[separatorStart])) {
		return -1, -1
	}
	if kind == logSecretKindWords {
		end = logWordsEnd(text, end)
	}
	return start, end
}

// The value of a json name in a link, whose quotes are encoded: the colon, as it is
// or as %3A, is at [separatorStart, valueStart). A quote inside the value has its
// backslash encoded too, %5C%22. A value without quotes, as a number, ends at the
// next encoded byte. So a value ends before the next name, and a line is read once.
func (self *logSecretScan) encodedJsonSecret(from int, separatorStart int, valueStart int) (int, int) {
	const quote = "%22"
	text := self.text
	nameEnd := separatorStart - len(quote)
	if nameEnd < from || string(text[nameEnd:separatorStart]) != quote {
		return -1, -1
	}
	nameStart := logSecretNameStart(text, from, nameEnd)
	if nameStart < from+len(quote) || string(text[nameStart-len(quote):nameStart]) != quote {
		return -1, -1
	}
	kind := logSecretNameKindOf(text[nameStart:nameEnd])
	if kind == 0 || kind == logSecretKindLinkParameter {
		return -1, -1
	}
	start := valueStart
	for start < len(text) && (text[start] == '+' || hasLogPrefixFold(text[start:], "%20")) {
		if text[start] == '%' {
			start += 2
		}
		start += 1
	}
	quoted := hasLogPrefixFold(text[start:], quote)
	if quoted {
		start += len(quote)
	}
	end := start
	for end < len(text) {
		if b := text[end]; quoted && (b <= ' ' || bytes.IndexByte([]byte("\"<>\\`&#"), b) >= 0) || !quoted && isLogStructValueEndByte(b) {
			break
		}
		if text[end] == '%' {
			if !quoted || hasLogPrefixFold(text[end:], quote) {
				break
			}
			if hasLogPrefixFold(text[end:], "%5c%") {
				// the byte after a backslash is the value's
				end = min(end+len("%5c%22"), len(text))
				continue
			}
		}
		end += 1
	}
	value := text[start:end]
	switch kind {
	case logSecretKindAny, logSecretKindWords:
		if !isLogSecretValue(kind, value) {
			return -1, -1
		}
	default:
		if !isLogSecretGenerated(value) || bytes.Contains(value, []byte("%20")) {
			return -1, -1
		}
	}
	return start, end
}

// Whether what stands after a name and a space is the next field: that of a printed
// struct whose password is empty, as in {Password: NetworkName:x}, where both names
// have a capital, or that of a line of fields, as in password= name=x.
func isLogNextField(nameFirst byte, value []byte, separator byte) bool {
	n := 0
	for n < len(value) && isLogSecretNameByte(value[n]) {
		n += 1
	}
	if n == 0 || len(value) <= n || value[n] != separator {
		return false
	}
	if separator == '=' {
		// not the = that pads base64
		return n+1 < len(value) && value[n+1] != '='
	}
	return 'A' <= nameFirst && nameFirst <= 'Z' && 'A' <= value[0] && value[0] <= 'Z'
}

func isLogSecretSentenceWord(value []byte) bool {
	return logSecretSentenceWords()[logSecretWordOf(value, make([]byte, 0, logSecretNameMaxLength))]
}

type logSecretPlace int

const (
	logSecretPlaceNone logSecretPlace = iota
	logSecretPlaceLink
	logSecretPlaceEncodedLink
	logSecretPlaceStruct
)

// Where a name that starts at nameStart is written, by what stands before it,
// and where the name starts then: the F of an encoded ? is no part of it.
func logSecretPlaceOf(text []byte, from int, nameStart int) (logSecretPlace, int) {
	before := func(mark string, at int) bool {
		return from <= at-len(mark) && string(text[at-len(mark):at]) == mark
	}
	if nameStart == from {
		return logSecretPlaceStruct, nameStart
	}
	if b := text[nameStart-1]; '0' <= b && b <= '9' && b != '3' && b != '6' {
		return logSecretPlaceNone, nameStart
	}
	switch text[nameStart-1] {
	case '?', '&', '#':
		return logSecretPlaceLink, nameStart
	case '3':
		if nameStart < len(text) && text[nameStart]|0x20 == 'f' && before("%3", nameStart) {
			return logSecretPlaceEncodedLink, nameStart + 1
		}
		if before("%23", nameStart) {
			return logSecretPlaceEncodedLink, nameStart
		}
		return logSecretPlaceNone, nameStart
	case '6':
		if before("%26", nameStart) {
			return logSecretPlaceEncodedLink, nameStart
		}
		if before(`\u0026`, nameStart) {
			return logSecretPlaceLink, nameStart
		}
		return logSecretPlaceNone, nameStart
	case ';':
		if before("&amp;", nameStart) {
			return logSecretPlaceLink, nameStart
		}
	}
	return logSecretPlaceStruct, nameStart
}

// The kind of a name as it is written, or 0.
func logSecretNameKindOf(name []byte) logSecretKind {
	var plain [logSecretNameMaxLength]byte
	n := 0
	for _, b := range name {
		if b != '_' && b != '-' {
			plain[n] = b | 0x20
			n += 1
		}
	}
	return logSecretNameKinds()[string(plain[:n])]
}

func isLogSecretNameByte(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || b == '_' || b == '-'
}

// Where the name that ends at nameEnd starts, or -1 when it is longer than every
// name is.
func logSecretNameStart(text []byte, from int, nameEnd int) int {
	nameStart := nameEnd
	for from < nameStart {
		if isLogSecretNameByte(text[nameStart-1]) {
			nameStart -= 1
		} else if digitCount := logSecretNameDigits(text, from, nameStart); 0 < digitCount {
			nameStart -= digitCount
		} else {
			break
		}
		if logSecretNameMaxLength < nameEnd-nameStart {
			return -1
		}
	}
	return nameStart
}

// How many digits before end are a part of a name, as in secret_base32 and v2_key:
// one or two after a letter, which the 3F and 26 of an encoded ? and & are not.
func logSecretNameDigits(text []byte, from int, end int) int {
	n := 0
	for from < end-n && n <= 2 && '0' <= text[end-n-1] && text[end-n-1] <= '9' {
		n += 1
	}
	if 2 < n || from == end-n || !isLogSecretNameByte(text[end-n-1]) {
		return 0
	}
	return n
}

// Whether a value that is not in quotes is a secret of kind.
func isLogSecretValue(kind logSecretKind, value []byte) bool {
	switch kind {
	case logSecretKindAny, logSecretKindWords:
		// a private key's first marker is none: its key is masked by its lines
		return 0 < len(value) && !isLogMask(value) && string(value) != "-----BEGIN" && !logSecretNoValues()[logSecretWordOf(value, make([]byte, 0, logSecretNameMaxLength))]
	}
	return isLogSecretGenerated(value)
}

// value as a word is looked up, in word: in lower case, without a sentence's
// marks after it. "" when it is too long to be one.
func logSecretWordOf(value []byte, word []byte) string {
	value = bytes.TrimRight(value, ".:!?")
	if cap(word) < len(value) {
		return ""
	}
	for _, b := range value {
		if 'A' <= b && b <= 'Z' {
			b |= 0x20
		}
		word = append(word, b)
	}
	return string(word)
}

// Whether a value looks made by a machine and not written by a person: long,
// without a space, and with a digit, or without a small letter, or very long.
func isLogSecretGenerated(value []byte) bool {
	if len(value) < logSecretGeneratedMinLength {
		return false
	}
	if bytes.HasPrefix(value, []byte("-----BEGIN ")) {
		return true
	}
	digit, small, underscore := false, false, false
	for _, b := range value {
		switch {
		case b == ' ':
			return false
		case '0' <= b && b <= '9':
			digit = true
		case 'a' <= b && b <= 'z':
			small = true
		case b == '_':
			underscore = true
		}
	}
	return digit || !underscore && (!small || 40 <= len(value))
}

// Whether ScrubLogIdsFunc finds the value by its form, and names it a
// token: one that begins eyJ, has a token's bytes alone and isn't inside a longer
// run, as it is after an encoded =, %3D.
func isLogTokenForm(text []byte, start int, end int) bool {
	if end-start < logSecretGeneratedMinLength || !bytes.HasPrefix(text[start:end], []byte("eyJ")) {
		return false
	}
	for _, b := range text[start:end] {
		if !isLogAlnumByte(b) && b != '-' && b != '_' && b != '.' {
			return false
		}
	}
	return start == 0 || !isLogAlnumByte(text[start-1]) && text[start-1] != '-' && text[start-1] != '_'
}

// Whether value is a mask already: <secret:...> or <env-secret>, and the xxxxx
// and *** that Go writes for a link's password.
func isLogMask(value []byte) bool {
	if string(value) == "xxxxx" || string(value) == "***" {
		return true
	}
	if len(value) < 3 || 32 < len(value) || value[0] != '<' || value[len(value)-1] != '>' {
		return false
	}
	for _, b := range value[1 : len(value)-1] {
		if !('a' <= b && b <= 'z' || '0' <= b && b <= '9' || b == ':' || b == '-') {
			return false
		}
	}
	return true
}

// Where a link parameter's value that starts at start ends. A link that is
// itself a parameter ends its values at an encoded separator too.
func logLinkValueEnd(text []byte, start int, encoded bool) int {
	end := start
	for end < len(text) {
		b := text[end]
		if b <= ' ' || b == '&' || b == '#' || b == '?' || b == '"' || b == '\'' || b == '<' || b == '>' || b == '\\' || b == '`' {
			break
		}
		if encoded && b == '%' && end+2 < len(text) {
			if c := text[end+2] | 0x20; text[end+1] == '2' && (text[end+2] == '6' || text[end+2] == '3') || text[end+1] == '3' && c == 'f' {
				break
			}
		}
		end += 1
	}
	// a sentence's own marks after the link
	for start < end && bytes.IndexByte([]byte(").],;}"), text[end-1]) >= 0 {
		end -= 1
	}
	return end
}

// Where a printed struct's value that starts at start ends. An = ends it too,
// but for those that pad base64.
func logStructValueEnd(text []byte, start int) int {
	end := start
	for end < len(text) && !isLogStructValueEndByte(text[end]) {
		if text[end] == '=' {
			padEnd := end + 1
			for padEnd < len(text) && text[padEnd] == '=' {
				padEnd += 1
			}
			if padEnd < len(text) && !isLogStructValueEndByte(text[padEnd]) {
				return end
			}
			return padEnd
		}
		end += 1
	}
	return end
}

// As logStructValueEnd, where an = is a part of the value.
func logStructValueEndAny(text []byte, start int) int {
	end := start
	for end < len(text) && !isLogStructValueEndByte(text[end]) {
		end += 1
	}
	return end
}

func isLogQuote(b byte) bool {
	return b == '"' || b == '\''
}

func isLogBlank(b byte) bool {
	return b == ' ' || b == '\t'
}

func isLogEscapedSpace(b byte) bool {
	return b == 'n' || b == 'r' || b == 't'
}

func isLogStructValueEndByte(b byte) bool {
	if b <= ' ' {
		return true
	}
	switch b {
	case ',', ';', '&', '"', '\'', '<', '>', '\\', '`', '(', ')', '[', ']', '{', '}':
		return true
	}
	return false
}

// Where the words of a phrase end whose first word ends at end: before the next
// field's name, which has a capital or a mark in it.
func logWordsEnd(text []byte, end int) int {
	for end < len(text) && text[end] == ' ' {
		next := end + 1
		for next < len(text) && 'a' <= text[next] && text[next] <= 'z' {
			next += 1
		}
		if next == end+1 || next < len(text) && !isLogStructValueEndByte(text[next]) {
			break
		}
		end = next
	}
	return end
}

// Where the quoted value that starts at start ends: at the quote that has the
// opening quote's backslashes, or at the end of a line that was cut short.
func logQuotedValueEnd(text []byte, start int, escapeCount int, quote byte) int {
	backslashCount := 0
	for end := start; end < len(text); end += 1 {
		switch text[end] {
		case '\\':
			backslashCount += 1
			continue
		case quote:
			if backslashCount%(2*(escapeCount+1)) == escapeCount {
				return end - escapeCount
			}
		case '\n', '\r':
			return end
		}
		backslashCount = 0
	}
	return len(text)
}

// Stripe's client secret whose _secret_ starts at i, whole: pi_<id>_secret_<key>,
// and the same of a setup intent (seti_) and a checkout session (cs_live_).
func logStripeSecret(text []byte, from int, i int) (int, int) {
	mark := []byte("_secret_")
	if !bytes.HasPrefix(text[i:], mark) {
		return -1, -1
	}
	start := i
	for from < start && isLogAlnumByte(text[start-1]) {
		start -= 1
	}
	if i-start < 8 || start == from || text[start-1] != '_' {
		return -1, -1
	}
	// the object's prefix, with its mode
	prefixStart := max(from, start-16)
	for prefixStart < start && (text[start-1] == '_' || 'a' <= text[start-1] && text[start-1] <= 'z') {
		start -= 1
	}
	end := i + len(mark)
	for end < len(text) && (isLogAlnumByte(text[end]) || text[end] == '%' || text[end] == '_') {
		end += 1
	}
	if end-i-len(mark) < 8 {
		return -1, -1
	}
	return start, end
}

// The secret at i that begins with its own name: a Team's ur-invite-, ur-scim-
// and ur-authkey-, which can have its bundle after a #, and an api key's urn_.
func logPrefixedSecret(text []byte, from int, i int) (int, int) {
	if i+1 >= len(text) || text[i+1] != 'r' || from < i && isLogAlnumByte(text[i-1]) {
		return -1, -1
	}
	keyStart := -1
	for _, prefix := range []string{"ur-invite-", "ur-authkey-", "ur-scim-", "urn_"} {
		if len(prefix) <= len(text)-i && string(text[i:i+len(prefix)]) == prefix {
			keyStart = i + len(prefix)
		}
	}
	if keyStart < 0 {
		return -1, -1
	}
	end := keyStart
	for end < len(text) && (isLogAlnumByte(text[end]) || text[end] == '-') {
		end += 1
	}
	if !isLogSecretGenerated(text[keyStart:end]) {
		return -1, -1
	}
	if end < len(text) && text[end] == '#' {
		for end += 1; end < len(text) && (isLogAlnumByte(text[end]) || bytes.IndexByte([]byte("-_.="), text[end]) >= 0); end += 1 {
		}
	}
	return i, end
}

// The secret of a link's login that the colon at i marks, whose own forms are
// colon, slashes and at: behind ://user, the password; at the scheme's own colon,
// a user's name that is a token, as a hosted proxy's is.
func logLinkLogin(text []byte, i int, colon string, slashes string, at string) (int, int) {
	afterColon := i + len(colon)
	if hasLogPrefixFold(text[afterColon:], slashes) {
		start := afterColon + len(slashes)
		end := logLoginPartEnd(text, start, colon, at)
		if end-start < logSecretUserMinLength || !isLogSecretGenerated(text[start:end]) || isLogTokenForm(text, start, end) ||
			0 <= bytes.Index(text[start:end], []byte(at)) {
			return -1, -1
		}
		if atStart := end; !hasLogPrefixFold(text[end:], at) {
			// a host and its port, unless an at comes
			if !hasLogPrefixFold(text[end:], colon) {
				return -1, -1
			}
			if atStart = logLoginPartEnd(text, end+len(colon), "", at); !hasLogPrefixFold(text[atStart:], at) {
				return -1, -1
			}
		}
		return start, end
	}
	userStart := i
	for 0 < userStart && i-userStart <= logSecretUserMaxLength && (isLogLoginByte(text[userStart-1]) || text[userStart-1] == '@') {
		if at != "@" && (hasLogSuffixFold(text[:userStart], slashes) || userStart < i && hasLogSuffixFold(text[:userStart], colon)) {
			// an encoded slash or colon ends the name too
			break
		}
		userStart -= 1
	}
	if !hasLogSuffixFold(text[:userStart], slashes) || !hasLogSuffixFold(text[:userStart-len(slashes)], colon) {
		return -1, -1
	}
	end := logLoginPartEnd(text, afterColon, "", at)
	if end == afterColon || !hasLogPrefixFold(text[end:], at) || isLogMask(text[afterColon:end]) || isLogTokenForm(text, afterColon, end) {
		return -1, -1
	}
	return afterColon, end
}

// Where a login's name or password that starts at start ends: at the next colon,
// where one ends it, at the last at of the login, or where the login can't go on.
func logLoginPartEnd(text []byte, start int, colon string, at string) int {
	atStart := -1
	for i := start; ; i += 1 {
		if i == len(text) || !isLogLoginByte(text[i]) && text[i] != ':' && text[i] != '@' && text[i] != '<' && text[i] != '>' ||
			at != "@" && isLogEncodedLoginEnd(text[i:]) {
			if 0 <= atStart {
				return atStart
			}
			return i
		}
		if hasLogPrefixFold(text[i:], at) {
			atStart = i
			continue
		}
		if colon != "" && atStart < 0 && hasLogPrefixFold(text[i:], colon) {
			return i
		}
	}
}

// Whether text begins with an encoded byte that no login goes on after: a space,
// a quote, or one of # & / ?.
func isLogEncodedLoginEnd(text []byte) bool {
	if len(text) < 3 || text[0] != '%' {
		return false
	}
	switch text[2] | 0x20 {
	case '0', '2', '3', '6':
		return text[1] == '2'
	case 'f':
		return text[1] == '2' || text[1] == '3'
	}
	return false
}

// Whether b can stand in a link's login, but for the colon and the at.
func isLogLoginByte(b byte) bool {
	if b <= ' ' {
		return false
	}
	switch b {
	case ':', '@', '/', '?', '#', '"', '\'', '<', '>', '\\', '`', '[', ']', '{', '}':
		return false
	}
	return true
}

// Whether text begins with prefix, which is in lower case.
func hasLogPrefixFold(text []byte, prefix string) bool {
	if len(text) < len(prefix) {
		return false
	}
	for i := range len(prefix) {
		b := text[i]
		if 'A' <= b && b <= 'Z' {
			b |= 0x20
		}
		if b != prefix[i] {
			return false
		}
	}
	return true
}

func hasLogSuffixFold(text []byte, suffix string) bool {
	return len(suffix) <= len(text) && hasLogPrefixFold(text[len(text)-len(suffix):], suffix)
}

// The credential of an Authorization header whose value starts at start, also in
// the brackets and quotes that a header's list has: Bearer <credential>, or a
// value without a scheme that looks generated.
func logAuthorizationSecret(text []byte, start int) (int, int) {
	for start < len(text) && (isLogBlank(text[start]) || text[start] == '[' || text[start] == '\\' || isLogQuote(text[start])) {
		start += 1
	}
	end := logStructValueEndAny(text, start)
	scheme := logSecretWordOf(text[start:end], make([]byte, 0, logSecretNameMaxLength))
	if logSecretSchemes()[scheme] && end < len(text) && text[end] == ' ' {
		for start = end; start < len(text) && text[start] == ' '; start += 1 {
		}
		end = logStructValueEndAny(text, start)
	} else {
		scheme = ""
	}
	value := text[start:end]
	secret := isLogSecretGenerated(value) || scheme == "basic" && isLogBasicLogin(value) ||
		scheme == "bearer" && 8 <= len(value) && !isLogMask(value) && !isLogSmallWord(value)
	if !secret || isLogTokenForm(text, start, end) {
		return -1, -1
	}
	return start, end
}

// Where the cookies of a header are whose value starts at start. They end with the
// line, at the quote or the bracket around the header, or at a backslash of one in
// json.
func logCookiesBounds(text []byte, start int) (int, int) {
	for start < len(text) && (isLogBlank(text[start]) || text[start] == '[' || text[start] == '\\' || isLogQuote(text[start])) {
		start += 1
	}
	for end := start; end < len(text); end += 1 {
		switch text[end] {
		case '\n', '\r', '\\', '\'', '`', ']', '}':
			return start, end
		case '"':
			// around a cookie's value, as in a="b"; c=d
			if text[end-1] != '=' {
				return start, end
			}
			closeIndex := bytes.IndexAny(text[end+1:], "\"\r\n")
			if closeIndex < 0 {
				return start, len(text)
			}
			end += closeIndex + 1
		}
	}
	return start, len(text)
}

// The value of a cookie whose = is at i, in a header's.
func logCookieSecret(text []byte, from int, i int) (int, int) {
	nameStart := i
	for from < nameStart && i-nameStart <= logSecretNameMaxLength && isLogSecretNameByte(text[nameStart-1]) {
		nameStart -= 1
	}
	if logSecretCookieAttributes()[logSecretWordOf(text[nameStart:i], make([]byte, 0, logSecretNameMaxLength))] {
		return -1, -1
	}
	start := i + 1
	if start < len(text) && text[start] == '"' {
		start += 1
	}
	end := logStructValueEndAny(text, start)
	if end == start || isLogMask(text[start:end]) || isLogTokenForm(text, start, end) {
		return -1, -1
	}
	return start, end
}

// The secrets of a list, ["a","b"] or [a b], as one: what is between its brackets.
func logListSecret(text []byte, start int) (int, int) {
	for start < len(text) && isLogBlank(text[start]) {
		start += 1
	}
	if start == len(text) || text[start] != '[' {
		return -1, -1
	}
	start += 1
	end := start
	for end < len(text) && text[end] != ']' {
		quoteStart := end
		for end < len(text) && text[end] == '\\' {
			end += 1
		}
		if end < len(text) && text[end] == '"' {
			escapeCount := end - quoteStart
			end = min(logQuotedValueEnd(text, end+1, escapeCount, '"')+escapeCount, len(text))
		}
		if end < len(text) {
			end += 1
		}
	}
	if end == start || isLogMask(text[start:end]) {
		return -1, -1
	}
	return start, end
}

// Whether value is a word in small letters, with a sentence's marks after it.
func isLogSmallWord(value []byte) bool {
	for _, b := range bytes.TrimRight(value, ".:!?") {
		if b < 'a' || 'z' < b {
			return false
		}
	}
	return true
}

// The credential after a header's scheme that begins at i, where no name is
// before it: a Bearer that looks generated, and a Basic that is a login.
func logSchemeSecret(text []byte, from int, i int) (int, int) {
	if from < i && isLogAlnumByte(text[i-1]) {
		return -1, -1
	}
	basic := bytes.HasPrefix(text[i:], []byte("Basic "))
	if !basic && !bytes.HasPrefix(text[i:], []byte("Bearer ")) {
		return -1, -1
	}
	start := i + bytes.IndexByte(text[i:], ' ')
	for start < len(text) && text[start] == ' ' {
		start += 1
	}
	end := logStructValueEnd(text, start)
	if isLogTokenForm(text, start, end) || !isLogSecretGenerated(text[start:end]) && !(basic && isLogBasicLogin(text[start:end])) {
		return -1, -1
	}
	return start, end
}

// Whether value is a name and a password in base64, name:password.
func isLogBasicLogin(value []byte) bool {
	if logSecretUserMaxLength < len(value) {
		return false
	}
	login := make([]byte, base64.StdEncoding.DecodedLen(len(value)))
	n, _ := base64.StdEncoding.Decode(login, value)
	return 0 < bytes.IndexByte(login[:n], ':')
}

// A hosted proxy's signed id that its host's name begins with, whose dot is at
// i: https://<signed id>.<host>. Whoever has the id can use the proxy.
func logSignedProxyHost(text []byte, from int, i int) (int, int) {
	if i-from < logSignedProxyIdLength || !isLogBase32Byte(text[i-logSignedProxyIdLength]) {
		return -1, -1
	}
	start := i
	for from < start && i-start <= logSignedProxyIdLength && isLogBase32Byte(text[start-1]) {
		start -= 1
	}
	if i-start != logSignedProxyIdLength || from < start && isLogAlnumByte(text[start-1]) || !isLogSecretGenerated(text[start:i]) {
		return -1, -1
	}
	return start, i
}

func isLogBase32Byte(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '2' <= b && b <= '7'
}
