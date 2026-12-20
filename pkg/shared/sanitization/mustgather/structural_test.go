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

var _ = Describe("JSON structural redaction (BR-PLATFORM-001.9)", func() {
	It("redacts complete values under sensitive keys", func() {
		input := `{"database":{"password":"CompanySecret2026!","token":"tok123","hint":"keep"}}`
		out, outcome, err := mustgather.RedactJSON(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
		Expect(out).NotTo(ContainSubstring("CompanySecret2026!"))
		Expect(out).NotTo(ContainSubstring("tok123"))
		Expect(out).To(ContainSubstring("\"password\":\"********\""))
		Expect(out).To(ContainSubstring("\"token\":\"[REDACTED]\""))
		Expect(out).To(ContainSubstring("\"hint\":\"keep\""))
	})

	It("masks a ConfigMap member NAMED after a credential (r6423493779)", func() {
		input := `{"data":{"sk-proj-abc123def456ghi789xyz":"value"}}`
		out, _, err := mustgather.RedactJSON(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("abc123def456ghi789xyz"))
	})

	It("masks Kubernetes Secret data and stringData members", func() {
		input := `{"kind":"Secret","data":{"username":"YWRtaW4=","tls.crt":"YWJj"},"stringData":{"password":"plain"}}`
		out, _, err := mustgather.RedactJSON(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("YWRtaW4="))
		Expect(out).NotTo(ContainSubstring("plain"))
		Expect(out).To(ContainSubstring("[REDACTED-BASE64]"))
		Expect(out).To(ContainSubstring("********"))
	})

	It("masks Tekton-style value: next to a sensitive name", func() {
		input := `{"params":[{"name":"REDIS_PASSWORD","value":"sup3rs3cr3t"}]}`
		out, _, err := mustgather.RedactJSON(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("sup3rs3cr3t"))
	})

	It("keeps protected literals as keys", func() {
		input := `{"automountServiceAccountToken":false,"password_validation_failures":3}`
		out, _, err := mustgather.RedactJSON(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("automountServiceAccountToken"))
		Expect(out).To(ContainSubstring("password_validation_failures\":3"))
	})

	It("disambiguates keys that redact to the same mask (r4989011468)", func() {
		input := `{"a@b.com":"1","c@d.com":"2"}`
		out, _, err := mustgather.RedactJSON(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("a@b.com"))
		Expect(out).To(ContainSubstring("@[REDACTED]"))
		Expect(out).To(ContainSubstring("__1"))
	})

	It("parses a stream of whitespace-separated documents", func() {
		input := "{\"a\":1}\n{\"b\":2}\n"
		out, _, err := mustgather.RedactJSON(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("\"a\":1"))
		Expect(out).To(ContainSubstring("\"b\":2"))
	})

	It("fails closed on duplicate object members (r4985857295)", func() {
		_, outcome, err := mustgather.RedactJSON(`{"password":"a","password":"b"}`, false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeDuplicateMembers))
	})

	It("decodes escaped keys before deciding (pass\\u0077ord is a password key)", func() {
		input := `{"pass\u0077ord":"topsecret"}`
		out, _, err := mustgather.RedactJSON(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("topsecret"))
		Expect(out).To(ContainSubstring("********"))
	})

	It("reports parse failures as outcome 2", func() {
		_, outcome, err := mustgather.RedactJSON(`{"a":`, false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeParseFailure))
	})

	It("identity mode preserves content and equals redacted output for clean input", func() {
		input := `{"message":"High CPU on prod","count":3}`
		identity, _, err := mustgather.RedactJSON(input, true)
		Expect(err).NotTo(HaveOccurred())
		redacted, _, err := mustgather.RedactJSON(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(redacted).To(Equal(identity), "clean file must not be rewritten")
		Expect(identity).To(ContainSubstring("High CPU on prod"))
	})
})

var _ = Describe("YAML structural redaction (BR-PLATFORM-001.9)", func() {
	It("redacts values under sensitive keys and preserves clean siblings", func() {
		input := "database:\n  password: CompanySecret2026!\n  name: maindb\n"
		out, outcome, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
		Expect(out).NotTo(ContainSubstring("CompanySecret2026!"))
		Expect(out).To(ContainSubstring("password: '********'"))
		Expect(out).To(ContainSubstring("name: maindb"))
	})

	It("masks Kubernetes Secret data members", func() {
		input := "kind: Secret\ndata:\n  username: YWRtaW4=\n  password: c3VwZXJzZWNyZXRwYXNzd29yZA==\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("YWRtaW4="))
		Expect(out).NotTo(ContainSubstring("c3VwZXJzZWNyZXRwYXNzd29yZA=="))
		Expect(out).To(ContainSubstring("[REDACTED-BASE64]"))
	})

	It("preserves comments in a redacted document (PyYAML could not)", func() {
		input := "# deployment note\npassword: sekrit # trailing note\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("deployment note"))
		Expect(out).NotTo(ContainSubstring("sekrit"))
	})

	It("masks a credential inside a comment without dropping the comment", func() {
		input := "# token: abc123secretvalue\nname: app\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("abc123secretvalue"))
		Expect(out).To(ContainSubstring("[REDACTED]"))
	})

	It("keeps protected literals as keys and values", func() {
		input := "automountServiceAccountToken: false\ntoken_expiration_time: 3600\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("automountServiceAccountToken: false"))
		Expect(out).To(ContainSubstring("token_expiration_time: 3600"))
	})

	It("fails closed on duplicate mapping keys (r4987802096)", func() {
		_, outcome, err := mustgather.RedactYAML("password: a\npassword: b\n", false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeDuplicateMembers))
	})

	It("fails closed on duplicates inside a merge source, allows explicit override (r4989011472)", func() {
		dupSource := "base: &base\n  a: 1\n  a: 2\nderived:\n  <<: *base\n"
		_, outcome, err := mustgather.RedactYAML(dupSource, false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeDuplicateMembers))

		override := "base: &base\n  password: frombase\nderived:\n  <<: *base\n  password: fromderived\n"
		out, outcome, err := mustgather.RedactYAML(override, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
		Expect(out).NotTo(ContainSubstring("frombase"))
		Expect(out).NotTo(ContainSubstring("fromderived"))
	})

	It("masks Secret data members reached through a merge key (flattening parity)", func() {
		input := `
secretdata: &secretdata
  username: YWRtaW4=
  password: c3VwZXJzZWNyZXRwYXNzd29yZA==
kind: Secret
data:
  <<: *secretdata
`
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("YWRtaW4="))
		Expect(out).NotTo(ContainSubstring("c3VwZXJzZWNyZXRwYXNzd29yZA=="))
	})

	It("masks Secret data members reached through an alias", func() {
		input := "credentials: &creds\n  username: YWRtaW4=\nkind: Secret\ndata: *creds\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("YWRtaW4="))
	})

	It("masks block scalar values", func() {
		input := "script: |\n  export token=supersecretvalue123\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("supersecretvalue123"))
	})

	It("reports unparseable YAML as outcome 2 (free-text fallback)", func() {
		_, outcome, err := mustgather.RedactYAML("a: [unclosed\n", false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeParseFailure))
	})

	It("identity mode equals redacted mode for clean input", func() {
		input := "message: High CPU on prod\nreplicas: 3\n"
		identity, _, err := mustgather.RedactYAML(input, true)
		Expect(err).NotTo(HaveOccurred())
		redacted, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(redacted).To(Equal(identity))
	})

	It("handles multi-document streams", func() {
		input := "password: one\n---\nname: app\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("one\n"))
		Expect(out).To(ContainSubstring("name: app"))
	})

	It("is idempotent on masked output", func() {
		input := "password: sekrit\ntoken: short\napi_key: ABCDEFGHIJKLMNOPQRSTUVWXYZ\n"
		once, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		twice, _, err := mustgather.RedactYAML(once, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(twice).To(Equal(once))
	})
})
