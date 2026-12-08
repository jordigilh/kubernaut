package security

import (
	"regexp"
	"strings"
)

var sensitiveKeys = []string{
	"password", "token", "api_key", "apikey", "secret",
	"authorization", "bearer", "credential", "cookie",
	"private_key", "privatekey", "access_key", "accesskey",
}

var (
	urlPattern  = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"']+`)
	pathPattern = regexp.MustCompile(`(/[a-zA-Z0-9._-]+){2,}`)
	ipv4Pattern = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?\b`)

	// Value patterns for detecting secrets embedded in arbitrary values.
	jwtPattern    = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}`)
	bearerPattern = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{10,}`)
	base64Secret  = regexp.MustCompile(`[A-Za-z0-9+/]{40,}={0,2}`)

	// credentialAssignPattern matches key=value assignments whose key names
	// a credential (issue #2801): token=…, api_key=…, client-secret=…, etc.
	// Compound keys accept -, _ or no separator; matching is case-insensitive
	// and the original key text is preserved for diagnostics. Bare "key=" is
	// deliberately excluded: it false-positives on ordinary assignments
	// (sort_key=…, key_name=…).
	credentialAssignPattern = regexp.MustCompile(`(?i)\b(token|api[-_]?key|apikey|secret|password|passwd|pwd|authorization|bearer|credential|credentials|cookie|private[-_]?key|privatekey|access[-_]?key|accesskey)[ \t]*=[ \t]*[^\s,;&"'}\]]+`)

	// basicCredentialPattern matches Basic-credential userinfo echoed
	// without a URL scheme (user:pass@host). urlPattern only fires on
	// scheme://…, so scheme-less user:pass@host shapes reached error
	// surfaces unredacted (issue #2801). Plain user@host addresses have no
	// colon and do not match.
	basicCredentialPattern = regexp.MustCompile(`\b[a-zA-Z0-9._%+-]+:[^\s:@]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}\b`)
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
// text (token=value assignments, Basic-credential user:pass@host) from error
// messages. Returns a safe summary suitable for client-facing responses and
// audit logs.
func RedactError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	msg = urlPattern.ReplaceAllString(msg, "[URL_REDACTED]")
	msg = ipv4Pattern.ReplaceAllString(msg, "[HOST_REDACTED]")
	msg = pathPattern.ReplaceAllString(msg, "[PATH_REDACTED]")
	msg = jwtPattern.ReplaceAllString(msg, "[JWT_REDACTED]")
	msg = bearerPattern.ReplaceAllString(msg, "[BEARER_REDACTED]")
	msg = redactCredentialShapes(msg)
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
// Use for outbound data flowing to external agents or clients.
func RedactText(v string) string {
	return redactValue(v)
}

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
// token=value-style assignments (keeping the key for diagnostics) and
// scheme-less Basic-credential user:pass@host shapes (issue #2801). Shared
// by RedactError and redactValue so error surfaces and value surfaces get
// the same protection (OWASP ASVS V7.3.1 — no sensitive data in output;
// FedRAMP SI-10/AU-3; SOC2 CC7.2 — failure reconstruction without leaking
// credentials; BR-AUDIT-005).
func redactCredentialShapes(v string) string {
	v = credentialAssignPattern.ReplaceAllString(v, "$1=[REDACTED]")
	v = basicCredentialPattern.ReplaceAllString(v, "[CREDENTIAL_REDACTED]")
	return v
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
