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

package mustgather_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/shared/sanitization/mustgather"
)

// BR-PLATFORM-001.9: sensitive data is removed from diagnostic
// collections before the bundle leaves the cluster (FedRAMP AU-9;
// OWASP ASVS V8.3). Every scenario here pins a mask or boundary that the
// #2839/#2876/#2880 review loops established adversarially.

var _ = Describe("Must-gather content patterns (BR-PLATFORM-001.9)", func() {
	DescribeTable("MaskStringValue masks credential shapes exactly",
		func(input string, mustNotContain []string, mustContain []string) {
			masked := mustgather.MaskStringValue(input)
			for _, secret := range mustNotContain {
				Expect(masked).NotTo(ContainSubstring(secret), "masked output: %s", masked)
			}
			for _, kept := range mustContain {
				Expect(masked).To(ContainSubstring(kept), "masked output: %s", masked)
			}
		},
		// --- passwords -------------------------------------------------
		Entry("plain password assignment",
			"password: CompanySecret2026!",
			[]string{"CompanySecret2026!"}, []string{"password: ********"}),
		Entry("JSON password member inside a string value",
			`{"password":"hunter2short"}`,
			[]string{"hunter2short"}, []string{`"password":"********"`}),
		Entry("quoted YAML password with '' escapes",
			"password: 'It''s a secret'",
			[]string{"secret"}, []string{"'********'"}),
		Entry("backslash-escaped embedded JSON password",
			`log: {\"password\":\"topsecret123\"}`,
			[]string{"topsecret123"}, []string{"********"}),
		Entry("env-style compound password key",
			"DB_PASSWORD=AnotherSecret123",
			[]string{"AnotherSecret123"}, []string{"DB_PASSWORD=********"}),
		Entry("aws secret access key",
			"aws_secret_access_key=AbCdEf0123456789OvErLoNg",
			[]string{"AbCdEf0123456789OvErLoNg"}, []string{"aws_secret_access_key=********"}),

		// --- tokens / api keys -----------------------------------------
		Entry("token assignment of any length",
			"token: short",
			[]string{"short"}, []string{"token: [REDACTED]"}),
		Entry("compound token key (csrftoken)",
			"csrftoken=abc123",
			[]string{"abc123"}, []string{"csrftoken=[REDACTED]"}),
		Entry("long bearer token standalone",
			"bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.sig",
			[]string{"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.sig"}, []string{"bearer [REDACTED]"}),
		Entry("authorization header with bearer keeps the keyword",
			"Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.tokensig",
			[]string{"eyJhbGciOiJIUzI1NiJ9.tokensig"}, []string{"Bearer [REDACTED]"}),
		Entry("authorization header basic credentials",
			"Authorization: Basic dXNlcjpwYXNzd29yZA==", // notsecret
			[]string{"dXNlcjpwYXNzd29yZA=="}, []string{"Authorization: [REDACTED]"}),
		Entry("authorization header raw token any length",
			`"authorization":"raw-token-value"`,
			[]string{"raw-token-value"}, []string{`"authorization":"[REDACTED]"`}),
		Entry("secret key literals",
			"key sk-proj-abc123def456ghi789xyz and aws-key-789xyz user-key-789xyz",
			[]string{"abc123def456ghi789xyz", "aws-key-789xyz", "user-key-789xyz"},
			[]string{"sk-proj-[REDACTED]", "aws-key-[REDACTED]", "user-key-[REDACTED]"}),

		// --- connection strings ----------------------------------------
		Entry("connection string with @ inside the password (greedy parity)",
			`connection_string: "postgresql://admin:MyP@ssw0rd@postgres:5432/db"`,
			[]string{"MyP@ssw0rd"}, []string{`[REDACTED]:[REDACTED]@postgres:5432/db`}),
		Entry("query-@ no longer masks host, path or query (r4989011464 fix)",
			"db_url: postgresql://demo:pw@db/app?owner=a@b",
			[]string{":pw@"},
			[]string{"[REDACTED]:[REDACTED]@db/app?owner=a@b"}),
		Entry("connection string without credentials is untouched",
			"postgres://db:5432/app",
			nil, []string{"postgres://db:5432/app"}),

		// --- private keys ----------------------------------------------
		Entry("complete private key block",
			"-----BEGIN RSA PRIVATE KEY-----\nMIIEow...\n-----END RSA PRIVATE KEY-----",
			[]string{"MIIEow"}, []string{mustgather.MaskPrivateKey}),
		Entry("unterminated private key header masks to end",
			"-----BEGIN PRIVATE KEY-----\nMIIEow no closing delimiter",
			[]string{"MIIEow"}, []string{mustgather.MaskPrivateKey}),

		// --- PII ---------------------------------------------------------
		Entry("email addresses mask to @[REDACTED]",
			"user john.doe@acme.com logged in",
			[]string{"john.doe@acme.com"}, []string{"@[REDACTED]"}),

		// --- protected literals -----------------------------------------
		Entry("automountServiceAccountToken survives in field-name position",
			"automountServiceAccountToken: false",
			nil, []string{"automountServiceAccountToken: false"}),
		Entry("metric keys survive",
			"password_validation_failures: 3 token_expiration_time: 3600",
			nil, []string{"password_validation_failures: 3", "token_expiration_time: 3600"}),
		Entry("glued protected literal is a credential value and masks (r4985726122)",
			"service_token=automountServiceAccountTokenCred",
			[]string{"Cred"}, []string{"[REDACTED]"}),
		Entry("protected literal inside an open quoted credential value masks (r4985857294)",
			`password: "piper.password_validation_failures with space"`,
			[]string{"with space", "piper."}, []string{"password: \"********\""}),

		// --- context preservation ----------------------------------------
		Entry("normal troubleshooting content is untouched",
			"Signal processing failed: invalid severity level 192.168.1.100",
			nil,
			[]string{"Signal processing failed: invalid severity level 192.168.1.100"}),
	)

	DescribeTable("MaskStringValue is idempotent",
		func(input string) {
			once := mustgather.MaskStringValue(input)
			Expect(mustgather.MaskStringValue(once)).To(Equal(once), "twice-masked output: %s", once)
		},
		Entry("already-masked password assignment", "password: ********"),
		Entry("already-masked token", `{"token":"[REDACTED]"}`),
		Entry("already-masked connection string", "postgresql://[REDACTED]:[REDACTED]@db/app?owner=a@b"),
		Entry("masked authorization header", "Authorization: [REDACTED]"),
		Entry("masked connection string with @ in password",
			"postgresql://[REDACTED]:[REDACTED]@host/db"),
		Entry("unterminated escaped bearer mask is stable", `bearer \"[REDACTED]`),
	)

	DescribeTable("MaskFreeText is idempotent including the free-text-only gates",
		func(input string) {
			once := mustgather.MaskFreeText(input)
			Expect(mustgather.MaskFreeText(once)).To(Equal(once), "twice-masked output: %s", once)
		},
		Entry("gated double-quoted value: member", "name: REDIS_PASSWORD\nvalue: \"********\"\n"),
		Entry("gated single-quoted value: member", "name: REDIS_PASSWORD\nvalue: '********'\n"),
		Entry("multi-separator masked token", "token == [REDACTED]\n"),
		Entry("masked secret base64 member", "kind: Secret\n  username: [REDACTED-BASE64]\n"),
	)
})

var _ = Describe("Must-gather free-text masking (MaskFreeText)", func() {
	It("applies the kind: Secret base64 gate (shell rule 7)", func() {
		input := "kind: Secret\n  username: YWRtaW4=\n  tls.key: c3VwZXJzZWNyZXRwYXNzd29yZA==\n"
		masked := mustgather.MaskFreeText(input)
		Expect(masked).NotTo(ContainSubstring("YWRtaW4="))
		Expect(masked).NotTo(ContainSubstring("c3VwZXJzZWNyZXRwYXNzd29yZA=="))
		Expect(masked).To(ContainSubstring("[REDACTED-BASE64]"))
	})

	It("does not apply the Secret gate without kind: Secret", func() {
		input := "  password: c3VwZXJzZWNyZXRwYXNzd29yZA==\n"
		masked := mustgather.MaskFreeText(input)
		// password key still masks via the KV rule; the base64-specific
		// mask shape must NOT appear.
		Expect(masked).NotTo(ContainSubstring("[REDACTED-BASE64]"))
	})

	It("masks !!binary Secret data members", func() {
		input := "kind: Secret\ndata:\n  pw: !!binary c3VwZXJzZWNyZXQ=\n"
		out, outcome, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
		Expect(out).NotTo(ContainSubstring("c3VwZXJzZWNyZXQ="))
		Expect(out).To(ContainSubstring(mustgather.MaskBase64))
	})

	It("fails closed on !!binary scalars outside Secret data (redact_struct.py parity)", func() {
		_, _, err := mustgather.RedactYAML("cfg: !!binary YWJjCg==\n", false)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("!!binary"))
		// Identity mode ALSO refuses (round-2 precedence fix): an exit-2
		// unmaskable error elsewhere in the file must not route the
		// binary content into the free-text fallback, and identity
		// failing with exit 3 aborts the run before the fallback.
		_, _, idErr := mustgather.RedactYAML("cfg: !!binary YWJjCg==\n", true)
		Expect(idErr).To(HaveOccurred())
	})

	It("masks Secret !!binary data end-to-end through identity-first pipeline order", func() {
		// sanitize-all.sh runs identity FIRST; the identity baseline must
		// succeed so the redact pass can mask the binary member.
		input := "kind: Secret\ndata:\n  pw: !!binary c3VwZXJzZWNyZXQ=\n"
		_, outcome, idErr := mustgather.RedactYAML(input, true)
		Expect(idErr).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
		redacted, outcome, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
		Expect(redacted).NotTo(ContainSubstring("c3VwZXJzZWNyZXQ="))
		Expect(redacted).To(ContainSubstring(mustgather.MaskBase64))
	})

	It("sends custom-tagged scalars to the free-text fallback (PyYAML ConstructorError parity)", func() {
		// The old loader raised ConstructorError -> exit 2 -> free-text
		// rules masked the content; passing the content through verbatim
		// would be a leak regression (round-3 review finding 1).
		input := "kind: Pod\nitems:\n  - !mytag sk-proj-abcdef1234567890\n"
		_, outcome, err := mustgather.RedactYAML(input, false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeParseFailure))
		// Identity mode fails the same way (PyYAML's loader rejected the
		// document before any identity dump existed).
		_, outcome, err = mustgather.RedactYAML(input, true)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeParseFailure))
		// A private key block under a custom tag must not ship either.
		_, outcome, err = mustgather.RedactYAML("cfg: !mytag |\n  -----BEGIN PRIVATE KEY-----\n  MIIEow\n", false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeParseFailure))
	})

	It("rejects opaque mapping keys (custom tags, !!binary) with the correct exit codes", func() {
		// Custom-tag keys fall back to the free-text rules (exit 2,
		// PyYAML ConstructorError parity)...
		for _, input := range []string{
			"kind: ConfigMap\n!mytag customkey: value\n",
			"kind: ConfigMap\n? [complex, key]\n: value\n",
		} {
			_, outcome, err := mustgather.RedactYAML(input, false)
			Expect(err).To(HaveOccurred(), "input: %s", input)
			Expect(outcome).To(Equal(mustgather.OutcomeParseFailure), "input: %s", input)
		}
		// ...while !!binary keys ABORT fail-closed (exit 3): the
		// free-text rules cannot decode a base64 blob in key position
		// (CodeRabbit PR #2893 architecture finding).
		for _, input := range []string{
			"kind: ConfigMap\n!!binary aGVsbG8=: value\n",
			"kind: Secret\ndata:\n  !!binary a2V5: !!binary dmFsdWU=\n",
		} {
			_, outcome, err := mustgather.RedactYAML(input, false)
			Expect(err).To(HaveOccurred(), "input: %s", input)
			Expect(outcome).To(Equal(mustgather.OutcomeOK), "exit-3 refusal path, input: %s", input)
		}
	})

	It("keeps standard-tagged non-string scalars (dates, numbers, booleans)", func() {
		input := "when: 2026-01-04T12:00:00Z\ncount: 42\nenabled: true\nnothing: null\n"
		out, outcome, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
		Expect(out).To(ContainSubstring("2026-01-04T12:00:00Z"))
		Expect(out).To(ContainSubstring("count: 42"))
		Expect(out).To(ContainSubstring("enabled: true"))
	})

	It("masks CRLF kind: Secret base64 members (rule 7)", func() {
		input := "kind: Secret\r\n  username: YWRtaW4=\r\n"
		masked := mustgather.MaskFreeText(input)
		Expect(masked).NotTo(ContainSubstring("YWRtaW4="))
		Expect(masked).To(ContainSubstring(mustgather.MaskBase64))
	})

	It("applies the Tekton value: gate (shell rule 9b) with exact output shapes", func() {
		input := "name: REDIS_PASSWORD\nvalue: \"sup3rs3cr3t\"\n"
		masked := mustgather.MaskFreeText(input)
		Expect(masked).To(Equal("name: REDIS_PASSWORD\nvalue: \"********\"\n"),
			"masked output: %s", masked)

		input = "name: REDIS_PASSWORD\nvalue: 'It''s secret'\n"
		masked = mustgather.MaskFreeText(input)
		Expect(masked).To(Equal("name: REDIS_PASSWORD\nvalue: '********'\n"),
			"masked output: %s", masked)
	})

	It("masks multi-separator long credentials (old rule 2 parity)", func() {
		masked := mustgather.MaskFreeText("token == abcdefghijklmnopqrstuvwxyz123456\n")
		Expect(masked).To(Equal("token == [REDACTED]\n"), "masked output: %s", masked)
		// A newline-separated separator run still masks (the old ERE
		// [[:space]:=]+ class crossed newlines; the single-separator KV
		// rules do not).
		masked = mustgather.MaskFreeText("token\n== abcdefghijklmnopqrstuvwxyz123456\n")
		Expect(masked).NotTo(ContainSubstring("abcdefghijklmnopqrstuvwxyz123456"))
	})

	It("does not destroy the next line when an Authorization value is empty", func() {
		input := "Authorization:\nnext diagnostic line\n"
		Expect(mustgather.MaskFreeText(input)).To(Equal(input))
	})

	It("masks a log line with JSON embedded as escaped text", func() {
		input := `2026-01-04T12:00:02Z DEBUG Request: {\"apiKey\":\"user-key-789xyz\", \"endpoint\":\"https://api.holmes.ai\"}`
		masked := mustgather.MaskFreeText(input)
		Expect(masked).NotTo(ContainSubstring("user-key-789xyz"))
		Expect(masked).To(ContainSubstring("api.holmes.ai"))
	})

	It("is idempotent on free text", func() {
		input := "kind: Secret\n  password: cGFzc3dvcmQ=\ntoken: shortthing\n"
		once := mustgather.MaskFreeText(input)
		Expect(mustgather.MaskFreeText(once)).To(Equal(once))
	})

	It("keeps a protected literal in a bearer-value position out of the mask",
		func() {
			input := "automountServiceAccountToken: true\n  token: abc\n"
			masked := mustgather.MaskFreeText(input)
			Expect(masked).To(ContainSubstring("automountServiceAccountToken: true"))
			Expect(masked).To(ContainSubstring("token: [REDACTED]"))
		})
})

var _ = Describe("Email masking skips cleanly without @ (r4989011466)", func() {
	It("leaves long @-free base64-like runs alone", func() {
		input := strings.Repeat("YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXo", 40)
		Expect(mustgather.MaskStringValue(input)).To(Equal(input))
	})
})
