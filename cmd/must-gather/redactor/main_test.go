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

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestRedactorCLI(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "mg-redact CLI Suite")
}

// The exit-code contract is the wiring between mg-redact and
// sanitize-all.sh's fail-closed branches; every branch is pinned here
// (IT-MG-2878-001).
var _ = Describe("mg-redact CLI contract", func() {
	DescribeTable("exit codes mirror redact_struct.py",
		func(args []string, input string, expectedExit int, stdoutMustNotContain string) {
			stdin := strings.NewReader(input)
			stdout := &strings.Builder{}
			stderr := &strings.Builder{}
			Expect(run(args, stdin, stdout, stderr)).To(Equal(expectedExit),
				"stderr: %s stdout: %s", stderr.String(), stdout.String())
			if stdoutMustNotContain != "" {
				Expect(stdout.String()).NotTo(ContainSubstring(stdoutMustNotContain))
			}
		},
		Entry("clean YAML exits 0",
			[]string{"yaml"}, "name: app\n", 0, ""),
		Entry("dirty YAML exits 0 and masks",
			[]string{"yaml"}, "password: sekrit\n", 0, "sekrit"),
		Entry("unparseable YAML exits 2",
			[]string{"yaml"}, "a: [unclosed\n", 2, ""),
		Entry("duplicate YAML keys exit 4",
			[]string{"yaml"}, "password: a\npassword: b\n", 4, ""),
		Entry("dirty JSON exits 0 and masks",
			[]string{"json"}, `{"password":"p"}`, 0, `"p"`),
		Entry("unparseable JSON exits 2",
			[]string{"json"}, `{"a":`, 2, ""),
		Entry("duplicate JSON members exit 4",
			[]string{"json"}, `{"a":1,"a":2}`, 4, ""),
		Entry("text mode masks and exits 0",
			[]string{"text"}, "password: sekrit\n", 0, "sekrit"),
		Entry("identity mode does not mask",
			[]string{"yaml", "--identity"}, "password: sekrit\n", 0, ""),
		Entry("unknown argument exits 3",
			[]string{"bogus"}, "", 3, ""),
		Entry("empty YAML input exits 2",
			[]string{"yaml"}, "", 2, ""),
	)

	It("writes to --out instead of stdout", func() {
		outFile := filepath.Join(GinkgoT().TempDir(), "masked.yaml")
		stdin := strings.NewReader("password: sekrit\n")
		stdout := &strings.Builder{}
		stderr := &strings.Builder{}
		Expect(run([]string{"yaml", "--out", outFile}, stdin, stdout, stderr)).To(Equal(0),
			"stderr: %s", stderr.String())
		Expect(stdout.String()).To(BeEmpty())
		data, err := os.ReadFile(outFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).NotTo(ContainSubstring("sekrit"))
	})
})
