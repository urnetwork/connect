package connect

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/publicsuffix"
)

// Domain names in logs that leave a device: the sites a person visits, which
// the device looks up and dials. A log that leaves the device (a support
// upload, and the server's copy of it) replaces each with a token of that
// upload, as it replaces ids, so support sees that one site kept failing and
// never which site (owner, 2026-12-08: "Mask them everywhere"). URnetwork's own
// service domains stay as written.
//
// A name is a run of letters, of any script, digits, hyphens, underscores and
// dots, so an internationalized name is masked whole. It is a domain when it
// ends, in any case, in a suffix of the public suffix list
// (golang.org/x/net/publicsuffix) with a label before it. A word run onto a
// domain by a hyphen or an underscore (synthetic-site.com-failed) is not part
// of it. A file whose extension is also a top-level domain (README.md, main.py,
// libgojni.so) reads as a domain and is masked: masking a file's name costs a
// support reader little, and keeping a site's name would leak it. A name is
// left as written when it is:
//   - a path segment: just after a "/" or a "\" that does not begin a url's
//     host ("//"), as in /pkg/mod/github.com/... Not when a port follows it,
//     when a protocol is before the "/" (tcp/synthetic-site.com:443), or when
//     the "\" is an escape of quoted text (%q's \t, \n, \x1b, é): those
//     are hosts;
//   - a Go module or symbol path: just before a "/", without "//" or "@" in
//     front, where the path names a module version or a Go symbol, as in
//     github.com/urnetwork/connect@v1.2.3, gopkg.in/yaml.v3 or
//     github.com/urnetwork/connect.(*Transport).run. A site's name before any
//     other path is masked;
//   - a package or bundle name: three or more labels whose first is one of
//     LogDomainSettings.ReverseDomainPrefixes, as in com.bringyour.network or
//     java.lang.Thread.run;
//   - a Go qualified identifier: a lower case package and an exported name
//     with a small letter in it, as in time.Now or http.Client;
//   - a glog symlink: a lower case program name, then a severity in the
//     capitals glog writes, as in urnetwork.INFO;
//   - not a name at all: a version (v1.2.3, go1.27.4), an address, a number
//     with a unit (1.5s) never ends in a letters-only label.
//
// A name under a top-level domain the public suffix list does not hold, such
// as .local, .test or .example, is not a site and is left as written. So is a
// file's name whose extension is one of LogDomainSettings.FileExtensions,
// which holds no top-level domain, without the suffix lookup.
//
// The scan is one pass over the text that allocates only for a domain it
// replaces, and its work is linear in the text (TestScrubLogDomainsWorkIsLinear).
type LogDomainSettings struct {
	// URnetwork's own service domains. A name that is one of these, or below
	// one, is kept as written.
	ServiceDomains []string
	// The first labels of package and bundle names: reverse-domain bundle
	// ids, and java and android packages.
	ReverseDomainPrefixes []string
	// The extensions of files that log lines name, none of them a top-level
	// domain. A name ending in one is a file's name, kept as written without
	// the suffix lookup, which allocates for every name it reads; most log
	// lines name a source file (glog's transport.go:1692). An extension that
	// is also a top-level domain, as md, py, sh, so, java and pid are, does
	// not belong here: a site can have that name, so such a file's name is
	// masked.
	FileExtensions []string
	// Deprecated: unused. A shared library's file name is kept by
	// FileExtensions, as any file's is; one whose extension is also a
	// top-level domain, as libgojni.so, is masked.
	SharedLibraryExtensions []string
	// Bytes. The most of the path after a name that is read to tell a Go
	// module or symbol path from a site's path. A frame's symbol path reaches
	// its "(" well within this; a path that does not reach a module version or
	// a symbol within it is a site's, and its name is masked. It bounds the
	// work per name. Non-positive reads no path, so every name before a path
	// is masked.
	MaxModulePathLength int
}

func DefaultLogDomainSettings() *LogDomainSettings {
	return &LogDomainSettings{
		ServiceDomains: []string{
			"bringyour.com",
			"ur.network",
			"ur.io",
			"lag.dev",
			"ww.dev",
		},
		ReverseDomainPrefixes: []string{
			"com", "org", "net", "io",
			"java", "javax", "android", "androidx", "kotlin", "kotlinx",
			"dalvik", "libcore", "sun", "jdk",
		},
		FileExtensions: []string{
			"go", "s", "c", "h", "cpp", "hpp", "m", "swift", "kt", "kts",
			"gradle", "js", "mjs", "ts", "tsx", "jsx", "markdown", "txt", "log",
			"json", "yaml", "yml", "toml", "ini", "cfg", "conf", "xml", "html",
			"htm", "css", "proto", "pb", "mod", "sum", "bash", "zsh", "pdf",
			"png", "jpg", "jpeg", "gif", "svg", "webp", "ico", "mp3", "mp4",
			"wav", "gz", "tgz", "tar", "xz", "dmg", "pkg", "deb", "rpm", "apk",
			"aab", "ipa", "exe", "dll", "dylib", "wasm", "bin", "dat", "db",
			"sqlite", "plist", "lock", "pem", "crt", "tmp", "bak", "patch",
			"diff", "out", "sock",
		},
		MaxModulePathLength: 128,
	}
}

// glog's severities, in the capitals it writes them in, which end its
// symlinks' and files' names
var logDomainGlogSeverities = []string{"INFO", "WARNING", "ERROR", "FATAL"}

// The protocols written before a "/" and a host, as Go's net errors and
// connection names write them (tcp/synthetic-site.com:443).
var logDomainHostProtocols = []string{"tcp", "tcp4", "tcp6", "udp", "udp4", "udp6", "ip", "ip4", "ip6", "tls", "quic", "dns"}

// The longest name the public suffix lookup is given. A domain name is at most
// 253 bytes (RFC 1035).
const logDomainMaxNameLength = 253

// The top-level labels reserved for names that are never sites: test,
// example, invalid and localhost (RFC 6761), local (RFC 6762) and internal
// (ICANN, for private networks). A name under one is left as written without
// the suffix lookup, as a router's myrouter.local is.
var logDomainSpecialUseLabels = []string{"test", "example", "invalid", "localhost", "local", "internal"}

// Replaces each domain name in text with token(name), where name is the domain
// in lower case without a trailing dot. Everything else is kept byte for byte,
// and text without a domain is returned as is. Run it after ScrubLogIdsFunc,
// so an email's domain goes with the email.
func ScrubLogDomainsFunc(text []byte, settings *LogDomainSettings, token func(domain []byte) []byte) []byte {
	scrubbed, _ := scanLogDomains(text, settings, token)
	return scrubbed
}

// ScrubLogDomainsFunc, and its work: the bytes it examined, so a test can
// bound the work by the length of the text.
func scanLogDomains(text []byte, settings *LogDomainSettings, token func(domain []byte) []byte) ([]byte, int) {
	// every domain has a dot (an escape before a name is cut, never read as
	// one), so text without one, as a stack's goroutine line, has none
	if bytes.IndexByte(text, '.') < 0 {
		return text, len(text)
	}
	var out []byte
	copied := 0
	work := 0
	replace := func(start int, end int) {
		if out == nil {
			out = make([]byte, 0, len(text)+16)
		}
		out = append(out, text[copied:start]...)
		out = append(out, token(bytes.ToLower(text[start:end]))...)
		copied = end
	}
	for i := 0; i < len(text); {
		size, inName := logDomainCharAt(text, i)
		if !inName {
			i += size
			continue
		}
		start := i
		for i < len(text) {
			size, inName := logDomainCharAt(text, i)
			if !inName {
				break
			}
			i += size
		}
		end := i
		work += end - start
		// a name's leading and trailing dots and hyphens are not its own
		// (".synthetic-site.com", the fully qualified "synthetic-site.com.",
		// a flag's "-")
		for start < end && (text[start] == '.' || text[start] == '-') {
			start += 1
		}
		for start < end && (text[end-1] == '.' || text[end-1] == '-') {
			end -= 1
		}
		if end <= start {
			continue
		}

		// after an escape of quoted text, the name starts after the escape,
		// and it is a host wherever it is
		if escapeLength := logDomainEscapeLength(text, start, end); 0 < escapeLength {
			if nameEnd, nameWork := logDomainEnd(text, start+escapeLength, end, true, settings); 0 < nameEnd {
				work += nameWork
				replace(start+escapeLength, nameEnd)
				continue
			} else {
				work += nameWork
			}
		}
		nameEnd, nameWork := logDomainEnd(text, start, end, false, settings)
		work += nameWork
		if 0 < nameEnd {
			replace(start, nameEnd)
		}
	}
	if out == nil {
		return text, work
	}
	return append(out, text[copied:]...), work
}

// The size of the character at text[i], and whether it can be part of a name:
// an ascii letter or digit, a hyphen, an underscore or a dot, or a letter, mark
// or digit of another script. Other characters, such as quotation marks and
// arrows, end a name.
func logDomainCharAt(text []byte, i int) (int, bool) {
	b := text[i]
	if b < utf8.RuneSelf {
		return 1, isLogAsciiLetter(b) || isLogDigitByte(b) || b == '-' || b == '_' || b == '.'
	}
	r, size := utf8.DecodeRune(text[i:])
	return size, r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsDigit(r))
}

// The end of the domain that starts the name text[start:end], or 0 when it
// starts none, and the work of finding it. The domain is the whole name, or,
// when a word is run onto its top-level label by a hyphen or an underscore,
// the name before that word. host says the name is placed as a host whatever
// is around it (after an escape of quoted text).
func logDomainEnd(text []byte, start int, end int, host bool, settings *LogDomainSettings) (int, int) {
	work := 0
	if isLogDomain(text, start, end, host, settings, &work) {
		return end, work
	}
	lastDot := bytes.LastIndexByte(text[start:end], '.')
	if lastDot < 0 {
		return 0, work
	}
	topStart := start + lastDot + 1
	for cut := topStart + 1; cut < end; cut += 1 {
		if text[cut] == '-' || text[cut] == '_' {
			work += cut - topStart
			if isLogDomain(text, start, cut, host, settings, &work) {
				return cut, work
			}
			break
		}
	}
	return 0, work
}

// The length of the escape that text[start:end] starts with when a "\" before
// it is an escape of quoted text (an odd count of "\"s, as %q writes "\t"
// against "\\"), or 0: \a \b \f \n \r \t \v, \x and 2 hex digits, \u and 4,
// \U and 8.
func logDomainEscapeLength(text []byte, start int, end int) int {
	backslashCount := 0
	for i := start - 1; 0 <= i && text[i] == '\\'; i -= 1 {
		backslashCount += 1
	}
	if backslashCount%2 == 0 {
		return 0
	}
	hexLength := 0
	switch text[start] {
	case 'a', 'b', 'f', 'n', 'r', 't', 'v':
		return 1
	case 'x':
		hexLength = 2
	case 'u':
		hexLength = 4
	case 'U':
		hexLength = 8
	default:
		return 0
	}
	if end < start+1+hexLength {
		return 0
	}
	for _, b := range text[start+1 : start+1+hexLength] {
		if !isLogHexByte(b) {
			return 0
		}
	}
	return 1 + hexLength
}

// Whether text[start:end], a name without leading or trailing dots or hyphens,
// is a domain to replace, given where it sits in text (this file's header).
// Adds the bytes it examined to work.
func isLogDomain(text []byte, start int, end int, host bool, settings *LogDomainSettings, work *int) bool {
	name := text[start:end]
	*work += len(name)
	if logDomainMaxNameLength < len(name) {
		return false
	}

	// the labels: none empty or longer than 63 bytes, none starting or ending
	// with a hyphen
	labelCount := 0
	firstLabelEnd := -1
	topStart := 0
	labelStart := 0
	nonAscii := false
	for i := 0; i <= len(name); i += 1 {
		if i < len(name) && name[i] != '.' {
			nonAscii = nonAscii || utf8.RuneSelf <= name[i]
			continue
		}
		label := name[labelStart:i]
		if len(label) == 0 || 63 < len(label) || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		labelCount += 1
		if firstLabelEnd < 0 {
			firstLabelEnd = i
		}
		topStart = labelStart
		labelStart = i + 1
	}
	if labelCount < 2 {
		return false
	}
	firstLabel := name[:firstLabelEnd]
	topLabel := name[topStart:]
	if len(topLabel) < 2 {
		return false
	}
	// a top-level label is letters only, or punycode
	if !(4 < len(topLabel) && strings.EqualFold(string(topLabel[:4]), "xn--")) {
		for _, b := range topLabel {
			if !isLogAsciiLetter(b) {
				return false
			}
		}
	}
	if labelCount == 2 {
		if isLogDomainGlogSymlink(firstLabel, topLabel) {
			return false
		}
		if isLogDomainGoPackage(firstLabel) && isLogDomainGoExportedName(topLabel) {
			return false
		}
	}
	if 3 <= labelCount && containsLogDomainLabelFold(settings.ReverseDomainPrefixes, firstLabel) {
		return false
	}
	if containsLogDomainLabelFold(settings.FileExtensions, topLabel) || containsLogDomainLabelFold(logDomainSpecialUseLabels, topLabel) {
		return false
	}
	if !host && !logDomainPlacedAsHost(text, start, end, settings, work) {
		return false
	}

	var lowerBuffer [logDomainMaxNameLength]byte
	lower := lowerBuffer[:len(name)]
	for i, b := range name {
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		lower[i] = b
	}
	if nonAscii && 0 <= bytes.IndexFunc(lower, unicode.IsUpper) {
		// the suffix lookup reads the name in lower case
		lower = bytes.ToLower(name)
	}
	lowerName := string(lower)
	suffix, icann := publicsuffix.PublicSuffix(lowerName)
	// an unlisted top-level label is its own suffix under the default rule,
	// outside the icann section; every listed private suffix has a dot
	if !icann && !strings.Contains(suffix, ".") {
		return false
	}
	if len(lowerName) <= len(suffix) {
		// a public suffix alone, such as co.uk, names no site
		return false
	}
	for _, serviceDomain := range settings.ServiceDomains {
		if lowerName == serviceDomain || strings.HasSuffix(lowerName, "."+serviceDomain) {
			return false
		}
	}
	return true
}

// Whether the name text[start:end] sits where a host does rather than where a
// path segment or a Go module or symbol path does (this file's header). Adds
// the bytes it examined to work.
func logDomainPlacedAsHost(text []byte, start int, end int, settings *LogDomainSettings, work *int) bool {
	if 2 <= start && text[start-1] == '/' && text[start-2] == '/' || 1 <= start && text[start-1] == '@' {
		// a url's host, or the host after a user's name or an email's
		return true
	}
	if 0 < start && (text[start-1] == '/' || text[start-1] == '\\') {
		// a path segment, unless a port follows it or a protocol is before
		// the "/"
		if end+1 < len(text) && text[end] == ':' && isLogDigitByte(text[end+1]) {
			return true
		}
		return text[start-1] == '/' && logDomainProtocolBefore(text, start-1)
	}
	if end < len(text) && text[end] == '/' {
		return !logDomainGoPathAt(text, end, settings.MaxModulePathLength, work)
	}
	return true
}

// Whether the word before the "/" at slash is a protocol a host follows
// (logDomainHostProtocols), standing apart from what is before it.
func logDomainProtocolBefore(text []byte, slash int) bool {
	wordStart := slash
	for 0 < wordStart && slash-wordStart < 4 && (isLogAsciiLetter(text[wordStart-1]) || isLogDigitByte(text[wordStart-1])) {
		wordStart -= 1
	}
	if wordStart == slash || 0 < wordStart && (isLogAlnumByte(text[wordStart-1]) || strings.IndexByte("/\\._-", text[wordStart-1]) >= 0) {
		return false
	}
	return containsLogDomainLabelFold(logDomainHostProtocols, text[wordStart:slash])
}

// Whether the path that starts at the "/" at slash names a Go module version
// or a Go symbol within maxLength bytes: "@v" and a digit (a module version),
// ".(" (a method's frame), or a last segment that is a package and an exported
// symbol, a call, or a gopkg.in version (pkg.Symbol, pkg.f(...), yaml.v3).
// Adds the bytes it examined to work.
func logDomainGoPathAt(text []byte, slash int, maxLength int, work *int) bool {
	end := slash
	for end < len(text) && end-slash < maxLength && isLogDomainGoPathByte(text[end]) && text[end] != '(' {
		end += 1
	}
	*work += end - slash
	reachedEnd := end == len(text) || !isLogDomainGoPathByte(text[end]) || text[end] == '('
	if !reachedEnd {
		// longer than any symbol path: a site's
		return false
	}
	path := text[slash:end]
	call := end < len(text) && text[end] == '('
	if at := bytes.Index(path, []byte("@v")); 0 <= at && at+2 < len(path) && isLogDigitByte(path[at+2]) {
		return true
	}
	segment := path[bytes.LastIndexByte(path, '/')+1:]
	dot := bytes.IndexByte(segment, '.')
	if dot <= 0 || !isLogDomainGoPackage(segment[:dot]) {
		return false
	}
	symbol := segment[dot+1:]
	switch {
	case call:
		// a function's frame, pkg.f(...) or pkg.(*T).m(...)
		return true
	case 0 < len(symbol) && 'A' <= symbol[0] && symbol[0] <= 'Z':
		// an exported symbol, pkg.Symbol
		return true
	case 2 <= len(symbol) && symbol[0] == 'v' && isLogAllDigits(symbol[1:]):
		// a gopkg.in version, yaml.v3
		return true
	}
	return false
}

// The bytes of a Go module or symbol path: a module path's letters, digits and
// -._~/, a version's @ and +, and a frame's (*Type).method and [...].
func isLogDomainGoPathByte(b byte) bool {
	return isLogAlnumByte(b) || strings.IndexByte("-._~/@+()*[]", b) >= 0
}

func isLogAllDigits(text []byte) bool {
	for _, b := range text {
		if !isLogDigitByte(b) {
			return false
		}
	}
	return 0 < len(text)
}

// Whether label could be a Go package name: lower case letters, digits and
// underscores, starting with a letter.
func isLogDomainGoPackage(label []byte) bool {
	if len(label) == 0 || !('a' <= label[0] && label[0] <= 'z') {
		return false
	}
	for _, b := range label {
		if !('a' <= b && b <= 'z') && !isLogDigitByte(b) && b != '_' {
			return false
		}
	}
	return true
}

// Whether label could be an exported Go name as code writes it: a capital
// first, and a small letter after, as in Now, Client or Infof. A name in
// capitals alone (COM, INFO) is a top-level domain written in capitals.
func isLogDomainGoExportedName(label []byte) bool {
	if len(label) == 0 || !('A' <= label[0] && label[0] <= 'Z') {
		return false
	}
	for _, b := range label[1:] {
		if 'a' <= b && b <= 'z' {
			return true
		}
	}
	return false
}

// Whether firstLabel and topLabel are a glog symlink's name: a program's name
// in lower case, then a severity in glog's capitals, as in urnetwork.INFO.
func isLogDomainGlogSymlink(firstLabel []byte, topLabel []byte) bool {
	if !containsLogDomainLabel(logDomainGlogSeverities, topLabel) {
		return false
	}
	for _, b := range firstLabel {
		if !('a' <= b && b <= 'z') && !isLogDigitByte(b) && b != '-' && b != '_' {
			return false
		}
	}
	return true
}

func containsLogDomainLabel(labels []string, label []byte) bool {
	for _, l := range labels {
		if l == string(label) {
			return true
		}
	}
	return false
}

func containsLogDomainLabelFold(labels []string, label []byte) bool {
	for _, l := range labels {
		if len(l) == len(label) && strings.EqualFold(l, string(label)) {
			return true
		}
	}
	return false
}

// text with name, and every other domain, replaced by "<domain>": for a line a
// device logs at the default level, which names no looked-up domain.
func logTextWithoutDomain(text string, name string, settings *LogDomainSettings) string {
	name = strings.TrimSuffix(strings.TrimSpace(name), ".")
	if name != "" {
		text = strings.ReplaceAll(text, name, "<domain>")
		text = strings.ReplaceAll(text, strings.ToLower(name), "<domain>")
	}
	return string(ScrubLogDomainsFunc([]byte(text), settings, func(domain []byte) []byte {
		return []byte("<domain>")
	}))
}
