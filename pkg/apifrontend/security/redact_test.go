package security_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/security"
)

var _ = Describe("RedactMap", func() {
	It("returns nil for nil input", func() {
		Expect(security.RedactMap(nil)).To(BeNil())
	})

	It("returns empty map for empty input", func() {
		result := security.RedactMap(map[string]string{})
		Expect(result).To(BeEmpty())
	})

	It("redacts known sensitive keys (case-insensitive)", func() {
		input := map[string]string{
			"password":      "secret123",
			"API_KEY":       "key-abc",
			"Authorization": "Bearer tok",
			"safe_field":    "visible",
		}
		result := security.RedactMap(input)
		Expect(result["password"]).To(Equal("[REDACTED]"))
		Expect(result["API_KEY"]).To(Equal("[REDACTED]"))
		Expect(result["Authorization"]).To(Equal("[REDACTED]"))
		Expect(result["safe_field"]).To(Equal("visible"))
	})

	It("does not modify the original map", func() {
		input := map[string]string{"token": "original"}
		_ = security.RedactMap(input)
		Expect(input["token"]).To(Equal("original"))
	})

	It("handles keys containing sensitive substrings", func() {
		input := map[string]string{
			"x-api-token":         "val1",
			"db_password_hash":    "val2",
			"user_credential_ref": "val3",
		}
		result := security.RedactMap(input)
		Expect(result["x-api-token"]).To(Equal("[REDACTED]"))
		Expect(result["db_password_hash"]).To(Equal("[REDACTED]"))
		Expect(result["user_credential_ref"]).To(Equal("[REDACTED]"))
	})

	It("redacts JWT tokens in values regardless of key name", func() {
		jwt := "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
		input := map[string]string{"trace_header": jwt}
		result := security.RedactMap(input)
		Expect(result["trace_header"]).To(ContainSubstring("[JWT_REDACTED]"))
		Expect(result["trace_header"]).NotTo(ContainSubstring("eyJ"))
	})

	It("redacts bearer tokens in values", func() {
		input := map[string]string{"debug_info": "got bearer aBcDeFgHiJkLmNoPqRsTuVwXyZ0123456789"}
		result := security.RedactMap(input)
		Expect(result["debug_info"]).To(ContainSubstring("[BEARER_REDACTED]"))
	})

	It("redacts long base64-only strings that look like secrets", func() {
		b64Secret := "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXoxMjM0NTY3ODk="
		input := map[string]string{"payload": b64Secret}
		result := security.RedactMap(input)
		Expect(result["payload"]).To(Equal("[REDACTED]"))
	})

	It("preserves normal values that happen to contain some base64 chars", func() {
		input := map[string]string{"message": "the quick brown fox jumps over the lazy dog and it was great"}
		result := security.RedactMap(input)
		Expect(result["message"]).To(Equal("the quick brown fox jumps over the lazy dog and it was great"))
	})
})

// Issue #2801: a misbehaving Prometheus endpoint can echo credential
// material in its API error envelope ("token=…" assignments and
// Basic-credential user:pass@host shapes), and that text flows to
// agent-visible surfaces (tool results, MCP bridge responses) and the
// audit trail. These specs prove the shared credential pass strips it
// from both RedactError and RedactMap/RedactText values
// (OWASP ASVS V7.3.1: no sensitive data in output; FedRAMP AU-3;
// SOC2 CC7.2 — failure reconstruction without credential leakage;
// BR-AUDIT-005).
var _ = Describe("Credential redaction (#2801)", func() {
	It("UT-AF-2801-001: RedactError strips opaque token=value assignments", func() {
		err := errors.New("rules API error: authentication failed: token=opaqueSecret2801 for tenant prod")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("opaqueSecret2801"))
		Expect(result).To(ContainSubstring("token=[REDACTED]"))
	})

	It("UT-AF-2801-002: RedactError strips key-style assignments case-insensitively with separator variants", func() {
		err := errors.New("alerts API error: rejected API_KEY=fakeKeyVal2801, client-secret=notARealSecret2801 and Password=hunter2801")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("fakeKeyVal2801"))
		Expect(result).NotTo(ContainSubstring("notARealSecret2801"))
		Expect(result).NotTo(ContainSubstring("hunter2801"))
		Expect(result).To(ContainSubstring("API_KEY=[REDACTED]"))
		Expect(result).To(ContainSubstring("client-secret=[REDACTED]"))
		Expect(result).To(ContainSubstring("Password=[REDACTED]"))
	})

	It("UT-AF-2801-003: RedactError strips Basic-credential user:pass@host shapes without a URL scheme", func() {
		err := errors.New("rules API error: auth failed for basicuser:basicpass2801@example.com upstream")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("basicpass2801"))
		Expect(result).To(ContainSubstring("[CREDENTIAL_REDACTED]"))
	})

	It("UT-AF-2801-004: RedactError preserves non-sensitive assignments (false-positive guard)", func() {
		err := errors.New("query API error: invalid expression query=up and count=5, tenant=prod")
		result := security.RedactError(err)
		Expect(result).To(ContainSubstring("query=up"))
		Expect(result).To(ContainSubstring("count=5"))
		Expect(result).To(ContainSubstring("tenant=prod"))
	})

	It("UT-AF-2801-005: RedactMap values share the credential pass", func() {
		input := map[string]string{
			"debug_info": "upstream said token=opaqueSecret2801 to basicuser:basicpass2801@example.com",
		}
		result := security.RedactMap(input)
		Expect(result["debug_info"]).NotTo(ContainSubstring("opaqueSecret2801"))
		Expect(result["debug_info"]).NotTo(ContainSubstring("basicpass2801"))
	})

	// Review finding on the first #2801 pass: '_' is a word character, so
	// a leading \b never fires before the key suffix in compound names
	// like access_token=/client_secret= — the most common OAuth parameter
	// names in echoed auth-failure text passed through unredacted.
	It("UT-AF-2801-010: RedactError strips underscore-compound OAuth credential keys", func() {
		err := errors.New("auth failed: access_token=ghp_ae178B4a16C7e42 and client_secret=superSecretValue99, refresh_token=rt_abc123xyz")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("ghp_ae178B4a16C7e42"))
		Expect(result).NotTo(ContainSubstring("superSecretValue99"))
		Expect(result).NotTo(ContainSubstring("rt_abc123xyz"))
		Expect(result).To(ContainSubstring("access_token=[REDACTED]"))
		Expect(result).To(ContainSubstring("client_secret=[REDACTED]"))
		Expect(result).To(ContainSubstring("refresh_token=[REDACTED]"))
	})

	It("UT-AF-2801-011: RedactError strips Basic credentials with an IPv4 host", func() {
		err := errors.New("auth failed for basicuser:secretpass@10.20.30.40 upstream")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("secretpass"))
	})

	It("UT-AF-2801-012: RedactError strips Basic credentials with localhost and IPv6 hosts", func() {
		err := errors.New("auth failed for basicuser:secretpass@localhost and other:passw0rd@[::1] upstream")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("secretpass"))
		Expect(result).NotTo(ContainSubstring("passw0rd"))
	})

	// Header/colon form: an endpoint echoing a rejected auth header emits
	// "X-Auth-Token: <value>", which neither the assignment pattern (=)
	// nor bearerPattern (needs the literal word "bearer") catches.
	It("UT-AF-2801-013: RedactError strips colon-form credential headers", func() {
		err := errors.New("rejecting request: X-Auth-Token: abc123def456ghi789 and api_key: fe0187a2d4c9b6e3")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("abc123def456ghi789"))
		Expect(result).NotTo(ContainSubstring("fe0187a2d4c9b6e3"))
	})

	It("UT-AF-2801-014: RedactText strips credential assignments and Basic credentials", func() {
		result := security.RedactText("upstream said token=opaqueSecret2801 to basicuser:basicpass2801@example.com")
		Expect(result).NotTo(ContainSubstring("opaqueSecret2801"))
		Expect(result).NotTo(ContainSubstring("basicpass2801"))
	})

	// The prom client and the tools layer rewrite errors through redaction;
	// the rewrite must preserve context cancellation sentinels so
	// errors.Is keeps working for callers (FedRAMP AU-3).
	It("UT-AF-2801-015: RedactErrorPreserving keeps context.Canceled for errors.Is callers", func() {
		wrapped := fmt.Errorf("querying rules: %w", context.Canceled)
		redacted := security.RedactErrorPreserving(wrapped)
		Expect(errors.Is(redacted, context.Canceled)).To(BeTrue())
		Expect(errors.Is(redacted, context.DeadlineExceeded)).To(BeFalse())
	})

	It("UT-AF-2801-016: RedactErrorPreserving returns a plain redacted error without a sentinel", func() {
		plain := errors.New("alerts API error: authentication failed: token=opaqueSecret2801")
		redacted := security.RedactErrorPreserving(plain)
		Expect(errors.Is(redacted, context.Canceled)).To(BeFalse())
		Expect(errors.Is(redacted, context.DeadlineExceeded)).To(BeFalse())
		Expect(redacted.Error()).NotTo(ContainSubstring("opaqueSecret2801"))
	})

	// Round-2 review finding: "Authorization: Basic <base64>" — the
	// canonical shape of an endpoint echoing a rejected auth header —
	// passed every pattern (two-word scheme value, <40-char base64).
	It("UT-AF-2801-018: RedactError strips Authorization/Proxy-Authorization Basic headers", func() {
		err := errors.New("rejecting: Authorization: Basic dXNlcjpwYXNzd29yZA== and Proxy-Authorization: Basic YWxhZGRpbjpvcGVuc2VzYW1l") // #notsecret
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("dXNlcjpwYXNzd29yZA"))
		Expect(result).NotTo(ContainSubstring("YWxhZGRpbjpvcGVuc2VzYW1l"))
	})

	// Round-2 review finding: redaction must be idempotent — production
	// relays the same error through up to three redaction passes
	// (prom client -> tools -> mcp bridge), and the marker must not grow.
	It("UT-AF-2801-019: RedactError is idempotent across repeated passes", func() {
		err := errors.New("rules API error: token=opaqueSecret2801 and X-Auth-Token: abc123def456ghi789 at basicuser:basicpass2801@example.com")
		once := security.RedactError(err)
		twice := security.RedactError(errors.New(once))
		Expect(twice).To(Equal(once))
	})

	// Round-2 review finding (regression guard): a credential landing past
	// the 256-char truncation boundary is cut away with its value never
	// emitted — redaction runs before truncation, so nothing survives.
	It("UT-AF-2801-020: credential beyond the truncation boundary never appears", func() {
		padding := strings.Repeat("x", 260)
		err := errors.New("rules API error: " + padding + " token=verylongsecretvalue1234567890abcd")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("verylongsecretvalue1234567890abcd"))
		Expect(len(result)).To(BeNumerically("<=", 260))
	})

	// Round-2 review finding (regression guard): all three credential
	// shapes on one line must each be stripped.
	It("UT-AF-2801-021: mixed credential shapes on one line are all redacted", func() {
		err := errors.New("auth failed: token=opaqueSecret2801 with X-Auth-Token: abc123def456ghi789 for basicuser:basicpass2801@example.com")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("opaqueSecret2801"))
		Expect(result).NotTo(ContainSubstring("abc123def456ghi789"))
		Expect(result).NotTo(ContainSubstring("basicpass2801"))
	})

	// Round-3 review finding: a quote between key and colon (JSON form) or
	// after the colon (quoted echo) broke the header pattern — an endpoint
	// embedding the rejected header in a JSON envelope unmarshals to
	// exactly this shape.
	It("UT-AF-2801-022: quoted and JSON-form header values are redacted", func() {
		err := errors.New(`rejecting: Authorization: "Basic dXNlcjpwYXNzd29yZA==" and {"authorization": "Basic YWxhZGRpbjpvcGVuc2VzYW1l"}`)
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("dXNlcjpwYXNzd29yZA"))
		Expect(result).NotTo(ContainSubstring("YWxhZGRpbjpvcGVuc2VzYW1l"))
	})

	// Round-3 review finding: scheme-bearing headers whose key is outside
	// the credential vocabulary leaked; the Basic <base64> shape is
	// distinctive regardless of the header name. The second assertion pins
	// the accepted-risk threshold: 16+ char values redact, while common
	// error prose after "basic" ("basic authentication failed" — 14 chars)
	// must survive, so the threshold cannot be lowered casually.
	It("UT-AF-2801-023: scheme credentials are redacted regardless of header name", func() {
		err := errors.New("rejecting: X-Custom-Auth: Basic abcdefghijklmnop1234567890== upstream")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("abcdefghijklmnop1234567890"))

		prose := errors.New("rules API error: basic authentication failed for tenant prod")
		Expect(security.RedactError(prose)).To(ContainSubstring("basic authentication failed"))
	})

	// Round-3 review finding: digest comma-separated params partially
	// survived (the response param is derived from the password).
	It("UT-AF-2801-024: digest challenge parameters are fully redacted", func() {
		err := errors.New(`Authorization: Digest username="admin", realm="api", nonce="abc123def45678", response="a1b2c3d4e5f6a7b8"`)
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("a1b2c3d4e5f6a7b8"))
		Expect(result).NotTo(ContainSubstring("abc123def45678"))
	})

	// Round-4 review finding: the digest value class swallowed trailing
	// diagnostic prose; it is now bounded to parameter syntax, so the
	// post-challenge diagnostic text must survive.
	It("UT-AF-2801-025: digest redaction preserves trailing diagnostic prose", func() {
		err := errors.New(`Authorization: Digest username="a" failed for tenant prod`)
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring(`username="a"`))
		Expect(result).To(ContainSubstring("failed for tenant prod"))
	})

	// CodeRabbit re-review findings on PR #2807:
	// (1) basicCredentialPattern's password class stopped at '@', so a
	// password containing '@' leaked its tail.
	It("UT-AF-2801-027: Basic credentials with '@' in the password are fully redacted", func() {
		err := errors.New("auth failed for user:p@ssw0rd@10.20.30.40 upstream")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("ssw0rd"))
	})

	// (2) single-label hosts (user:pass@prometheus) did not match the host
	// alternation.
	It("UT-AF-2801-028: Basic credentials with single-label hosts are redacted", func() {
		err := errors.New("auth failed for basicuser:secretpass@prometheus upstream")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("secretpass"))
	})

	// (3) unquoted Digest challenge parameters survived the bounded
	// parameter-chain match.
	It("UT-AF-2801-029: unquoted digest challenge parameters are redacted", func() {
		err := errors.New("Authorization: Digest username=admin, realm=api, response=a1b2c3d4e5f6a7b8c9")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("a1b2c3d4e5f6a7b8c9"))
		Expect(result).NotTo(ContainSubstring("username=admin"))
	})

	// (4) a scheme-bearing assignment value (Authorization=Basic <b64>)
	// was split by the assignment pattern before the scheme pattern could
	// fire, leaving the base64 exposed.
	It("UT-AF-2801-030: scheme-bearing assignment values are fully redacted", func() {
		err := errors.New("rejected: Authorization=Basic dXNlcjpwYXNzd29yZA== upstream")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("dXNlcjpwYXNzd29yZA"))
	})

	// (5) quoted assignment values (token="secret") matched nothing: the
	// value class stops at the quote.
	It("UT-AF-2801-031: quoted assignment values are redacted with their quotes", func() {
		err := errors.New(`auth failed: token="quotedSecret2801" and api_key='singleQuoted2801'`) // #notsecret
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("quotedSecret2801"))
		Expect(result).NotTo(ContainSubstring("singleQuoted2801"))
	})

	// (6) bare key= assignments passed through (the vocabulary excludes
	// 'key' to avoid sort_key=/key_name= false positives). A word-boundary
	// alternative redacts bare key= while preserving those compounds.
	It("UT-AF-2801-032: bare key= assignments redact, compound key names survive", func() {
		err := errors.New("request key=bareKeyVal2801 with sort_key=alpha and key_name=beta")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("bareKeyVal2801"))
		Expect(result).To(ContainSubstring("sort_key=alpha"))
		Expect(result).To(ContainSubstring("key_name=beta"))
	})

	// CodeRabbit thread PRRT_...BC1G2: with the assignment/header passes
	// running before the userinfo pass, an assignment embedded inside
	// userinfo text partially destroyed the shape — the full credential
	// was no longer redacted as one unit.
	It("UT-AF-2801-033: userinfo with an embedded assignment redacts as one unit", func() {
		err := errors.New("upstream auth failed for user:prefix-key=opaqueValue@db.example.com")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("opaqueValue"))
		Expect(result).NotTo(ContainSubstring("prefix-key"))
		Expect(result).To(ContainSubstring("[CREDENTIAL_REDACTED]"))
	})

	// CodeRabbit thread PRRT_...BC1G2: a header-shaped label before
	// userinfo ("password: operator:Hunter2@host") let the header pass
	// consume the label and first word, exposing the password.
	It("UT-AF-2801-034: header-shaped label before userinfo does not leak the password", func() {
		err := errors.New("password: operator:Hunter2@db.example.com rejected")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("Hunter2"))
		Expect(result).To(ContainSubstring("[CREDENTIAL_REDACTED]"))
	})

	// Structured payloads redact value-by-value: fields stay intact even
	// when a bare-colon value precedes an email-shaped value.
	It("UT-AF-2953-006: the userinfo shape cannot cross JSON string boundaries", func() {
		payload := `{"name":"rar-rr-approval-e2e","rarUid":"c016492b-5e55-49c6-ab4c-ee49666adee2","armedAt":"2026-12-27T21:51:04Z","decision":"Approved","decidedBy":"e2e-operator@acme.com","decidedAt":"2026-12-27T21:51:06Z"}`
		var out, raw map[string]any
		Expect(json.Unmarshal([]byte(security.RedactJSONPayload(payload)), &out)).To(Succeed())
		Expect(json.Unmarshal([]byte(payload), &raw)).To(Succeed())
		Expect(out).To(Equal(raw),
			"structured approval payloads must survive redaction field-intact")
	})

	// Raw-text credential masking must survive quotes in the password.
	It("UT-AF-2953-007: a user:pass@host with an apostrophe in the password still redacts", func() {
		out := security.RedactText("upstream said user:hun'ter2@db.example.com rejected")
		Expect(out).NotTo(ContainSubstring("hun'ter2"))
		Expect(out).To(ContainSubstring("[CREDENTIAL_REDACTED]"))
	})

	// Raw-text pass: an escaped double quote in the password still redacts.
	It("UT-AF-2953-008: a user:pass@host with a double quote in the password still redacts", func() {
		out := security.RedactText(`upstream said user:hun"ter2@db.example.com rejected`)
		Expect(out).NotTo(ContainSubstring(`hun"ter2`))
		Expect(out).To(ContainSubstring("[CREDENTIAL_REDACTED]"))
	})

	// A credential inside one JSON string value redacts; the JSON around it
	// survives field-intact.
	It("UT-AF-2953-009: an in-value credential redacts without mangling the payload", func() {
		out := security.RedactJSONPayload(`{"summary":"connect admin:hunter2@db.example.com now","decision":"Approved"}`)
		Expect(out).NotTo(ContainSubstring("hunter2"))
		Expect(out).To(ContainSubstring("[CREDENTIAL_REDACTED]"))
		var parsed map[string]any
		Expect(json.Unmarshal([]byte(out), &parsed)).To(Succeed(), "payload must stay parseable")
		Expect(parsed["decision"]).To(Equal("Approved"))
	})

	// An escaped double quote inside a JSON string value still yields a
	// redactable credential once the value is decoded.
	It("UT-AF-2953-010: an escaped-quote credential inside a JSON value redacts", func() {
		out := security.RedactJSONPayload(`{"url":"http://admin:\"hunter2@db.example.com"}`)
		Expect(out).NotTo(ContainSubstring("hunter2"))
		Expect(out).To(ContainSubstring("[CREDENTIAL_REDACTED]"))
	})

	// Non-JSON text takes the raw fallback unchanged in behavior.
	It("UT-AF-2953-011: plain text falls back to the raw pass", func() {
		in := `upstream said token=opaqueSecret2801 to basicuser:basicpass2801@example.com`
		Expect(security.RedactJSONPayload(in)).To(Equal(security.RedactText(in)))
	})

	// Guard rejects: invalid UTF-8, trailing tokens, and a top-level
	// string scalar document.
	It("UT-AF-2953-012: RedactJSONPayload guards fall back to the raw pass", func() {
		invalidUTF8 := "settings: \"admin:hunter2@db.example.com\xff\""
		Expect(security.RedactJSONPayload(invalidUTF8)).To(Equal(security.RedactText(invalidUTF8)))

		trailing := `{"a":"b"} user:hunter2@db.example.com`
		Expect(security.RedactJSONPayload(trailing)).To(Equal(security.RedactText(trailing)))
	})

	It("UT-AF-2953-013: a top-level JSON string document redacts its value", func() {
		out := security.RedactJSONPayload(`"user:hunter2@db.example.com"`)
		Expect(out).NotTo(ContainSubstring("hunter2"))
		Expect(out).To(ContainSubstring("[CREDENTIAL_REDACTED]"))
	})

	// Secret-free documents return byte-identical: no reorder, no reformat.
	It("UT-AF-2953-014: a clean payload is returned byte-identical", func() {
		payload := `{"z":"last","a":"first",  "n": 1,"s":"a <tag> & text"}`
		Expect(security.RedactJSONPayload(payload)).To(Equal(payload),
			"secret-free JSON must not be reformatted")
		Expect(security.RedactJSONPayload(`"hello"`)).To(Equal(`"hello"`),
			"a clean top-level string stays unquoted-verbatim")
	})

	// Credential-shaped keys and credential-named keys both mask.
	It("UT-AF-2953-015: a credential-shaped JSON key redacts", func() {
		out := security.RedactJSONPayload(`{"user:hunter2@db.example.com":"x"}`)
		Expect(out).NotTo(ContainSubstring("hunter2"))
		Expect(out).To(ContainSubstring("[CREDENTIAL_REDACTED]"))
	})

	// A credential-named key masks its value whole; usage counters that
	// merely CONTAIN a credential word survive. Values are the scanner-
	// triaged fixtures this file already uses (.betterleaks.toml rule+path+
	// value allowlists).
	It("UT-AF-2953-019: a credential-named key masks its value", func() {
		out := security.RedactJSONPayload(`{"api_key":"fe0187a2d4c9b6e3","access_token":"opaqueSecret2801","db_password":"secret123","user_token":"quotedSecret2801","x-api-key":"abc123def456ghi789","note":"api_key mention in prose","total_tokens":1500,"prompt_tokens":42}`)
		Expect(out).NotTo(ContainSubstring("fe0187a2d4c9b6e3"))
		Expect(out).NotTo(ContainSubstring("opaqueSecret2801"))
		Expect(out).NotTo(ContainSubstring("secret123"))
		Expect(out).NotTo(ContainSubstring("quotedSecret2801"))
		Expect(out).NotTo(ContainSubstring("abc123def456ghi789"))
		var parsed map[string]any
		Expect(json.Unmarshal([]byte(out), &parsed)).To(Succeed())
		Expect(parsed["api_key"]).To(Equal("[REDACTED]"))
		Expect(parsed["access_token"]).To(Equal("[REDACTED]"))
		Expect(parsed["db_password"]).To(Equal("[REDACTED]"))
		Expect(parsed["user_token"]).To(Equal("[REDACTED]"))
		Expect(parsed["x-api-key"]).To(Equal("[REDACTED]"))
		Expect(parsed["total_tokens"]).To(Equal(float64(1500)),
			"a usage counter that contains 'token' must survive the walk")
		Expect(parsed["prompt_tokens"]).To(Equal(float64(42)))
	})

	// The masking holds for structured values too, not only strings.
	It("UT-AF-2953-020: a credential-named key masks a nested value whole", func() {
		out := security.RedactJSONPayload(`{"password":{"value":"secret123","hint":"note"}}`)
		Expect(out).NotTo(ContainSubstring("secret123"))
		var parsed map[string]any
		Expect(json.Unmarshal([]byte(out), &parsed)).To(Succeed())
		Expect(parsed["password"]).To(Equal("[REDACTED]"))
	})

	// A key carrying an escaped-whitespace credential masks too, matching
	// the string-leaf check.
	It("UT-AF-2953-025: an escaped-whitespace credential in a JSON key masks", func() {
		out := security.RedactJSONPayload(`{"user:pa\nssword@db.example.com":"x"}`)
		Expect(out).NotTo(ContainSubstring("ssword@db.example.com"))
		Expect(out).To(ContainSubstring("[REDACTED]"))
	})

	// Numbered suffixes bound colliding-key output: 1600 collisions must
	// stay proportional, and a legitimate sibling named target#1 survives.
	It("UT-AF-2953-022: colliding redacted keys use bounded numbered suffixes", func() {
		payload := `{"user:hunter0@db.example.com":"v0","[CREDENTIAL_REDACTED]":"original-value"`
		for i := 1; i < 1600; i++ {
			payload += fmt.Sprintf(`,"user:hunter%d@db.example.com":"v%d"`, i, i)
		}
		payload += "}"
		out := security.RedactJSONPayload(payload)
		Expect(len(out)).To(BeNumerically("<", len(payload)*3),
			"colliding-key output must stay proportional, not quadratic")
		var parsed map[string]any
		Expect(json.Unmarshal([]byte(out), &parsed)).To(Succeed())
		Expect(parsed).To(HaveKey("[CREDENTIAL_REDACTED]"))
		Expect(parsed).To(HaveKey("[CREDENTIAL_REDACTED]#1"),
			"a legitimate sibling named target#1 must survive")
		Expect(parsed["[CREDENTIAL_REDACTED]"]).To(Equal("original-value"),
			"the original sibling's value must not be silently dropped")
		Expect(parsed).To(HaveLen(1601), "no entry may be lost to collisions")
	})

	// A credential carrying an escaped whitespace byte evades the decoded
	// pass but matches in encoded form; the whole leaf masks.
	It("UT-AF-2953-023: an escaped-whitespace credential in a JSON value masks", func() {
		out := security.RedactJSONPayload(`{"url":"user:pa\nssword@db.example.com"}`)
		Expect(out).NotTo(ContainSubstring("ssword@db.example.com"))
		var parsed map[string]any
		Expect(json.Unmarshal([]byte(out), &parsed)).To(Succeed())
		Expect(parsed["url"]).To(Equal("[REDACTED]"))
	})

	// Top-level string with escaped whitespace masks too.
	It("UT-AF-2953-024: an escaped-whitespace credential in a top-level string masks", func() {
		out := security.RedactJSONPayload(`"user:pa\nssword@db.example.com"`)
		Expect(out).NotTo(ContainSubstring("ssword@db.example.com"))
		Expect(out).To(ContainSubstring("[REDACTED]"))
	})

	// A secret hidden in a decoded-away duplicate key is removed by the
	// re-marshal, never leaked.
	It("UT-AF-2953-016: a secret in a discarded duplicate key is removed", func() {
		out := security.RedactJSONPayload(`{"a":"x","a":"token=opaqueSecret2801"}`)
		Expect(out).NotTo(ContainSubstring("opaqueSecret2801"))
		var parsed map[string]any
		Expect(json.Unmarshal([]byte(out), &parsed)).To(Succeed())
		Expect(parsed).To(HaveKey("a"))
	})

	// The vocabulary derivation is coupled to credentialKeyAlternation: a
	// regex metacharacter surviving the strip means the alternation evolved
	// incompatibly and the vocabulary is garbage. Fail loudly in the suite.
	It("UT-AF-2953-021: the derived credential vocabulary is compact-form only", func() {
		keys := security.CredentialJSONKeysForTest()
		Expect(keys).NotTo(BeEmpty())
		for _, k := range keys {
			Expect(k).To(MatchRegexp("^[a-z0-9]+$"),
				"entry %q carries regex residue; update the derivation when credentialKeyAlternation changes", k)
		}
		Expect(keys).To(ContainElements("password", "apikey", "accesstoken", "clientsecret"))
	})

	// Renamed keys that collide with a sibling are disambiguated, never
	// overwritten.
	It("UT-AF-2953-017: a key-rename collision keeps both entries", func() {
		out := security.RedactJSONPayload(`{"user:hunter2@db.example.com":"v1","[CREDENTIAL_REDACTED]":"v2"}`)
		var parsed map[string]any
		Expect(json.Unmarshal([]byte(out), &parsed)).To(Succeed())
		Expect(parsed).To(HaveLen(2), "no sibling entry may be silently dropped")
		Expect(parsed).To(HaveKey("[CREDENTIAL_REDACTED]"))
	})

	// Duplicate detection survives container-valued entries.
	It("UT-AF-2953-018: a duplicate after a nested-object value is removed", func() {
		out := security.RedactJSONPayload(`{"data":{"x":1},"key":"user:pass@db.example.com","key":"ok"}`)
		Expect(out).NotTo(ContainSubstring("pass@db.example.com"))
		var parsed map[string]any
		Expect(json.Unmarshal([]byte(out), &parsed)).To(Succeed())
		Expect(parsed).To(HaveKey("key"))
	})
})

var _ = Describe("RedactError", func() {
	It("returns empty string for nil error", func() {
		Expect(security.RedactError(nil)).To(BeEmpty())
	})

	It("strips HTTP URLs from error messages", func() {
		err := errors.New("connection to https://internal.svc:8443/api/v1/secrets failed")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("https://"))
		Expect(result).To(ContainSubstring("[URL_REDACTED]"))
	})

	It("strips non-HTTP URL schemes (postgres, redis, amqp)", func() {
		err := errors.New("dial tcp postgres://admin:secret@db.prod.local:5432/kubernaut failed; also redis://cache.internal:6379/0 is down")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("postgres://"))
		Expect(result).NotTo(ContainSubstring("redis://"))
		Expect(result).NotTo(ContainSubstring("secret"))
		Expect(result).To(ContainSubstring("[URL_REDACTED]"))
	})

	It("strips file paths from error messages", func() {
		err := errors.New("open /etc/kubernetes/pki/ca.crt: permission denied")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("/etc/kubernetes/pki/ca.crt"))
		Expect(result).To(ContainSubstring("[PATH_REDACTED]"))
	})

	It("strips stack traces", func() {
		err := errors.New("panic: nil pointer\ngoroutine 1 [running]:\nmain.foo()\n\t/app/main.go:42")
		result := security.RedactError(err)
		Expect(result).NotTo(ContainSubstring("goroutine"))
		Expect(result).NotTo(ContainSubstring("main.go"))
	})

	It("truncates long messages", func() {
		longMsg := ""
		for i := 0; i < 300; i++ {
			longMsg += "x"
		}
		err := errors.New(longMsg)
		result := security.RedactError(err)
		Expect(len(result)).To(BeNumerically("<=", 260))
		Expect(result).To(HaveSuffix("..."))
	})
})
