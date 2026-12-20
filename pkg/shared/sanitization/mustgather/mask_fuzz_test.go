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
	"testing"

	"github.com/jordigilh/kubernaut/pkg/shared/sanitization/mustgather"
)

// FuzzMaskFreeText is a native Go fuzz test (the sole documented
// exception to the Ginkgo/Gomega mandate, AGENTS.md): mg-redact parses
// untrusted collected data, and the masker must never panic on
// adversarial input. Business-outcome assertions live in the Ginkgo
// suite; this only proves robustness.
//
// Seeds: one valid credential-bearing document, one malformed fragment,
// one empty input.
func FuzzMaskFreeText(f *testing.F) {
	f.Add("password: sekrit token: abc\n")
	f.Add(`{"password": "a",`)
	f.Add("")
	f.Add("postgresql://demo:pw@db/app?owner=a@b automountServiceAccountToken: false")
	f.Add("-----BEGIN PRIVATE KEY-----\nno end")
	f.Fuzz(func(t *testing.T, raw string) {
		_, _ = mustgather.MaskFreeText(raw), mustgather.MaskStringValue(raw)
		// Structural walkers must not panic either; parse failures are
		// a valid outcome.
		_, _, _ = mustgather.RedactJSON(raw, false)
		_, _, _ = mustgather.RedactYAML(raw, false)
	})
}
