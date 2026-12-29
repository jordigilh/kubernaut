package security

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

var sensitiveKeys = []string{
	"password", "token", "api_key", "apikey", "secret",
	"authorization", "bearer", "credential", "cookie",
	"private_key", "privatekey", "access_key", "accesskey",
}

// credentialKeyAlternation is the shared credential-key vocabulary for the
// assignment and header patterns below. Compound OAuth names (access_token,
// client_secret, …) must precede their shorter prefixes because Go's regexp
// uses leftmost-first alternation. The patterns deliberately omit a leading
// \b: '_' is a word character, so \b never fires before the key suffix in
// compound names like access_token= (review finding on the first #2801
// pass) — keys suffixed onto larger identifiers (myapp_token=) are
// over-redacted, which is the safe direction for a redactor.
const credentialKeyAlternation = `access[-_]?token|refresh[-_]?token|session[-_]?token|api[-_]?token|id[-_]?token|auth[-_]?token|bearer[-_]?token|client[-_]?secret|token|api[-_]?key|apikey|secret|password|passwd|pwd|authorization|bearer|credentials|credential|cookie|private[-_]?key|privatekey|access[-_]?key|accesskey`

var (
	urlPattern  = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"']+`)
	pathPattern = regexp.MustCompile(`(/[a-zA-Z0-9._-]+){2,}`)
	ipv4Pattern = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?\b`)

	// Value patterns for detecting secrets embedded in arbitrary values.
	jwtPattern    = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}`)
	bearerPattern = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{10,}`)
	base64Secret  = regexp.MustCompile(`[A-Za-z0-9+/]{40,}={0,2}`)

	// credentialAssignPattern matches key=value assignments whose key names
	// a credential (issue #2801): token=…, api_key=…, client-secret=…, and
	// the compound OAuth names (access_token=, client_secret=, …).
	// Compound keys accept -, _ or no separator; matching is case-insensitive
	// and the original key text is preserved for diagnostics. A separate
	// \bkey alternative covers bare key= assignments (issue #2801 names
	// key=… explicitly) while sort_key=/key_name= survive: '_' is a word
	// character, so \b never fires inside those compounds. Quoted values
	// (token="secret") are consumed with their quotes. The unquoted value
	// class excludes [ and ] so an already-redacted marker ([REDACTED])
	// cannot re-match — redaction is idempotent across the up-to-three
	// passes production relays an error through (prom client -> tools ->
	// mcp bridge). Trade-off: a secret containing ']' leaks its tail beyond
	// the first ']' (accepted; real credentials rarely contain ']' — base64
	// uses +, /, =).
	credentialAssignPattern = regexp.MustCompile(`(?i)((?:x-)?(?:` + credentialKeyAlternation + `)|\bkey)[ \t]*=[ \t]*(?:"[^"]+"|'[^']+'|[^\s,;&"'}\[\]]+)`)

	// credentialHeaderPattern matches header/colon-form credential text:
	// an endpoint echoing a rejected auth header emits "X-Auth-Token:
	// <value>" or "Authorization: Basic <base64>" (issue #2801 review),
	// and a JSON envelope embedding the header unmarshals to a quoted form
	// (round-3 review finding). Optional quotes on either side of the colon
	// cover JSON echoes ('{"authorization": "Basic …"}') and quoted header
	// echoes. The bare value must be at least 6 token characters to avoid
	// firing on short prose after a colon. Digest's value is bounded to
	// parameter syntax (key="value" or key=value chains, quoted or
	// unquoted — CodeRabbit PR #2807 finding) so a digest challenge is
	// fully redacted without swallowing trailing diagnostic prose (round-4
	// review finding).
	credentialHeaderPattern = regexp.MustCompile(`(?i)((?:x-)?(?:` + credentialKeyAlternation + `))["']?[ \t]*:[ \t]*["']?(?:(?:basic|bearer|ntlm)[ \t]+[A-Za-z0-9._~+/=-]{8,}|digest[ \t]+[A-Za-z0-9._~+/=-]+=(?:"[^"]*"|[^\s,"]+)(?:(?:[ \t]*,[ \t]*|[ \t]+)[A-Za-z0-9._~+/=-]+=(?:"[^"]*"|[^\s,"]+))*|[A-Za-z0-9._~+/=-]{6,})["']?`)

	// Round-3 review finding: scheme-bearing headers with keys outside the
	// vocabulary leaked; the Basic <base64> shape is distinctive regardless
	// of the header name it was echoed under ("X-Custom-Auth: Basic …",
	// round-3 review finding). The 16+ char threshold is an accepted-risk
	// trade-off: common error prose places 10-14 char words after "basic"
	// ("basic authentication failed" — 14 chars), which a lower threshold
	// would over-redact; custom-key scheme values of 8-15 chars are
	// accepted-risk (real Basic base64 of a minimal user:pass is 12+ chars
	// and typically much longer). UT-AF-2801-023 pins this boundary.
	authSchemeCredentialPattern = regexp.MustCompile(`(?i)\b(?:basic|ntlm)[ \t]+[A-Za-z0-9._~+/=-]{16,}`)

	// basicCredentialPattern matches Basic-credential userinfo echoed
	// without a URL scheme (user:pass@host). urlPattern only fires on
	// scheme://…, so scheme-less user:pass@host shapes reached error
	// surfaces unredacted (issue #2801). Plain user@host addresses have no
	// colon and do not match. The password class is greedy and excludes
	// '/', '?' and '#' but permits '@', ':' and quotes — backtracking then
	// binds the LAST '@' before the host, so passwords containing '@' are
	// fully consumed and URL paths are not crossed. Whole-text JSON
	// payloads must NOT take this raw pass: a bare-colon value before an
	// email-shaped value binds across string boundaries — route them
	// through RedactJSONPayload, which redacts each string value in
	// isolation. The host accepts FQDN, bare IPv4, localhost, bracketed
	// IPv6, and single-label names (user:pass@prometheus) — ipv4Pattern
	// used to run first and rewrite the host out from under this pattern,
	// leaking the password, so redactCredentialShapes now runs before it.
	basicCredentialPattern = regexp.MustCompile(`\b[a-zA-Z0-9._%+-]+:[^\s/?#]+@(?:[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}|\d{1,3}(?:\.\d{1,3}){3}|localhost|\[[0-9a-fA-F:.]+\]|[a-zA-Z0-9-]+)`)
)

const redactedValue = "[REDACTED]"

// RedactMap scrubs values for keys that match known sensitive patterns,
// and also scrubs values whose content matches common secret formats
// (JWTs, bearer tokens, long base64 strings). Returns a new map.
func RedactMap(detail map[string]string) map[string]string {
	if detail == nil {
		return nil
	}
	out := make(map[string]string, len(detail))
	for k, v := range detail {
		if isSensitiveKey(k) {
			out[k] = redactedValue
		} else {
			out[k] = redactValue(v)
		}
	}
	return out
}

// RedactError strips URLs, file paths, stack traces, and credential-shaped
// text (token=value assignments, colon-form credential headers,
// Basic-credential user:pass@host) from error messages. Returns a safe
// summary suitable for client-facing responses and audit logs.
func RedactError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	msg = urlPattern.ReplaceAllString(msg, "[URL_REDACTED]")
	msg = jwtPattern.ReplaceAllString(msg, "[JWT_REDACTED]")
	msg = bearerPattern.ReplaceAllString(msg, "[BEARER_REDACTED]")
	msg = redactCredentialShapes(msg)
	msg = ipv4Pattern.ReplaceAllString(msg, "[HOST_REDACTED]")
	msg = pathPattern.ReplaceAllString(msg, "[PATH_REDACTED]")
	if idx := strings.Index(msg, "\ngoroutine "); idx >= 0 {
		msg = msg[:idx]
	}
	if len(msg) > 256 {
		msg = msg[:256] + "..."
	}
	return msg
}

// RedactText applies value-level pattern matching to detect and redact embedded
// secrets (JWTs, bearer tokens, base64 strings) from arbitrary text output.
// Use for outbound data flowing to external agents or clients. For text that
// is a JSON document, prefer RedactJSONPayload: this raw pass can bind a
// credential shape across JSON string boundaries.
func RedactText(v string) string {
	return redactValue(v)
}

// RedactJSONPayload redacts a JSON document value-by-value: every string leaf
// is redacted in isolation, so a credential shape cannot bind across string
// boundaries (a bare-colon timestamp value before an email-shaped value stays
// two distinct values). A value under a credential-named key masks whole:
// suffix match on the compact vocabulary — a deliberate narrowing of
// RedactMap's substring containment that keeps usage counters
// (total_tokens/prompt_tokens) intact; leading-component compound keys
// (password_hash) are a documented residual covered only when their value is
// credential-shaped. Other non-string leaves pass through untouched. Text
// that fails the JSON guards — invalid UTF-8, a decode error, or trailing
// tokens after the first value — falls back to the raw RedactText pass
// unchanged. A duplicate-key scan runs only when the walk found nothing
// redactable; on the live bridge path payloads are bounded by the 8KiB
// budget, and the replay path serves the full durable text (its parity
// goal), so the token scan costs the same order as the regex passes it
// complements.
// Residuals: a string leaf that itself contains double-encoded JSON is
// redacted as raw text inside that leaf; a duplicate key decodes away its
// earlier occurrence, and such payloads re-marshal so the hidden content is
// removed rather than leaked.
func RedactJSONPayload(text string) string {
	if !utf8.ValidString(text) {
		return redactValue(text)
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return redactValue(text)
	}
	if _, err := dec.Token(); err != io.EOF {
		return redactValue(text)
	}
	if s, ok := doc.(string); ok {
		if rv, hit := redactJSONString(s); hit {
			return marshalJSON(rv, text)
		}
		return text
	}
	// A duplicate key decodes away its earlier occurrence, hiding content
	// from the walk; such payloads always re-marshal so the hidden content
	// is removed rather than leaked back verbatim.
	redacted := redactJSONValue(doc) || hasDuplicateKeys(text)
	if !redacted {
		return text
	}
	return marshalJSON(doc, text)
}

// marshalJSON encodes a redacted document compactly without HTML escaping,
// falling back to the redacted original text if encoding fails.
func marshalJSON(v any, original string) string {
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return redactValue(original)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// hasDuplicateKeys reports whether any JSON object in the text repeats a key,
// which decoding silently collapses (keeping the last occurrence only).
func hasDuplicateKeys(text string) bool {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var stack []*objFrame
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		if done := trackToken(stack, tok); done {
			return true
		}
		stack = adaptStack(stack, tok)
	}
}

// objFrame tracks one object's seen keys and the key/value parity.
type objFrame struct {
	keys    map[string]struct{}
	expectK bool
	// isArray distinguishes array frames (no key tracking).
	isArray bool
}

// trackToken records a key sighting; it reports a duplicate when found.
func trackToken(stack []*objFrame, tok json.Token) bool {
	if len(stack) == 0 {
		return false
	}
	f := stack[len(stack)-1]
	if f.isArray || f.keys == nil {
		return false
	}
	switch t := tok.(type) {
	case string:
		if f.expectK {
			if _, dup := f.keys[t]; dup {
				return true
			}
			f.keys[t] = struct{}{}
		}
		f.expectK = !f.expectK
	default:
		if _, isDelim := tok.(json.Delim); !isDelim {
			f.expectK = !f.expectK
		}
	}
	return false
}

// adaptStack pushes or pops a frame per structural delimiter. Popping back
// to a parent object frame ends a value (scalar or container), so the parent
// expects a key again.
func adaptStack(stack []*objFrame, tok json.Token) []*objFrame {
	d, ok := tok.(json.Delim)
	if !ok {
		return stack
	}
	switch d {
	case '{':
		return append(stack, &objFrame{keys: map[string]struct{}{}, expectK: true})
	case '[':
		return append(stack, &objFrame{isArray: true})
	case '}', ']':
		if len(stack) > 0 {
			stack = stack[:len(stack)-1]
		}
		if len(stack) > 0 {
			if parent := stack[len(stack)-1]; !parent.isArray {
				parent.expectK = true
			}
		}
	}
	return stack
}

// redactJSONValue walks a decoded JSON document in place, redacting every
// string leaf and every map key through the raw value-level pass. It reports
// whether any redaction occurred; secret-free documents are returned to the
// caller byte-identical. Renamed keys that collide with a sibling are
// disambiguated with numbered suffixes (#1, #2, ...) so no entry is silently
// dropped and colliding output stays bounded.
// Residual: a redacted document re-marshals with Go's sorted map-key order.
func redactJSONValue(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		return redactJSONObject(t)
	case []any:
		return redactJSONArray(t)
	}
	return false
}

func redactJSONObject(obj map[string]any) bool {
	redacted := false
	redactedKeys := make(map[string]string, len(obj))
	for k, val := range obj {
		rk, _ := redactJSONString(k)
		redactedKeys[k] = rk
		if rk != k {
			redacted = true
		}
		if redactJSONLeaf(obj, k, val) {
			redacted = true
		}
	}
	if redacted {
		renameRedactedKeys(obj, redactedKeys)
	}
	return redacted
}

// renameRedactedKeys renames every key through its redacted form, applying
// numbered suffixes (#1, #2, ...) when siblings collide so no entry drops.
func renameRedactedKeys(obj map[string]any, redactedKeys map[string]string) {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	renamed := make(map[string]any, len(obj))
	nextSuffix := make(map[string]int, len(obj))
	for _, k := range keys {
		candidate := suffixCandidate(redactedKeys[k], nextSuffix, renamed)
		renamed[candidate] = obj[k]
	}
	for k := range obj {
		delete(obj, k)
	}
	for k, v := range renamed {
		obj[k] = v
	}
}

// suffixCandidate returns the first non-colliding name for a redacted key.
func suffixCandidate(rk string, nextSuffix map[string]int, renamed map[string]any) string {
	for {
		candidate := rk
		if n, seen := nextSuffix[rk]; seen {
			candidate = fmt.Sprintf("%s#%d", rk, n)
		}
		nextSuffix[rk]++
		if _, exists := renamed[candidate]; !exists {
			return candidate
		}
	}
}

func redactJSONArray(arr []any) bool {
	redacted := false
	for i, val := range arr {
		if s, ok := val.(string); ok {
			if rv, hit := redactJSONString(s); hit {
				arr[i] = rv
				redacted = true
			}
		} else if redactJSONValue(val) {
			redacted = true
		}
	}
	return redacted
}

func redactJSONLeaf(obj map[string]any, k string, val any) bool {
	if isCredentialJSONKey(k) {
		if s, ok := val.(string); ok {
			if s != "" {
				obj[k] = redactedValue
				return true
			}
			return false
		}
		obj[k] = redactedValue
		return true
	}
	if s, ok := val.(string); ok {
		if rv, hit := redactJSONString(s); hit {
			obj[k] = rv
			return true
		}
		return false
	}
	return redactJSONValue(val)
}

// redactJSONString redacts one decoded JSON string value. It checks both the
// decoded form and the JSON-encoded form: a credential carrying an escaped
// whitespace byte (pa\nssword@host) hides from the whitespace-excluding
// patterns in decoded form but matches in encoded form. Whole-leaf masking
// when only the encoded form matches: partial redaction cannot map encoded
// spans back to decoded bytes, and over-redaction is the safe direction.
// Accepted-risk false positives: benign multi-line values whose encoded form
// accidentally matches (e.g. Bearer abc\ndefgh) mask whole.
func redactJSONString(s string) (string, bool) {
	decodedHit := false
	if rv := redactValue(s); rv != s {
		s = rv
		decodedHit = true
	}
	encoded, err := json.Marshal(s)
	if err != nil {
		return s, decodedHit
	}
	if rv := redactValue(string(encoded)); rv != string(encoded) {
		return redactedValue, true
	}
	return s, decodedHit
}

// isCredentialJSONKey reports whether a JSON object key names a credential.
// Suffix match on the separator-stripped key against the compact credential
// vocabulary: db_password, user_token and x-api-key mask (the credential
// word is a trailing whole component), while usage counters like
// total_tokens and prompt_tokens survive (their trailing component is the
// plural "tokens", absent from the vocabulary).
func isCredentialJSONKey(k string) bool {
	normalized := strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(k))
	for entry := range credentialJSONKeys {
		if strings.HasSuffix(normalized, entry) {
			return true
		}
	}
	return false
}

// credentialJSONKeys is the walk's exact-match vocabulary, derived from
// credentialKeyAlternation with the [-_]? optional-separator construct
// removed, so api_key, api-key and apikey all match their compact form.
var credentialJSONKeys = func() map[string]struct{} {
	m := map[string]struct{}{}
	for _, alt := range strings.Split(credentialKeyAlternation, "|") {
		m[strings.ReplaceAll(alt, "[-_]?", "")] = struct{}{}
	}
	return m
}()

// redactValue applies value-level pattern matching to detect and redact
// embedded secrets regardless of the map key.
func redactValue(v string) string {
	if jwtPattern.MatchString(v) {
		v = jwtPattern.ReplaceAllString(v, "[JWT_REDACTED]")
	}
	if bearerPattern.MatchString(v) {
		v = bearerPattern.ReplaceAllString(v, "[BEARER_REDACTED]")
	}
	v = redactCredentialShapes(v)
	if base64Secret.MatchString(v) && looksLikeSecret(v) {
		return redactedValue
	}
	return v
}

// redactCredentialShapes strips credential-shaped text from arbitrary text:
// token=value-style assignments (keeping the key for diagnostics),
// header/colon-form credential text, and scheme-less Basic-credential
// user:pass@host shapes (issue #2801). Shared by RedactError and redactValue
// so error surfaces and value surfaces get the same protection
// (OWASP ASVS V7.3.1 — no sensitive data in output; FedRAMP SI-10/AU-3;
// SOC2 CC7.2 — failure reconstruction without leaking credentials;
// BR-AUDIT-005).
func redactCredentialShapes(v string) string {
	// The key-independent scheme pattern runs first so a scheme-bearing
	// assignment value (Authorization=Basic <b64>) is consumed whole before
	// the assignment pattern can split it at the space (CodeRabbit PR
	// #2807 finding). Complete userinfo (user:pass@host) runs next, before
	// the header and assignment passes: those passes can partially consume
	// userinfo-bearing text (an embedded key= value, or a header-shaped
	// label like "password: operator:") and destroy the user:pass@host
	// shape the userinfo pass needs, leaking the password (CodeRabbit
	// thread PRRT_...BC1G2). Standalone assignments are unaffected — the
	// userinfo pass only fires on user:pass@host shapes.
	v = authSchemeCredentialPattern.ReplaceAllString(v, "[CREDENTIAL_REDACTED]")
	v = basicCredentialPattern.ReplaceAllString(v, "[CREDENTIAL_REDACTED]")
	v = credentialHeaderPattern.ReplaceAllString(v, "$1: [REDACTED]")
	v = credentialAssignPattern.ReplaceAllString(v, "$1=[REDACTED]")
	return v
}

// redactedError carries a redacted message while preserving a context
// sentinel (Canceled/DeadlineExceeded) for errors.Is callers (issue #2801:
// a plain errors.New rewrite destroys wrap chains, which forced the
// substring fallback in severity.rulesFailureClass, #2800).
type redactedError struct {
	msg      string
	sentinel error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.sentinel }

// RedactErrorPreserving returns err's message redacted through the same
// passes as RedactError, as an error value that preserves the
// context.Canceled/DeadlineExceeded sentinel for errors.Is callers.
// Non-sentinel errors come back as plain redacted errors. Returns nil for
// nil. Shared by the prom client's redactErr and the tools-layer error
// relay so cancellation classification survives redaction end-to-end
// (issue #2801; FedRAMP AU-3).
func RedactErrorPreserving(err error) error {
	if err == nil {
		return nil
	}
	var sentinel error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		sentinel = context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		sentinel = context.Canceled
	}
	if sentinel == nil {
		return errors.New(RedactError(err))
	}
	return &redactedError{msg: RedactError(err), sentinel: sentinel}
}

// looksLikeSecret heuristically checks if a value is entirely (or nearly) a
// base64 secret vs legitimate data like a description or error message.
func looksLikeSecret(v string) bool {
	if len(v) < 40 {
		return false
	}
	nonAlnum := 0
	for _, r := range v {
		if r == ' ' || r == '\n' || r == '\t' {
			nonAlnum++
		}
	}
	return float64(nonAlnum)/float64(len(v)) < 0.05
}

func isSensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	for _, s := range sensitiveKeys {
		if strings.Contains(lower, s) {
			return true
		}
	}
	return false
}
