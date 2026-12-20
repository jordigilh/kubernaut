/*
Copyright 2026 Jordi Gil.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package mustgather

import (
	"net/url"
	"regexp"
	"strings"
)

// Non-secret field names that would otherwise match a sensitive-key
// pattern (bounded as standalone tokens by protectedSpans below).
var (
	passwordKeys = regexp.MustCompile(`(?i)passwd|password|pwd|secret`)
	// api-key anchored at the key's end so metric names like
	// api_key_rotations survive (password/token use substring matching
	// with explicit exclusions; "api key" substrings are mostly
	// metric-style prefixes, so the anchor is the precise form).
	tokenKeys     = regexp.MustCompile(`(?i)token|authorization|api[_-]?key$|^apikey$`)
	paramNameKeys = regexp.MustCompile(`(?i)password|passwd|pwd|secret|key|token`)
	excludedKeys  = regexp.MustCompile(`(?i)^(automountServiceAccountToken|password_validation_failures|token_expiration_time)$`)

	protectedLiteralRe = regexp.MustCompile(
		`automountServiceAccountToken|password_validation_failures|token_expiration_time`)

	privateKeyRe = regexp.MustCompile(
		// Complete block first; a header with NO closing delimiter masks
		// through the end of the value -- parity with free-text rule 8.
		`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----` +
			`|-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*`)

	// Connection-string CANDIDATE locator. The mask decision is made by
	// net/url parsing (maskConnectionStrings): a candidate that parses
	// masks ONLY the userinfo, preserving host, path and query -- the
	// structural fix for CodeRabbit r4989011464
	// (postgresql://demo:pw@db/app?owner=a@b keeps host, path and
	// query). A candidate that does not parse falls back to greedy-@
	// masking (over-mask direction; never mask less than the rule it
	// replaced). The run class stops at whitespace, double quotes and
	// backticks only: an apostrophe is a legal URL password character
	// (CodeRabbit PR #2893: `postgresql://u:pa'ssword@db` previously
	// truncated at the apostrophe and shipped the password).
	connStringRe = regexp.MustCompile(
		"(?i)\\b(postgresql|postgres|mysql|mongodb|redis|amqp)://[^\\s\"`]*")

	// greedyConnMask is the redact_struct.py greedy-@ fallback: the
	// password group matches @-containing passwords up to the FINAL @
	// delimiter.
	greedyConnMask = regexp.MustCompile(
		`(?i)^(postgresql|postgres|mysql|mongodb|redis|amqp)://([^:/@\s]+):([^@\s]+(@[^@\s]+)*)@`)

	keyLiteralRe = regexp.MustCompile(`\b(sk-proj-|aws-key-|user-key-)[A-Za-z0-9_-]+`)

	// Authorization prefix (key, separators, opening quotes). The VALUE
	// is decided by scanAuthValue: values starting with a bearer keyword
	// are left for bearerHeaderRe; everything else (Basic, raw tokens,
	// embedded-JSON forms) masks the full value run. This restructures
	// redact_struct.py's atomic-group + negative-lookahead construction
	// (RE2 has no lookahead): prefix matches are consumed exactly once
	// and the bearer decision is made by inspection, so the engine cannot
	// backtrack the separator whitespace to dodge it.
	authPrefixRe   = regexp.MustCompile(`(?i)(authorization["'\\]*[ \t]*[:=][ \t]*["'\\]*)`)
	authValueRun   = regexp.MustCompile(`[^\r\n"']+`)
	bearerLeadRe   = regexp.MustCompile(`(?i)^bearer\b`)
	bearerHeaderRe = regexp.MustCompile(
		`(?i)(authorization["'\\]*\s*[:=]\s*["'\\]*bearer\s+)[A-Za-z0-9._+/=-]+`)
	// bearerStandalone: a standalone `bearer <value>` with a 20+ char
	// credential. The value alternatives keep their quote delimiters so
	// the replacement can re-emit them (plain, backslash-escaped, or
	// unterminated). The classes exclude newlines: the old free-text
	// rules were sed (line-based) and never crossed a line boundary, so
	// an unterminated quoted form masks to end of LINE, not end of
	// document. The escaped form's CLOSING delimiter is optional
	// (redact_struct.py parity: an unterminated escaped bearer still
	// masks; a present closer is consumed as content and re-emitted by
	// splitBearerQuotes).
	bearerStandaloneRe = regexp.MustCompile(
		`(?i)\b(bearer[ \t]+)` +
			`(\\"(?:[^"\\\n\r]|\\.){20,}` +
			`|"(?:[^"\\\n\r]|\\.){20,}"?` +
			`|[A-Za-z0-9._+'/=-]{20,})`)

	// Key-side ["'\\]* absorbs the quote characters of embedded
	// JSON/YAML keys (password": ... / password\": ...) so a credential
	// inside a serialized string does not escape. The separator allows a
	// MIXED run after the first = or : (the old free-text rule 2 class
	// [[:space]:=]+): "token == <value>" must not leak the value behind
	// a second =. Longest-first alternation so aws_secret_access_key
	// wins over its secret substring. The value alternatives are ordered
	// so a complete quoted value wins over an unterminated one and a
	// quoted value over a bare run (leftmost-first alternation, matching
	// the Python chain).
	kvSep   = `(["'\\]*[ \t]*[=:][ \t=:]*)`
	kvValue = `"(?:[^"\\]|\\.)*"` +
		`|"(?:[^"\\]|\\.)*` +
		`|'(?:''|[^'])*'?` +
		`|[^\s]+`
	kvPasswordRe = regexp.MustCompile(
		`(?i)(aws_secret_access_key|aws_secret_key|password|passwd|pwd|secret)` + kvSep + `(` + kvValue + `)`)
	kvTokenRe = regexp.MustCompile(
		`(?i)(api[_-]?key|apikey|token)` + kvSep + `(` + kvValue + `)`)

	// Long-run token rule (port of shell rule 2): keyword, a MIXED
	// separator run of whitespace/=/: (the old ERE class
	// [[:space]:=]+ -- "token == <value>" must not leak), then a 20+
	// char credential-shaped value. The single-separator =/:-separated
	// forms are handled by kvPasswordRe/kvTokenRe at any length; this
	// rule covers multi-separator and whitespace-only log forms.
	kvLongRunRe = regexp.MustCompile(
		`(?i)(api[_-]?key|apikey|token|bearer)(["']?[\s=:]+)([A-Za-z0-9_.'+/=-]{20,})`)

	emailRe = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)

	// Free-text-only rules from the shell redactor (rule 7: base64 values
	// under Secret-style keys, gated on the document mentioning
	// kind: Secret; rule 9b: Tekton-style value: members next to
	// sensitive parameter names). The two 9b branches are separate
	// regexes with per-branch replacements (the old shell used two sed
	// expressions; a single alternation would need one shared template
	// that cannot address both branch's groups).
	base64SecretRe = regexp.MustCompile(
		`(?m)^([ \t]+(username|password|token|api[_-]?(key|token)|tls\.(key|crt)):[ \t]+)[A-Za-z0-9+/=.]+(\r?)$`)
	kindSecretRe    = regexp.MustCompile(`(?i)kind:\s*secret`)
	sensitiveWordRe = regexp.MustCompile(`(?i)(PASSWORD|SECRET|KEY|TOKEN)`)
	valueKvDqRe     = regexp.MustCompile(`(value:[ \t]*")(([^"\\]|\\.)*)(")`)
	valueKvSqRe     = regexp.MustCompile(`(value:[ \t]*)'((''|[^'])*)'`)

	// Credential-assignment opener: keyword + separator. The value's own
	// opening quote is NOT absorbed, so valueOpen can see it.
	credKeyRe = regexp.MustCompile(
		`(?i)(password|passwd|pwd|secret|api[_-]?key|apikey|token|authorization)` +
			`["'\\]*[ \t]*[=:]`)
	valueContRe = regexp.MustCompile(`^[-+/.]`)
)

// isWordChar reports whether b is a [A-Za-z0-9_] byte.
func isWordChar(b byte) bool {
	return b == '_' ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9')
}

// protectedSpans returns the [start,end) byte ranges of protected
// literals that stand alone as tokens (bounded by non-word characters) --
// the non-secret FIELD-NAME shape. A literal GLUED to other word
// characters (service_token=automountServiceAccountTokenCred) is the
// start of a credential value and must NOT be shielded, or the assignment
// would lose its value and ship (CodeRabbit r4985726122). RE2 has no
// lookbehind/lookahead, so the boundaries are checked by inspection.
func protectedSpans(value string) [][2]int {
	var spans [][2]int
	for _, loc := range protectedLiteralRe.FindAllStringIndex(value, -1) {
		start, end := loc[0], loc[1]
		if start > 0 && isWordChar(value[start-1]) {
			continue
		}
		if end < len(value) && isWordChar(value[end]) {
			continue
		}
		spans = append(spans, [2]int{start, end})
	}
	return spans
}

// maskString applies the content-pattern chain to one unprotected text
// segment (port of redact_struct.py _apply_rules).
func maskString(text string) string {
	out := privateKeyRe.ReplaceAllString(text, MaskPrivateKey)
	out = maskConnectionStrings(out)
	out = keyLiteralRe.ReplaceAllString(out, `${1}`+MaskToken)
	out = maskAuthHeaders(out)
	out = bearerHeaderRe.ReplaceAllString(out, `${1}`+MaskToken)
	out = maskBearerStandalone(out)
	out = kvReplace(kvPasswordRe, out, MaskPassword)
	out = kvReplace(kvTokenRe, out, MaskToken)
	out = kvLongRunRe.ReplaceAllString(out, `${1}${2}`+MaskToken)
	// CodeRabbit r4989011466: '@' is a hard prerequisite for an email
	// match, so skip the substitution entirely when the segment has
	// none.
	if strings.Contains(out, "@") {
		out = emailRe.ReplaceAllString(out, "@[REDACTED]")
	}
	return out
}

// maskBearerStandalone masks standalone `bearer <value>` credentials,
// preserving the value's own quote delimiters (plain, backslash-escaped
// JSON-in-log forms, or unterminated) so masked output keeps the log
// line's shape and re-masks to itself.
func maskBearerStandalone(text string) string {
	return bearerStandaloneRe.ReplaceAllStringFunc(text, func(m string) string {
		groups := bearerStandaloneRe.FindStringSubmatchIndex(m)
		prefix := m[groups[2]:groups[3]]
		open, closeDelim := splitBearerQuotes(m[groups[4]:groups[5]])
		return prefix + open + MaskToken + closeDelim
	})
}

// splitBearerQuotes strips a bearer value's own quote delimiters and
// returns the opening and closing delimiter strings to re-emit around the
// mask.
func splitBearerQuotes(value string) (open, closeDelim string) {
	switch {
	case strings.HasPrefix(value, `\"`):
		open = `\"`
		value = value[2:]
	case strings.HasPrefix(value, `"`):
		open = `"`
		value = value[1:]
	}
	switch {
	case strings.HasSuffix(value, `\"`):
		closeDelim = `\"`
	case strings.HasSuffix(value, `"`):
		closeDelim = `"`
	}
	return open, closeDelim
}

// kvReplace is the quote-preserving KV replacement: a quoted value keeps
// its quotes, so masked output re-masks to itself (idempotent) and an
// embedded JSON/YAML string keeps its value quoting.
func kvReplace(re *regexp.Regexp, text, mask string) string {
	return re.ReplaceAllStringFunc(text, func(m string) string {
		groups := re.FindStringSubmatchIndex(m)
		key := m[groups[2]:groups[3]]
		sep := m[groups[4]:groups[5]]
		value := m[groups[6]:groups[7]]
		switch {
		case strings.HasPrefix(value, `"`):
			return key + sep + `"` + mask + `"`
		case strings.HasPrefix(value, `'`):
			return key + sep + `'` + mask + `'`
		default:
			return key + sep + mask
		}
	})
}

// maskAuthHeaders implements the AUTH_NONBEARER scan: every
// authorization-key prefix is consumed exactly once; the value run after
// it masks unless it starts with a bearer keyword (those are owned by
// bearerHeaderRe so the `Bearer` keyword stays visible).
func maskAuthHeaders(text string) string {
	var b strings.Builder
	last := 0
	for _, loc := range authPrefixRe.FindAllStringIndex(text, -1) {
		if loc[0] < last {
			continue // inside an already-consumed region
		}
		prefixEnd := loc[1]
		value := ""
		// The value must start immediately after the prefix: an empty
		// value at end of line masks NOTHING (python's AUTH_NONBEARER
		// required at least one value character; an unanchored scan
		// would skip the newline and destroy the NEXT line's diagnostic
		// content).
		if prefixEnd < len(text) && text[prefixEnd] != '\n' && text[prefixEnd] != '\r' {
			if valueLoc := authValueRun.FindStringIndex(text[prefixEnd:]); valueLoc != nil {
				value = text[prefixEnd : prefixEnd+valueLoc[1]]
			}
		}
		if value == "" {
			continue // empty value at end of line: nothing to mask
		}
		if bearerLeadRe.MatchString(value) {
			continue
		}
		b.WriteString(text[last:prefixEnd])
		b.WriteString(MaskToken)
		last = prefixEnd + len(value)
	}
	b.WriteString(text[last:])
	return b.String()
}

// maskConnectionStrings masks userinfo in database connection-string
// candidates. Each candidate run is parsed with net/url: on success only
// the userinfo is masked and host/path/query survive (the r4989011464
// fix); on parse failure the greedy-@ form from redact_struct.py applies
// (mask through the final @; over-mask direction, never under-mask).
func maskConnectionStrings(text string) string {
	return connStringRe.ReplaceAllStringFunc(text, func(candidate string) string {
		masked, ok := maskURLUserinfo(candidate)
		if !ok {
			return greedyConnMask.ReplaceAllString(candidate, `${1}://`+MaskToken+`:`+MaskToken+`@`)
		}
		return masked
	})
}

// maskURLUserinfo parses a connection-string candidate and masks its
// userinfo after validating it with net/url. ok is false when the
// candidate does not parse (caller falls back to the greedy mask). A
// candidate with no userinfo credentials is left untouched (parity with
// the old rule, which required user:pass@).
//
// The splice is byte-level (scheme://[REDACTED]:[REDACTED]@<rest of the
// candidate verbatim>) so the mask keeps its literal shape --
// url.UserPassword would percent-encode the brackets -- and the
// un-redacted host/path/query bytes survive exactly as collected.
//
// Idempotency: a candidate whose userinfo is ALREADY the mask literal
// (the square brackets break url.Parse on re-runs) returns unchanged, so
// a second sanitize pass never destroys the host/path/query context the
// first pass preserved (round-4 review finding 2).
func maskURLUserinfo(candidate string) (string, bool) {
	if alreadyMaskedURLUserinfo(candidate) {
		return candidate, true
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return "", false
	}
	if u.User == nil || !strings.Contains(u.User.String(), ":") {
		return candidate, true // parses; nothing to mask
	}
	if u.User.String() == MaskToken+":"+MaskToken {
		return candidate, true // already masked
	}
	schemeEnd := strings.Index(candidate, "://")
	if schemeEnd < 0 {
		return "", false
	}
	authorityStart := schemeEnd + 3
	authorityEnd := len(candidate)
	for i := authorityStart; i < len(candidate); i++ {
		if candidate[i] == '/' || candidate[i] == '?' || candidate[i] == '#' {
			authorityEnd = i
			break
		}
	}
	// RFC 3986: userinfo ends at the LAST '@' inside the authority, so a
	// password containing '@' masks whole while query '@' (outside the
	// authority) never participates.
	lastAt := strings.LastIndexByte(candidate[authorityStart:authorityEnd], '@')
	if lastAt < 0 {
		return candidate, true
	}
	userinfoEnd := authorityStart + lastAt
	return candidate[:authorityStart] + MaskToken + ":" + MaskToken + "@" + candidate[userinfoEnd+1:], true
}

// alreadyMaskedURLUserinfo reports whether the candidate's authority
// userinfo is exactly the mask literal (used when url.Parse rejects the
// bracketed mask, i.e. on a re-mask pass).
func alreadyMaskedURLUserinfo(candidate string) bool {
	schemeEnd := strings.Index(candidate, "://")
	if schemeEnd < 0 {
		return false
	}
	authorityStart := schemeEnd + 3
	authorityEnd := len(candidate)
	for i := authorityStart; i < len(candidate); i++ {
		if candidate[i] == '/' || candidate[i] == '?' || candidate[i] == '#' {
			authorityEnd = i
			break
		}
	}
	lastAt := strings.LastIndexByte(candidate[authorityStart:authorityEnd], '@')
	if lastAt < 0 {
		return false
	}
	return candidate[authorityStart:authorityStart+lastAt] == MaskToken+":"+MaskToken
}

// Credential-value open states for the protected-literal forward walk.
const (
	stateNone     = ""
	stateDouble   = "double"
	stateSingle   = "single"
	stateUnquoted = "unquoted"
)

// keyMatchStream feeds credential-key match ends in order.
type keyMatchStream struct {
	matches [][]int
	idx     int
	curEnd  int // -1 when exhausted
}

func newKeyMatchStream(value string) *keyMatchStream {
	s := &keyMatchStream{matches: credKeyRe.FindAllStringIndex(value, -1), curEnd: -1}
	if len(s.matches) > 0 {
		s.curEnd = s.matches[0][1]
	}
	return s
}

func (s *keyMatchStream) advance() {
	s.idx++
	if s.idx < len(s.matches) {
		s.curEnd = s.matches[s.idx][1]
	} else {
		s.curEnd = -1
	}
}

// openValueState locates the value opener for the credential key ending
// at keyEnd, bounded by the protected literal at spanStart. It returns
// the open state and the cursor just past the opener. An opener landing
// exactly on the literal counts as open (stateUnquoted at spanStart).
func openValueState(value string, keyEnd, spanStart int) (string, int) {
	j := keyEnd
	for j < spanStart && (value[j] == ' ' || value[j] == '\t') {
		j++
	}
	switch {
	case j >= spanStart:
		return stateUnquoted, spanStart
	case value[j] == '"':
		return stateDouble, j + 1
	case value[j] == '\'' && (j+1 >= spanStart || value[j+1] != '\''):
		// a lone opener (a '' pair right after the separator is an
		// escaped quote inside a single-quoted value)
		return stateSingle, j + 1
	case value[j] == '\\' && j+1 < spanStart && value[j+1] == '"':
		return stateDouble, j + 2 // escaped opener \"
	default:
		return stateUnquoted, j
	}
}

// scanValueToken advances the cursor through value[i:spanStart) while the
// given open state holds, closing the state at the value's terminator.
// It returns the (possibly stateNone) state and the new cursor.
func scanValueToken(value string, i, spanStart int, state string) (string, int) {
	switch state {
	case stateDouble:
		return scanDoubleQuoted(value, i, spanStart)
	case stateSingle:
		return scanSingleQuoted(value, i, spanStart)
	default: // unquoted: ends at ANY whitespace or quote
		return scanUnquoted(value, i, spanStart)
	}
}

func scanDoubleQuoted(value string, i, spanStart int) (string, int) {
	for i < spanStart {
		if value[i] == '\\' {
			i += 2
			continue
		}
		if value[i] == '"' {
			return stateNone, i + 1
		}
		i++
	}
	return stateDouble, i
}

func scanSingleQuoted(value string, i, spanStart int) (string, int) {
	for i < spanStart {
		if value[i] == '\'' {
			if i+1 < spanStart && value[i+1] == '\'' {
				i += 2 // '' escape
				continue
			}
			return stateNone, i + 1
		}
		i++
	}
	return stateSingle, i
}

func scanUnquoted(value string, i, spanStart int) (string, int) {
	for i < spanStart {
		c := value[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '"' || c == '\'' {
			return stateNone, i + 1
		}
		i++
	}
	return stateUnquoted, i
}

// literalOpenStates is the single forward walk deciding, for each
// protected-literal span, whether it sits inside a credential value that
// is still open at the literal's position. O(len(value)) total -- the
// Python reverse rescan (r4987802091 -> r4988189195) was quadratic.
// Semantics preserved: a credential key inside an already-open quoted
// value is TEXT; an unquoted value ends at whitespace/quote; double
// quotes honor backslash escapes; single quotes honor the YAML ” escape;
// an opener landing exactly on the literal counts as open.
func literalOpenStates(value string, spans [][2]int) []bool {
	if len(spans) == 0 {
		return nil
	}
	keys := newKeyMatchStream(value)
	state := stateNone
	i := 0
	states := make([]bool, 0, len(spans))
	for _, span := range spans {
		ls := span[0]
		for i < ls {
			nextState, next, advanced := advanceLiteralScan(value, keys, state, i, ls)
			if !advanced {
				break
			}
			state, i = nextState, next
		}
		if i < ls {
			i = ls
		}
		states = append(states, state != stateNone)
	}
	return states
}

// advanceLiteralScan performs one step of the forward walk toward the
// protected literal at spanStart. advanced is false when the cursor is
// already at spanStart.
func advanceLiteralScan(value string, keys *keyMatchStream, state string, i, spanStart int) (newState string, next int, advanced bool) {
	if i >= spanStart {
		return state, i, false
	}
	// drop key matches that ended before the cursor
	// (consumed as text inside an open value, or straddling this region)
	if keys.curEnd >= 0 && keys.curEnd <= i {
		keys.advance()
		return state, i, true
	}
	if state != stateNone {
		scanned, cursor := scanValueToken(value, i, spanStart, state)
		if cursor < i { // escape overshot the span boundary
			cursor = spanStart
		}
		if scanned != stateNone {
			cursor = spanStart // value still open across the whole region
		}
		return scanned, cursor, true
	}
	if keys.curEnd >= 0 && keys.curEnd <= spanStart {
		nextState, cursor := openValueState(value, keys.curEnd, spanStart)
		keys.advance()
		return nextState, cursor, true
	}
	return state, spanStart, true
}

// MaskStringValue applies content patterns inside a single string value
// of a structured document (port of redact_struct.py mask_string).
// Protected literals in field-name position are reinserted untouched; in
// value position they are masked with their value (over-mask direction,
// never a split-out leak).
func MaskStringValue(value string) string {
	spans := protectedSpans(value)
	if len(spans) == 0 {
		return maskString(value)
	}
	openStates := literalOpenStates(value, spans)

	var out []string
	var segment []string
	last := 0

	flush := func() {
		if len(segment) > 0 {
			out = append(out, maskString(strings.Join(segment, "")))
			segment = segment[:0]
		}
	}

	for idx, span := range spans {
		start, end := span[0], span[1]
		segment = append(segment, value[last:start])
		after := value[end:]
		if openStates[idx] || valueContRe.MatchString(after) {
			// value position: keep the literal inside the segment so it
			// is masked with the value (over-mask direction)
			segment = append(segment, value[start:end])
		} else {
			flush()
			out = append(out, value[start:end])
		}
		last = end
	}
	segment = append(segment, value[last:])
	flush()
	return strings.Join(out, "")
}

// MaskFreeText redacts a complete free-text document (*.log, *.txt,
// unparseable structured files). Boundary policy: mask the COMPLETE
// value -- quoted values mask through their own closing quote
// (escape-aware, so a JSON string embedded in a log line masks whole),
// unterminated quotes mask to end of token, unquoted values mask the
// whole non-space run.
//
// It is MaskStringValue plus the free-text-only shell rules: the
// kind:Secret base64 gate and the Tekton value: gate. Unifying the two
// paths means a free-text file is masked at least as aggressively as any
// structural pass would mask it.
func MaskFreeText(text string) string {
	masked := MaskStringValue(text)
	// Rule 7: base64 values under Secret-style keys, only when the
	// document mentions kind: Secret (the shell gate; structured Secret
	// objects are handled structurally by the walkers).
	if kindSecretRe.MatchString(masked) {
		masked = base64SecretRe.ReplaceAllString(masked, `${1}`+MaskBase64+`${5}`)
	}
	// Rule 9b: value: members next to sensitive parameter names.
	if sensitiveWordRe.MatchString(masked) {
		masked = valueKvDqRe.ReplaceAllString(masked, `${1}********${4}`)
		masked = valueKvSqRe.ReplaceAllString(masked, `${1}'********'`)
	}
	return masked
}
