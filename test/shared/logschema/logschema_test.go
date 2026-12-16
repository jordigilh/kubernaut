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

package logschema_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/test/shared/logschema"
)

func TestLogSchema(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Log Schema Helpers Suite")
}

// Issue #2820 (BR-LOG-004): the shared duplicate-key detector every schema
// spec relies on. encoding/json keeps the last value of a repeated key, so
// only a token-level walk can see the repeat DuckDB rejects.
var _ = Describe("Duplicate-key detector [Issue #2820, BR-LOG-004]", func() {
	It("UT-LOG-2820-004: rejects a repeated key and accepts a clean line, top level and nested", func() {
		dups, err := logschema.DuplicateKeys([]byte(`{"level":"info","message":"m","level":"x"}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(dups).To(ConsistOf("level"))

		dups, err = logschema.DuplicateKeys([]byte(`{"a":{"b":1,"b":2},"c":[{"d":1,"d":2}]}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(dups).To(ConsistOf("b", "d"))

		dups, err = logschema.DuplicateKeys([]byte(`{"level":"info","nested":{"level":3},"list":[{"level":1},{"level":2}]}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(dups).To(BeEmpty(), "the same key in different objects is not a duplicate")

		_, err = logschema.DuplicateKeys([]byte(`2026-12-10T09:00:00Z INFO plain text`))
		Expect(err).To(HaveOccurred(), "a non-JSON line is an error, not a clean line")
		_, err = logschema.DuplicateKeys([]byte(`{"a":1} {"b":2}`))
		Expect(err).To(HaveOccurred(), "two values on one line is an error")
	})

	It("UT-LOG-2820-004: CheckLine rejects a line that only looks right after json.Unmarshal", func() {
		clean := `{"level":"info","timestamp":"2026-12-10T09:00:00.120000000Z","logger":"gateway","message":"m","service":"gateway","schema_version":"1"}`
		Expect(logschema.CheckLine(clean, "gateway")).To(Succeed())

		dup := `{"level":"info","timestamp":"2026-12-10T09:00:00.120000000Z","message":"m","service":"gateway","schema_version":"1","service":"gateway"}`
		Expect(logschema.CheckLine(dup, "gateway")).To(MatchError(ContainSubstring("duplicate keys [service]")))

		legacy := `{"level":"info","ts":"2026-12-10T09:00:00.120Z","msg":"m","timestamp":"2026-12-10T09:00:00.120000000Z","message":"m","service":"gateway","schema_version":"1"}`
		Expect(logschema.CheckLine(legacy, "gateway")).To(MatchError(ContainSubstring("legacy key")))

		shortTS := `{"level":"info","timestamp":"2026-12-10T09:00:00.12Z","message":"m","service":"gateway","schema_version":"1"}`
		Expect(logschema.CheckLine(shortTS, "gateway")).To(MatchError(ContainSubstring("fixed-width")))
	})
})
