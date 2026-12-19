package log

// Redaction for diagnostic strings. Failure details travel to the event stream,
// the log and CLI reports, and upstream URLs are exactly what must not travel:
// CMS playlists are commonly signed: a leaked signature is a working credential,
// so every detail string passes through Redact. What survives is scheme, host
// and a bounded path; query, fragment and userinfo are removed. Coverage
// boundary: http(s) and stream schemes with signed queries, protocol-relative
// URLs with a query/fragment, and bare key=value credential shapes (the token
// family and other named keys, Bearer) — masked, key kept. An unnamed opaque
// blob cannot be recognized and would travel: the boundary is these shapes, not
// arbitrary secrets. Loose masks are the safe direction; signed URLs never travel.

import (
	"net/url"
	"regexp"
	"strings"
)

// urlPattern matches the URLs that show up in Go error strings. The scheme is
// matched case-insensitively (the character classes contain no letters, so
// (?i) changes nothing else); the second alternative catches protocol-relative
// URLs, but only when they carry a query or fragment, so prose "//docs" stays
// untouched.
var urlPattern = regexp.MustCompile(`(?i)(?:https?|rtmps?|mms|ftp)://[^\s"'<>]+|//[^\s"'<>]*[?#][^\s"'<>]*`)

// credentialPattern matches bare key=value credential forms that appear
// outside any URL (prose or a structured detail). The token family is matched
// with a word/hyphen prefix ([\w-]*token) so access_token=, refresh_token= and
// id_token= are covered; the old \b(token) missed them because "_" is a word
// character, while it still matched the hyphen-joined x-auth-token= — the same
// credential shape, two results. With the prefix both match, consistently.
// "sign" is deliberately not a bare key: the common word ("the sign=
// convention", "/docs/sign=1") is not a credential, and every real sign= lives
// in a URL query, where urlPattern drops the whole query. The \b keeps the
// other keys from matching inside a longer word ("uncookie=" is not "cookie=").
var credentialPattern = regexp.MustCompile(`(?i)\b([\w-]*token|cookie|session|sessionid|auth_key|signature|password|passwd|api_key|api-key|apikey|secret|x-amz-credential)=[^\s&,;"']*`)

// bearerPattern matches the "Authorization: Bearer <value>" header form that
// carries no key=value shape. The value is replaced with the same ellipsis
// placeholder; the word itself is normalized to "Bearer".
var bearerPattern = regexp.MustCompile(`(?i)\bBearer\s+\S+`)

// maxDetailRunes bounds one redacted detail line. A wrapped SQLite error can be
// long; a megabyte of prose in the event stream helps nobody.
const maxDetailRunes = 400

// Redact removes credentials and unbounded blobs from a diagnostic string.
func Redact(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	redacted := urlPattern.ReplaceAllStringFunc(text, redactURL)
	redacted = credentialPattern.ReplaceAllStringFunc(redacted, redactCredential)
	redacted = bearerPattern.ReplaceAllString(redacted, "Bearer …")
	redacted = strings.Join(strings.Fields(redacted), " ")
	runes := []rune(redacted)
	if len(runes) > maxDetailRunes {
		redacted = string(runes[:maxDetailRunes]) + "…"
	}
	return redacted
}

// redactCredential keeps the matched key and replaces its value with the same
// ellipsis placeholder the URL query gets.
func redactCredential(match string) string {
	eq := strings.IndexByte(match, '=')
	return match[:eq] + "=…"
}

// redactURL keeps scheme://host/path and drops everything that can carry a
// signature. Malformed URLs are discarded.
//
// Trailing punctuation that Go error strings glue onto a URL (":", ",", ")",
// ";", ".") is kept as text rather than swallowed into the authority.
func redactURL(raw string) string {
	trailing := ""
	for len(raw) > 0 && strings.ContainsRune(":.,;)]}", rune(raw[len(raw)-1])) {
		trailing = string(raw[len(raw)-1]) + trailing
		raw = raw[:len(raw)-1]
	}
	redacted := redactURLBody(raw)
	return redacted + trailing
}

// redactURLBody does the redacting for a URL without trailing punctuation.
func redactURLBody(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return "…"
	}
	return RedactURL(parsed)
}

// RedactURL masks a parsed URL as a unit, including queries containing spaces.
func RedactURL(parsed *url.URL) string {
	path := parsed.EscapedPath()
	if len(path) > 120 {
		path = path[:120] + "…"
	}
	prefix := parsed.Scheme + "://"
	if parsed.Scheme == "" {
		// Protocol-relative URL: keep the // shape instead of inventing a scheme.
		prefix = "//"
	}
	result := prefix + parsed.Host + path
	if parsed.RawQuery != "" {
		result += "?…"
	}
	if parsed.Fragment != "" {
		result += "#…"
	}
	return credentialPattern.ReplaceAllStringFunc(result, redactCredential)
}
