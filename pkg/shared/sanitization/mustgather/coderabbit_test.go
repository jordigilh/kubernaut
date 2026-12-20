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

// CodeRabbit PR #2893 review round: each entry pins one reported finding.
// Every test names the defect it would catch (adversarial probe from the
// review, reproduced then fixed).
var _ = Describe("CodeRabbit #2893 review round pins (BR-PLATFORM-001.9)", func() {
	It("rejects trailing garbage after a JSON stream (CWE-200: hidden input)", func() {
		// Defect: Decoder.More() is false at a top-level ']' too, so
		// `] {"password":"x"}` decoded nothing and returned success,
		// silently skipping the secret-bearing remainder.
		_, outcome, err := mustgather.RedactJSON(`] {"password":"sekrit123"}`, false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeParseFailure))
		_, outcome, err = mustgather.RedactJSON(`{"a":1} ]`, false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeParseFailure))
	})

	It("masks URL passwords containing apostrophes", func() {
		// Defect: the candidate run stopped at ' so the userinfo never
		// parsed and the password shipped.
		out, _, err := mustgather.RedactYAML("db: postgresql://u:pa'ssword@db/app\n", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("pa'ssword"))
		Expect(out).To(ContainSubstring("postgresql://[REDACTED]:[REDACTED]@db/app"))
	})

	It("resolves a Secret kind supplied through a merge key (flatten parity)", func() {
		// Defect: mappingKind only saw literal kind members, so data
		// members of a Secret whose kind arrived via <<: got generic
		// masking only and the base64 value shipped.
		input := "base: &b {kind: Secret}\nobj:\n  <<: *b\n  data: {x: c3VwZXI=}\n"
		out, outcome, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
		Expect(out).NotTo(ContainSubstring("c3VwZXI="))
		Expect(out).To(ContainSubstring(mustgather.MaskBase64))
	})

	It("masks scalar aliases inside Secret data", func() {
		// Defect: an AliasNode member failed the ScalarNode check and
		// fell to content-only masking; arbitrary base64 shipped.
		input := "v: &v c3VwZXI=\nkind: Secret\ndata: {x: *v}\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("c3VwZXI="))
		Expect(out).To(ContainSubstring(mustgather.MaskBase64))
	})

	It("resolves alias-valued Tekton parameter names before the sensitivity check", func() {
		// Defect: `name: *n` (alias to REDIS_PASSWORD) failed the
		// scalar check, so the sibling value shipped.
		input := "n: &n REDIS_PASSWORD\nparams:\n  - name: *n\n    value: plain99\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("plain99"))
	})

	It("consults merge sources for sensitive parameter names", func() {
		input := "p: &p {name: REDIS_PASSWORD}\nparams:\n  - <<: *p\n    value: merged99\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("merged99"))
	})

	It("rejects cyclic merge graphs as duplicate members instead of overflowing the stack", func() {
		// Defect: checkDuplicateKeys recursed without an exit; the Go
		// runtime's fatal stack-limit error is not a recoverable panic,
		// so the process died with status 2 (fallback) not 4.
		_, outcome, err := mustgather.RedactYAML("a: &a {<<: *a}\n", false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeDuplicateMembers))
	})

	It("masks credential-bearing anchor identifiers to valid YAML anchor names", func() {
		// Defect: Node.Anchor was never masked, so the marshal emitted
		// the credential as an anchor; masking it naively broke marshal
		// (brackets are invalid in anchor names).
		input := "password: trigger\nx: &sk-proj-abcdefghijk plain\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("sk-proj-abcdefghijk"))
		Expect(out).To(MatchRegexp(`&sk_proj__REDACTED_\b`))
	})

	It("masks comments attached to alias nodes", func() {
		// Defect: the AliasNode branch never masked node comments.
		input := "a: &a [plain]\nb: [*a # token: abcdefghijk\n]\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("abcdefghijk"))
		Expect(out).To(ContainSubstring("# token: [REDACTED]"))
	})

	It("masks comments on merge keys and merge alias values in both merge paths", func() {
		// Round-4/5 follow-up: the merge branches skipped the merge-KEY
		// comments, and the Secret-data branch resolved the alias
		// before visiting it, so comments on the ORIGINAL alias node
		// never masked (the resolved target is a different node).
		// Generic mapping merge path: alias head comment + merge-key
		// head comment + inline merge comment.
		generic := "a: &a {x: 1}\nb:\n  <<:\n    # token: AliasHead99\n    *a\n"
		out, _, err := mustgather.RedactYAML(generic, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("AliasHead99"))
		Expect(out).To(ContainSubstring("# token: [REDACTED]"))
		keyComment := "a: &a {x: 1}\nb:\n  # password: KeyHead99\n  <<: *a\n"
		out, _, err = mustgather.RedactYAML(keyComment, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("KeyHead99"))
		genericInline := "a: &a {x: 1}\nobj:\n  <<: *a # token: abcdefghijk\n  y: 2\n"
		out, _, err = mustgather.RedactYAML(genericInline, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("abcdefghijk"))
		// Secret-data merge path (maskSecretMapping): the discriminating
		// pre-fix leak -- the alias node's comment shipped because the
		// walker only visited the resolved target (bearer values below
		// the 20-char threshold are not pattern-masked, so the comment
		// must be reached and masked by attachment).
		secret := "sec: &s {pw: p}\nkind: Secret\ndata:\n  <<:\n    # bearer SecAliasHead99tok12345678\n    *s\n"
		out, _, err = mustgather.RedactYAML(secret, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("SecAliasHead99tok"))
		Expect(out).To(ContainSubstring("# bearer [REDACTED]"))
		secretInline := "m: &m {pw: c3VwZXI=}\nkind: Secret\ndata:\n  <<: *m # token: abcdefghijk\n"
		out, _, err = mustgather.RedactYAML(secretInline, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("abcdefghijk"))
		Expect(out).To(ContainSubstring("# token: [REDACTED]"))
	})

	It("rejects standard-tag scalars whose value does not validate against the tag", func() {
		// Defect: yaml.v3's Node API does not validate `!!int
		// sk-proj-...`; the allowlist trusted the tag name and skipped
		// content masking.
		_, outcome, err := mustgather.RedactYAML("x: !!int sk-proj-abcdefghijk\n", false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeParseFailure))
	})

	It("aborts fail-closed on !!binary mapping keys (no fallback)", func() {
		// The free-text rules cannot decode a base64 blob in key
		// position, so the DD refusal guarantee requires exit 3, not
		// the exit-2 fallback.
		_, outcome, err := mustgather.RedactYAML("kind: Secret\ndata:\n  !!binary a2V5: dmFsdWU=\n", false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK)) // exit 3 path
	})

	It("keeps credential values out of failure diagnostics (CWE-532)", func() {
		// Defect: the binary refusal error quoted the encoded
		// credential, exposing it in operator-visible logs.
		_, _, err := mustgather.RedactYAML("blob: !!binary c2Vrcml0\n", false)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring("c2Vrcml0"))
		Expect(err.Error()).NotTo(ContainSubstring("sekrit"))
	})

	It("keeps key text out of duplicate-member diagnostics (CWE-532)", func() {
		_, _, err := mustgather.RedactYAML("kind: Secret\nsk-proj-abcdefghijk: a\nsk-proj-abcdefghijk: b\n", false)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring("sk-proj-abcdefghijk"))
	})

	It("still accepts valid tagged scalars and clean documents after the round", func() {
		input := "when: 2026-01-04T12:00:00Z\ncount: !!int 42\nratio: !!float 1.5\nflag: !!bool true\nnone: !!null ~\n"
		out, outcome, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
		Expect(out).To(ContainSubstring("count: !!int 42"))
	})
})

var _ = Describe("CodeRabbit #2893 round-2 pins (BR-PLATFORM-001.9)", func() {
	It("resolves a Secret kind supplied through a merge SEQUENCE", func() {
		// Defect: effectiveKind skipped sequence-valued merges, so a
		// Secret whose kind arrived via <<: [*base] shipped data values.
		input := "base: &b {kind: Secret}\nobj:\n  <<: [*b]\n  data: {x: c3VwZXI=}\n"
		out, outcome, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
		Expect(out).NotTo(ContainSubstring("c3VwZXI="))
		Expect(out).To(ContainSubstring(mustgather.MaskBase64))
	})

	It("gives binary refusal precedence over an earlier exit-2 condition, in both modes", func() {
		// Defect: the walker returned on the first error, so a custom
		// tag earlier in the file routed the whole file to the
		// free-text fallback and the binary content shipped.
		for _, mode := range []bool{false, true} {
			_, outcome, err := mustgather.RedactYAML(
				"weird: !mytag x\nkind: Secret\ndata:\n  !!binary a2V5: dmFsdWU=\n", mode)
			Expect(err).To(HaveOccurred(), "identity=%v", mode)
			Expect(outcome).To(Equal(mustgather.OutcomeOK), "exit-3 refusal path, identity=%v", mode)
			_, outcome, err = mustgather.RedactYAML(
				"weird: !mytag x\nplain: !!binary c2Vrcml0\n", mode)
			Expect(err).To(HaveOccurred(), "identity=%v", mode)
			Expect(outcome).To(Equal(mustgather.OutcomeOK), "exit-3 refusal path, identity=%v", mode)
		}
		// Without binary content, the custom tag alone still falls back.
		_, outcome, err := mustgather.RedactYAML("weird: !mytag x\nname: ok\n", false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeParseFailure))
	})

	It("drops comments attached to replaced Secret data values (redact_struct.py parity)", func() {
		// Defect: the value was replaced but its attached comment --
		// which may describe the secret without matching any pattern --
		// shipped alongside the mask.
		input := "kind: Secret\ndata:\n  password: abc123 # InlineSecret88\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("InlineSecret88"))
		Expect(out).NotTo(ContainSubstring("abc123"))
		Expect(out).To(ContainSubstring(mustgather.MaskBase64))
	})

	It("accepts integers above the int64 range (PyYAML unbounded-int parity)", func() {
		// Defect: the !!int check used int64/float64 decoders, which
		// reject huge integers literals and falsely routed the file to
		// the free-text fallback.
		out, outcome, err := mustgather.RedactYAML("x: !!int 99999999999999999999999\nname: ok\n", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
		Expect(out).To(ContainSubstring("name: ok"))
		// Garbage under a standard tag still falls back.
		_, outcome, err = mustgather.RedactYAML("x: !!int sk-proj-abcdefghijk\n", false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeParseFailure))
	})

	It("keeps anchor renames collision-free and consistent with their aliases", func() {
		// Defect: two anchors masking to the same string collided, and
		// re-entered nodes renamed their already-renamed anchors,
		// breaking anchor/alias correspondence in the output.
		input := "a: &sk-proj-aaa111 one\nb: &sk-proj-bbb222 two\nr: [*sk-proj-aaa111, *sk-proj-bbb222]\npassword: trigger\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("sk-proj-aaa111"))
		Expect(out).NotTo(ContainSubstring("sk-proj-bbb222"))
		// The masked output must re-parse with every alias resolving:
		// anchors and their aliases share the same masked name.
		_, outcome, reErr := mustgather.RedactYAML(out, false)
		Expect(reErr).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
	})
})

var _ = Describe("CodeRabbit #2893 round-3 pins (BR-PLATFORM-001.9)", func() {
	It("accepts uppercase integer prefixes (0X/0O/0B)", func() {
		out, outcome, err := mustgather.RedactYAML("x: !!int 0X1F\ny: !!int 0O17\nz: !!int 0B1010\n", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
		Expect(out).To(ContainSubstring("x: !!int 0X1F"))
	})

	It("keeps binary-refusal precedence across the whole YAML stream", func() {
		// Defect: an exit-2 document aborted the stream decode, so a
		// binary refusal in a LATER document never fired and the
		// fallback shipped its content.
		_, outcome, err := mustgather.RedactYAML("weird: !mytag x\n---\nplain: !!binary c2Vrcml0\n", false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK)) // exit-3 refusal path
		// Without the later binary, the deferred custom tag still
		// falls back.
		_, outcome, err = mustgather.RedactYAML("weird: !mytag x\n---\nname: ok\n", false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeParseFailure))
	})

	It("refuses binaries under a custom-tagged key's value subtree", func() {
		// Defect: the skipped member's value was never inspected, so
		// `!mytag k: v` + a binary elsewhere in its subtree fell back.
		_, outcome, err := mustgather.RedactYAML("!mytag k: v\nsec: !!binary c2Vrcml0\n", false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK)) // exit-3 refusal path
		// Nested and merge-carried binaries in the skipped subtree
		// refuse too; a clean subtree does not.
		_, outcome, err = mustgather.RedactYAML("!mytag k:\n  <<: {a: !!binary c2Vrcml0}\n", false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
		_, outcome, err = mustgather.RedactYAML("!mytag k: [!!binary c2Vrcml0]\n", false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
		// A binary-tagged KEY in the nested mapping refuses too, in
		// both modes (round-4 follow-up: the scan skipped keys).
		for _, mode := range []bool{false, true} {
			_, outcome, err = mustgather.RedactYAML("!mytag k:\n  !!binary c2Vrcml0: value\n", mode)
			Expect(err).To(HaveOccurred(), "identity=%v", mode)
			Expect(outcome).To(Equal(mustgather.OutcomeOK), "exit-3 refusal path, identity=%v", mode)
		}
		_, outcome, err = mustgather.RedactYAML("!mytag k:\n  nested: {x: 1}\nname: ok\n", false)
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeParseFailure)) // clean subtree: deferred exit 2
	})

	It("escalates a deferred exit-2 that would ship an exempted Secret binary", func() {
		// Defect: identity mode exempted the Secret-data binary (the
		// clean-file pipeline exemption) even when a custom tag
		// elsewhere deferred an exit-2 -- the file fell back to free
		// text and the binary shipped.
		input := "kind: Secret\n!mytag k: v\ndata:\n  pw: !!binary c3VwZXI=\n"
		_, outcome, err := mustgather.RedactYAML(input, true) // identity runs first in the pipeline
		Expect(err).To(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK)) // exit-3 refusal path
		// The clean-file exemption itself still holds.
		clean := "kind: Secret\ndata:\n  pw: !!binary c3VwZXI=\n"
		_, outcome, idErr := mustgather.RedactYAML(clean, true)
		Expect(idErr).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(mustgather.OutcomeOK))
	})

	It("consults merge SEQUENCES for sensitive Tekton parameter names", func() {
		// Defect: sensitiveCtx followed only mapping merge targets, so
		// a name arriving via <<: [*p] did not count as a sibling and
		// the value shipped.
		input := "p: &p {name: REDIS_PASSWORD}\nparams:\n  - <<: [*p]\n    value: merged99\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("merged99"))
	})

	It("honors explicit-member precedence over merged Tekton names (PyYAML flatten parity)", func() {
		// Round-5 follow-up: an explicit name OVERRIDES a merged one, so
		// a protected literal name with a merged sensitive name must NOT
		// mask the sibling value (PyYAML flatten semantics).
		input := "p: &p {name: REDIS_PASSWORD}\nparams:\n  - <<: *p\n    name: automountServiceAccountToken\n    value: plain99\n"
		out, _, err := mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("value: plain99"),
			"the explicit protected name wins over the merged sensitive one")
		// The sensitive explicit name still masks even with a merged
		// non-sensitive one (both directions pinned).
		input = "p: &p {name: replicas}\nparams:\n  - <<: *p\n    name: REDIS_PASSWORD\n    value: secret99\n"
		out, _, err = mustgather.RedactYAML(input, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("secret99"))
	})

	It("honors merge-SEQUENCE order precedence for Tekton names (earlier source wins)", func() {
		// Round-6 follow-up: earlier sources in a merge sequence shadow
		// later same-named members, so the FIRST source's name decides.
		benignFirst := "a: &a {name: replicas}\nb: &b {name: REDIS_PASSWORD}\nparams:\n  - <<: [*a, *b]\n    value: plain99\n"
		out, _, err := mustgather.RedactYAML(benignFirst, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("value: plain99"),
			"the earlier source's benign name wins over the later sensitive one")
		sensitiveFirst := "a: &a {name: REDIS_PASSWORD}\nb: &b {name: replicas}\nparams:\n  - <<: [*a, *b]\n    value: secret99\n"
		out, _, err = mustgather.RedactYAML(sensitiveFirst, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("secret99"),
			"the earlier source's sensitive name still masks")
	})
})
