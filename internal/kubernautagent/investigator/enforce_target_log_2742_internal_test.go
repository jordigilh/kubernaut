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
	"sync"

	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/audit"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
)

// Issue #2742 (BR-KA-212, SI-10): enforceVerifiedWorkflowTarget must say why
// it cleared a selected workflow, so a provenance mismatch at the interactive
// handoff is diagnosable from logs alone.
var _ = Describe("enforceVerifiedWorkflowTarget clearing log — Issue #2742 (BR-KA-212)", func() {

	newCapturingInvestigator := func() (*Investigator, func() []string) {
		var mu sync.Mutex
		var lines []string
		logger := funcr.New(func(prefix, args string) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, prefix+" "+args)
		}, funcr.Options{Verbosity: 10})
		get := func() []string {
			mu.Lock()
			defer mu.Unlock()
			dst := make([]string, len(lines))
			copy(dst, lines)
			return dst
		}
		return &Investigator{logger: logger}, get
	}

	target := katypes.RemediationTarget{
		Kind: "StatefulSet", Name: "kv-store", Namespace: "demo", APIVersion: "apps/v1",
		APIVersionValidated: true,
	}
	validation := func(clusterID string) *katypes.APIVersionValidation {
		return &katypes.APIVersionValidation{
			ClusterID: clusterID, Kind: "StatefulSet", Name: "kv-store",
			Namespace: "demo", APIVersion: "apps/v1", Source: "target_cluster_discovery",
		}
	}
	ctxFor := func(clusterID string) context.Context {
		ctx := audit.WithCorrelationID(context.Background(), "rr-2742")
		return audit.WithClusterID(ctx, clusterID)
	}

	It("UT-KA-2742-001: logs both cluster IDs, the target, the workflow and reason cluster_mismatch", func() {
		inv, getLines := newCapturingInvestigator()
		result := &katypes.InvestigationResult{
			WorkflowID:           "wf-restart-statefulset",
			RemediationTarget:    target,
			APIVersionValidation: validation("spoke-a"),
		}

		inv.enforceVerifiedWorkflowTarget(ctxFor("spoke-b"), result)

		Expect(result.WorkflowID).To(BeEmpty(), "behaviour unchanged: selection is still cleared")
		Expect(result.HumanReviewNeeded).To(BeTrue())
		lines := getLines()
		Expect(lines).To(HaveLen(1))
		Expect(lines[0]).To(ContainSubstring("workflow selection cleared after target provenance validation failed"))
		Expect(lines[0]).To(ContainSubstring(`"correlation_id"="rr-2742"`))
		Expect(lines[0]).To(ContainSubstring(`"cluster_id"="spoke-b"`))
		Expect(lines[0]).To(ContainSubstring(`"validation_cluster_id"="spoke-a"`))
		Expect(lines[0]).To(ContainSubstring(`"reason"="cluster_mismatch"`))
		Expect(lines[0]).To(ContainSubstring(`"workflow_id"="wf-restart-statefulset"`))
		Expect(lines[0]).To(ContainSubstring(`"target_kind"="StatefulSet"`))
		Expect(lines[0]).To(ContainSubstring(`"target_name"="kv-store"`))
		Expect(lines[0]).To(ContainSubstring(`"target_namespace"="demo"`))
		Expect(lines[0]).To(ContainSubstring(`"target_api_version"="apps/v1"`))
	})

	It("UT-KA-2742-002: reports target_not_verified with an empty validation_cluster_id when no validation was carried over", func() {
		inv, getLines := newCapturingInvestigator()
		unverified := target
		unverified.APIVersionValidated = false
		result := &katypes.InvestigationResult{
			WorkflowID:        "wf-restart-statefulset",
			RemediationTarget: unverified,
		}

		inv.enforceVerifiedWorkflowTarget(context.Background(), result)

		Expect(result.WorkflowID).To(BeEmpty())
		lines := getLines()
		Expect(lines).To(HaveLen(1))
		Expect(lines[0]).To(ContainSubstring(`"reason"="target_not_verified"`))
		Expect(lines[0]).To(ContainSubstring(`"validation_cluster_id"=""`))
		Expect(lines[0]).To(ContainSubstring(`"cluster_id"=""`))
	})

	It("UT-KA-2742-003: reports target_mismatch when the verified identity differs from the finalized target", func() {
		inv, getLines := newCapturingInvestigator()
		v := validation("")
		v.Name = "kv-store-0"
		result := &katypes.InvestigationResult{
			WorkflowID:           "wf-restart-statefulset",
			RemediationTarget:    target,
			APIVersionValidation: v,
		}

		inv.enforceVerifiedWorkflowTarget(context.Background(), result)

		lines := getLines()
		Expect(lines).To(HaveLen(1))
		Expect(lines[0]).To(ContainSubstring(`"reason"="target_mismatch"`))
	})

	It("UT-KA-2742-004: reports missing_source when the validation has no source", func() {
		inv, getLines := newCapturingInvestigator()
		v := validation("")
		v.Source = ""
		result := &katypes.InvestigationResult{
			WorkflowID:           "wf-restart-statefulset",
			RemediationTarget:    target,
			APIVersionValidation: v,
		}

		inv.enforceVerifiedWorkflowTarget(context.Background(), result)

		lines := getLines()
		Expect(lines).To(HaveLen(1))
		Expect(lines[0]).To(ContainSubstring(`"reason"="missing_source"`))
	})

	It("UT-KA-2742-005: keeps the workflow and logs nothing when verification matches the context cluster", func() {
		inv, getLines := newCapturingInvestigator()
		result := &katypes.InvestigationResult{
			WorkflowID:           "wf-restart-statefulset",
			RemediationTarget:    target,
			APIVersionValidation: validation("spoke-a"),
		}

		inv.enforceVerifiedWorkflowTarget(ctxFor("spoke-a"), result)

		Expect(result.WorkflowID).To(Equal("wf-restart-statefulset"))
		Expect(result.HumanReviewNeeded).To(BeFalse())
		Expect(getLines()).To(BeEmpty())
	})
})
