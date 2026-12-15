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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	ctrl "sigs.k8s.io/controller-runtime"

	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
)

// Issue #2820 (DD-METRICS-002 v1.7, BR-LOG-001, BR-LOG-004): KA's
// loadStartupConfig builds the service logger (format: json) and hands
// logger.WithName("controller-runtime") to ctrl.SetLogger. TestMain ran the
// real loader once with a buffer as the logger's output (suite_test.go).
var _ = Describe("Kubernaut Agent service logger writes the JSONL schema [Issue #2820]", func() {
	It("IT-KA-2820-001 [BR-LOG-001, BR-LOG-004]: loadStartupConfig and controller-runtime lines carry the schema with service kubernautagent", func() {
		startup := logschema.Lines(kaStartupOutput)
		// Emitted first: "logging configured" passed its own `level` key
		// before #2820, and the logger was named kubernaut-agent.
		configured := logschema.FindByMessage(startup, "logging configured")
		Expect(configured).To(HaveLen(1), "loadStartupConfig output:\n%s", kaStartupOutput)
		Expect(configured[0]).To(HaveKeyWithValue("log_level", "INFO"))
		Expect(configured[0]).To(HaveKeyWithValue("format", "json"))
		for _, line := range startup {
			Expect(logschema.CheckLine(line, kubelog.ServiceKubernautAgent)).To(Succeed())
		}
		Expect(kaStartupOutput).NotTo(ContainSubstring(`"msg":`))
		Expect(kaStartupOutput).NotTo(ContainSubstring(`"ts":`))
		Expect(kaStartupOutput).NotTo(ContainSubstring("kubernaut-agent"))

		// controller-runtime writes through logger.WithName("controller-runtime").
		ctrl.Log.WithName("it-ka-2820").Info("controller-runtime probe", "probe", "IT-KA-2820-001")
		all := logschema.Lines(kaLogs.String())
		probes := logschema.FindByMessage(all, "controller-runtime probe")
		Expect(probes).To(HaveLen(1), "ctrl.Log must write through KA's logger, got:\n%s", kaLogs.String())
		Expect(probes[0]).To(HaveKeyWithValue("logger", "kubernautagent.controller-runtime.it-ka-2820"))
		for _, line := range all {
			if probe, _ := logschema.Decode(line); probe != nil && probe["probe"] == "IT-KA-2820-001" {
				Expect(logschema.CheckLine(line, kubelog.ServiceKubernautAgent)).To(Succeed())
			}
		}
	})

	It("IT-KA-2820-001 [BR-LOG-001]: format console through loadStartupConfig writes console output, exempt from the schema", func() {
		// DD-METRICS-002 mechanism 4: KA is the one service that reads
		// LoggingConfig.Format; console output is human-facing and exempt.
		// This drives the real loader, so the format -> Development mapping
		// in loadStartupConfig is what's under test. loadStartupConfig's
		// ctrl.SetLogger call has no effect here (TestMain already set it).
		dir := GinkgoT().TempDir()
		configPath := filepath.Join(dir, "config.yaml")
		llmRuntimePath := filepath.Join(dir, "llm-runtime.yaml")
		Expect(os.WriteFile(configPath, []byte("runtime:\n  logging:\n    level: INFO\n    format: console\nai:\n  llm:\n    provider: test-provider\n"), 0o600)).To(Succeed())
		Expect(os.WriteFile(llmRuntimePath, []byte("model: test-model\nendpoint: http://127.0.0.1:1\n"), 0o600)).To(Succeed())

		buf := &kaLogBuffer{}
		bootstrap := kubelog.NewLogger(kubelog.Options{ServiceName: kubelog.ServiceKubernautAgent})
		_, _, logger, _ := loadStartupConfig(configPath, llmRuntimePath, bootstrap, buf)
		kubelog.Sync(logger)

		var configured []string
		for _, line := range logschema.Lines(buf.String()) {
			if strings.Contains(line, "logging configured") {
				configured = append(configured, line)
			}
		}
		Expect(configured).To(HaveLen(1), "loadStartupConfig output:\n%s", buf.String())
		_, err := logschema.Decode(configured[0])
		Expect(err).To(HaveOccurred(), "format: console must give console output, not a JSON line: %s", configured[0])
		Expect(configured[0]).To(ContainSubstring("\tkubernautagent\t"), "console logger name is the canonical service name")
		Expect(configured[0]).To(ContainSubstring(`"service": "kubernautagent"`))
		Expect(configured[0]).To(ContainSubstring(`"format": "console"`))
	})
})
