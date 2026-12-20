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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/shared/sanitization/mustgather"
)

// Scenario-coverage matrix for BR-PLATFORM-001.9: every case here pins a
// behavior that a #2839/#2876/#2880 CodeRabbit round established, that a
// bats pin exercises end-to-end, or that a review round probed -- the
// Ginkgo layer additionally pins the boundary semantics themselves.
var _ = Describe("Scenario coverage matrix (BR-PLATFORM-001.9)", func() {
	DescribeTable("protected-literal value-position state machine",
		// Each entry pins one scan state of the forward walk
		// (literalOpenStates): the literal must be masked WITH the open
		// credential value, never split out (CodeRabbit r4985726122,
		// r4985740529, r4985857294).
		func(input string, mustNotContain []string) {
			masked := mustgather.MaskStringValue(input)
			for _, secret := range mustNotContain {
				Expect(masked).NotTo(ContainSubstring(secret), "masked output: %s", masked)
			}
		},
		Entry("single-quoted value still open at the literal (r4985857294)",
			`password: 'piper.password_validation_failures with space`,
			[]string{"with space", "piper."}),
		Entry("single-quoted value with '' escapes before the literal",
			`password: 'It''s password_validation_failures tail`,
			[]string{"It''s", " tail"}),
		Entry("unquoted value terminated by a quote before the literal",
			`password: abc" password_validation_failures: false`,
			[]string{"abc"}),
		Entry("unquoted value terminated by whitespace before the literal",
			"password: abc token_expiration_time: 3600",
			[]string{"password: abc "}),
		Entry("value opener lands exactly on the literal",
			"password: password_validation_failures",
			nil),
		Entry("double-quoted value closes before the literal",
			`password: "val" password_validation_failures: 3`,
			[]string{`"val"`}),
		Entry("escaped opener (\\\") before the literal",
			`password: \"escaped password_validation_failures tail`,
			[]string{"escaped"}),
		Entry("credential key inside an already-open value is TEXT",
			`password: "token: abc password_validation_failures"`,
			[]string{"token: abc"}),
		Entry("two protected literals in one open value (r4985798483)",
			"service_token=automountServiceAccountToken!token_expiration_time!CredentialAbc",
			[]string{"CredentialAbc"}),
	)

	DescribeTable("bearer standalone delimiter preservation",
		func(input, expected string) {
			Expect(mustgather.MaskStringValue(input)).To(Equal(expected))
		},
		Entry("escaped-quoted bearer keeps its delimiters",
			`bearer \"QuotedBearerTok1234567890\"`,
			`bearer \"[REDACTED]\"`),
		Entry("unterminated escaped-quoted bearer masks with the opener kept (redact_struct.py parity)",
			// The original python BEARER_STANDALONE_RE's closing
			// delimiter was OPTIONAL and masked exactly this shape; the
			// Go port initially required it (round-4 review finding 1)
			// -- now fixed and pinned.
			`bearer \"QuotedBearerTok1234567890`,
			`bearer \"[REDACTED]`),
		Entry("plain-quoted bearer keeps its quotes",
			`bearer "QuotedBearerTok1234567890"`,
			`bearer "[REDACTED]"`),
		Entry("unterminated plain-quoted bearer keeps the opener",
			`bearer "QuotedBearerTok1234567890`,
			`bearer "[REDACTED]`),
	)

	It("masks Tekton-style value: next to a sensitive name in YAML", func() {
		input := "params:\n  - name: REDIS_PASSWORD\n    value: sup3rs3cr3t\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("sup3rs3cr3t"))
		Expect(out).To(ContainSubstring("********"))
	})

	It("does not mask value: without a sensitive sibling (context preserved)", func() {
		input := "params:\n  - name: replicas\n    value: '3'\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("value: '3'"))
	})

	It("suffixed colliding keys survive a re-mask (r4989011468)", func() {
		input := "kind: ConfigMap\ndata:\n  alice@example.com: first\n  bob@example.org: second\n  plain: survives\n"
		once, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		twice, _, err := mustgather.RedactYAML(once, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(twice).To(Equal(once), "suffixed keys must be stable across re-masks")
		Expect(twice).To(ContainSubstring("plain: survives"))
	})

	It("rejects duplicate keys inside a merge SEQUENCE source member (r4987802099)", func() {
		// Dupes are per-mapping: a source with its OWN duplicate key
		// aborts, while two distinct sources each carrying x are legal
		// (explicit override of merged keys is valid YAML).
		dupSource := "a: &a {x: 1, x: 2}\nderived:\n  <<: [*a]\n"
		_, outcome, err := mustgather.RedactYAML(dupSource, false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeDuplicateMembers))

		distinctSources := "a: &a {x: 1}\nb: &b {y: 2}\nderived:\n  <<: [*a, *b]\n"
		_, outcome, err = mustgather.RedactYAML(distinctSources, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
	})

	It("masks nested non-string Secret data members", func() {
		input := `{"kind":"Secret","data":{"nested":{"password":"deepsecret"}}}`
		out, _, err := mustgather.RedactJSON(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("deepsecret"))
		Expect(out).To(ContainSubstring("********"))
	})

	It("round-trips JSON arrays and mixed documents", func() {
		input := `{"list":["a","b",42,true,null],"nested":{"k":[1,2]}}`
		out, _, err := mustgather.RedactJSON(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring(`"list":["a","b",42,true,null]`))
		Expect(out).To(ContainSubstring(`"k":[1,2]`))
	})

	It("masks value: next to a sensitive KEY sibling in JSON", func() {
		input := `{"password_hint":"present","value":"PlainSecret99"}`
		out, _, err := mustgather.RedactJSON(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("PlainSecret99"))
	})

	It("does not mask value: next to only excluded keys (context preserved)", func() {
		input := `{"automountServiceAccountToken":false,"value":"not-a-secret"}`
		out, _, err := mustgather.RedactJSON(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("not-a-secret"))
	})

	It("walks non-mapping Secret data through the generic path", func() {
		// A non-mapping data value is still content-masked (parity: the
		// original walker could not map-mask it either, but the content
		// patterns still applied to the string).
		input := "kind: Secret\ndata: postgresql://admin:pw@db/app\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring(":pw@"))
		Expect(out).To(ContainSubstring("postgresql://[REDACTED]:[REDACTED]@db/app"))
	})

	It("masks each mapping of a Secret data sequence", func() {
		// Exotic but reachable: data as a sequence of mappings (or
		// aliases to them) -- every member masks with the Secret-data
		// mask, same as an inline mapping.
		input := "creds: &c\n  username: YWRtaW4=\n  pw: c3VwZXI=\nkind: Secret\ndata: [*c, {tls.key: LS0tLS0=}]\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("YWRtaW4="))
		Expect(out).NotTo(ContainSubstring("c3VwZXI="))
		Expect(out).NotTo(ContainSubstring("LS0tLS0="))
		Expect(out).To(ContainSubstring(mustgather.MaskBase64))
	})

	It("rejects non-scalar mapping keys via the free-text fallback", func() {
		input := "? [complex, key]\n: value\n"
		_, outcome, err := mustgather.RedactYAML(input, false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeParseFailure))
	})
})
