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

package investigator

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/audit"
	"github.com/jordigilh/kubernaut/pkg/kubernautagent/llm"
	toolregistry "github.com/jordigilh/kubernaut/pkg/kubernautagent/tools/registry"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
)

// handoffDiscoveryTool models target-cluster discovery for the interactive
// handoff: it either serves apps/v1 StatefulSet or reports discovery as
// unavailable (which the gate escalates without an LLM retry).
type handoffDiscoveryTool struct {
	name  string
	serve bool
	calls int
}

func (t *handoffDiscoveryTool) Name() string { return t.name }
func (t *handoffDiscoveryTool) Description() string {
	return "target-cluster discovery fixture (#2742)"
}
func (t *handoffDiscoveryTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object"}`)
}
func (t *handoffDiscoveryTool) Execute(_ context.Context, _ json.RawMessage) (string, error) {
	t.calls++
	if !t.serve {
		return "", fmt.Errorf("target cluster discovery unavailable")
	}
	if t.name == "api_resources_list" {
		return `{"resources":[{"apiVersion":"apps/v1","kind":"StatefulSet","name":"statefulsets","namespaced":true}]}`, nil
	}
	return `{"apiVersion":"apps/v1","kind":"StatefulSetList","items":[]}`, nil
}

// Issue #2742: drive the real interactive handoff
// (revalidateFinalizedWorkflowTarget -> apiVersionValidationGate ->
// enforceVerifiedWorkflowTarget) with a request cluster ID that differs from
// the one recorded by the autonomous investigation.
var _ = Describe("interactive handoff re-validation logging — Issue #2742 (BR-KA-212)", func() {

	newHandoff := func(serve bool) (*Investigator, *handoffDiscoveryTool, func() []string) {
		var mu sync.Mutex
		var lines []string
		logger := funcr.New(func(prefix, args string) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, prefix+" "+args)
		}, funcr.Options{Verbosity: 10})
		api := &handoffDiscoveryTool{name: "api_resources_list", serve: serve}
		list := &handoffDiscoveryTool{name: "resources_list", serve: serve}
		registry := toolregistry.New()
		registry.Register(api)
		registry.Register(list)
		inv := New(Config{Logger: logger, Registry: registry, AuditStore: audit.NopAuditStore{}})
		get := func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), lines...)
		}
		return inv, api, get
	}

	// The stored RCA, verified by the autonomous investigation on "spoke-a".
	storedRCA := func() *katypes.InvestigationResult {
		return &katypes.InvestigationResult{
			RemediationTarget: katypes.RemediationTarget{
				Kind: "StatefulSet", Name: "kv-store", Namespace: "demo", APIVersion: "apps/v1",
				APIVersionValidated: true,
			},
			APIVersionValidation: &katypes.APIVersionValidation{
				ClusterID: "spoke-a", Kind: "StatefulSet", Name: "kv-store",
				Namespace: "demo", APIVersion: "apps/v1", Source: "api_resources_list",
			},
		}
	}
	workflowResult := func() *katypes.InvestigationResult {
		r := storedRCA()
		r.WorkflowID = "wf-restart-statefulset"
		return r
	}
	interactiveCtx := audit.WithClusterID(audit.WithCorrelationID(context.Background(), "rr-2742"), "spoke-b")

	clearLine := func(lines []string) string {
		for _, l := range lines {
			if strings.Contains(l, "workflow selection cleared after target provenance validation failed") {
				return l
			}
		}
		return ""
	}

	It("UT-KA-2742-006: target-cluster discovery unavailable on the request cluster -> the gate clears (confidence 0), not enforceVerifiedWorkflowTarget", func() {
		inv, api, getLines := newHandoff(false)
		wf := workflowResult()
		wf.Confidence = 0.95

		result := inv.revalidateFinalizedWorkflowTarget(interactiveCtx, wf, storedRCA(), nil, llm.RuntimeParams{}, "rr-2742")

		Expect(api.calls).To(BeNumerically(">", 0), "the real gate must consult target-cluster discovery")
		Expect(result.WorkflowID).To(BeEmpty())
		Expect(result.HumanReviewNeeded).To(BeTrue())
		Expect(result.Confidence).To(BeZero(), "gate exhaustion zeroes confidence")
		lines := getLines()
		Expect(clearLine(lines)).To(BeEmpty(),
			"enforceVerifiedWorkflowTarget returns early: the gate already cleared the selection")
		Expect(strings.Join(lines, "\n")).To(ContainSubstring("apiVersionValidationGate: exhausted, human review required"))
	})

	It("UT-KA-2742-007: re-verification succeeds on the request cluster -> workflow kept, validation re-stamped, no clear log", func() {
		inv, api, getLines := newHandoff(true)

		result := inv.revalidateFinalizedWorkflowTarget(interactiveCtx, workflowResult(), storedRCA(), nil, llm.RuntimeParams{}, "rr-2742")

		Expect(api.calls).To(BeNumerically(">", 0))
		Expect(result.WorkflowID).To(Equal("wf-restart-statefulset"))
		Expect(result.APIVersionValidation.ClusterID).To(Equal("spoke-b"), "re-verify stamps the request cluster")
		Expect(clearLine(getLines())).To(BeEmpty())
	})
})
