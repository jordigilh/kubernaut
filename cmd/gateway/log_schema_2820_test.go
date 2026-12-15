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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	ctrl "sigs.k8s.io/controller-runtime"

	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
)

// Issue #2820 (DD-METRICS-002 v1.7, BR-LOG-001, BR-LOG-004): Gateway's
// config loader builds the service logger (cmd/gateway/main.go,
// loadGatewayConfig) and registers it with controller-runtime. TestMain ran
// the real loader once with a buffer as the logger's output (suite_test.go).
var _ = Describe("Gateway service logger writes the JSONL schema [Issue #2820]", func() {
	It("IT-GW-2820-001 [BR-LOG-001, BR-LOG-004]: loadGatewayConfig and controller-runtime lines carry the schema with service gateway", func() {
		startup := logschema.Lines(gatewayStartupOutput)
		// Emitted first: the "Log level configured" line passed its own
		// `level` key before #2820.
		levelLines := logschema.FindByMessage(startup, "Log level configured from config file")
		Expect(levelLines).To(HaveLen(1), "loadGatewayConfig output:\n%s", gatewayStartupOutput)
		Expect(levelLines[0]).To(HaveKeyWithValue("log_level", "INFO"))
		Expect(logschema.FindByMessage(startup, "Configuration validated")).To(HaveLen(1))
		for _, line := range startup {
			Expect(logschema.CheckLine(line, kubelog.ServiceGateway)).To(Succeed())
		}
		Expect(gatewayStartupOutput).NotTo(ContainSubstring(`"msg":`))
		Expect(gatewayStartupOutput).NotTo(ContainSubstring(`"ts":`))

		// controller-runtime's logger is the one loadGatewayConfig registered.
		ctrl.Log.WithName("it-gw-2820").Info("controller-runtime probe", "probe", "IT-GW-2820-001")
		probes := logschema.FindByMessage(logschema.Lines(gatewayLogs.String()), "controller-runtime probe")
		Expect(probes).To(HaveLen(1), "ctrl.Log must write through the gateway logger, got:\n%s", gatewayLogs.String())
		Expect(probes[0]).To(HaveKeyWithValue("logger", "gateway.it-gw-2820"))
		for _, line := range logschema.Lines(gatewayLogs.String()) {
			if probe, _ := logschema.Decode(line); probe != nil && probe["probe"] == "IT-GW-2820-001" {
				Expect(logschema.CheckLine(line, kubelog.ServiceGateway)).To(Succeed())
			}
		}
	})
})
