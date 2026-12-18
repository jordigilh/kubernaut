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
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jordigilh/kubernaut/test/shared/logschema"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	ctrl "sigs.k8s.io/controller-runtime"
)

// The first controller-runtime install wins. Capture setup and a controller
// record before other tests have a chance to fulfill the root logger.
var startupRecords string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "af-2820-")
	if err != nil {
		panic(err)
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("logging:\n  level: DEBUG\n"), 0600); err != nil {
		panic(err)
	}
	var out bytes.Buffer
	if _, _, _, err := setupConfigAndLogger(path, &out); err != nil {
		panic(fmt.Errorf("setup frontend: %w", err))
	}
	ctrl.Log.V(1).Info("controller ready")
	startupRecords = out.String()
	if err := os.RemoveAll(dir); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

var _ = Describe("IT-AF-2820-001 [BR-LOG-001] frontend JSONL", func() {
	It("routes startup and controller lines through the same encoder", func() {
		lines := logschema.Lines(startupRecords)
		Expect(logschema.FindByMessage(lines, "operational namespace resolved")).To(HaveLen(1), startupRecords)
		Expect(logschema.FindByMessage(lines, "controller ready")).To(ContainElement(And(HaveKeyWithValue("logger", "apifrontend.controller-runtime"), HaveKeyWithValue("level", "debug"))))
		for _, line := range lines {
			Expect(logschema.CheckLine(line, "apifrontend")).To(Succeed())
		}
	})
	It("reports invalid logging.level before startup", func() {
		path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		Expect(os.WriteFile(path, []byte("logging: {level: INVALID}"), 0600)).To(Succeed())
		var out bytes.Buffer
		_, _, _, err := setupConfigAndLogger(path, &out)
		Expect(err).To(MatchError(ContainSubstring("logging.level")))
		lines := logschema.Lines(out.String())
		Expect(logschema.FindByMessage(lines, "invalid logging.level")).To(ContainElement(HaveKeyWithValue("level", "error")), out.String())
		for _, line := range lines {
			Expect(logschema.CheckLine(line, "apifrontend")).To(Succeed())
		}
	})
	DescribeTable("captures bootstrap errors", func(missing bool, message string) {
		path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		if !missing {
			data := "agent:\n  llm:\n    apiKeyFile: " + path + ".missing\n"
			Expect(os.WriteFile(path, []byte(data), 0600)).To(Succeed())
		}
		var out bytes.Buffer
		_, _, _, err := setupConfigAndLogger(path, &out)
		Expect(err).To(HaveOccurred())
		lines := logschema.Lines(out.String())
		Expect(logschema.FindByMessage(lines, message)).To(ContainElement(HaveKeyWithValue("level", "error")), out.String())
		for _, line := range lines {
			Expect(logschema.CheckLine(line, "apifrontend")).To(Succeed())
		}
	}, Entry("missing config", true, "failed to load config"), Entry("missing LLM key", false, "failed to resolve config defaults"))
})
