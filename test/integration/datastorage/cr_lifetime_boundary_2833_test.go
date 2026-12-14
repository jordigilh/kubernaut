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

// CR-LIFETIME BOUNDARY HONESTY (Issue #2833 Milestone D, AC 2 — the
// deleted-vs-live contrast the issue's problem statement makes).
//
// The history route never reads CRs, so "identical projection before and
// after CR cleanup" is trivially true by construction. The MEANINGFUL
// contrast asserted here is: the LIVE read family has no equivalent for a
// correlation whose CRs are gone — its read fails closed not_found against
// the post-cleanup registry state — while the history reconstruction of the
// SAME lifecycle, through the SAME AF service, serves the full row from the
// audit trail alone.
//
// Business Requirements:
//   - BR-AUDIT-005 v2.0: reconstruction survives CR cleanup
//
// Controls:
//   - SOC2 CC7.2: reconstruction from audit traces alone, contrasted with
//     the live CR-registry read of the same (gone) execution
//   - FedRAMP AU-11: the boundary claim carries provenance, not totals
//
// Test Plan scenario matrix:
//
//	IT-RECON-2833-040 the projection is identical across simulated CR
//	                  cleanup, and the live read of the SAME service fails
//	                  closed not_found while the history read serves the
//	                  full row (CC7.2)
//
// The live family's own not_found wiring paths are additionally proven by
// the Milestone C wiring ITs (cmd/apifrontend/executionhistory_wiring_2833_
// test.go); this spec provides the deleted-vs-live contrast inside one
// service instance.
package datastorage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/go-faster/jx"
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	wfev1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	afds "github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	execread "github.com/jordigilh/kubernaut/pkg/apifrontend/executionread"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// recon2833GoneK8s is the live K8s ExecutionSource after CR cleanup: the
// registry has no WorkflowExecution record (nil), which the live read
// family classifies as not_found.
type recon2833GoneK8s struct{}

func (recon2833GoneK8s) ListExecutions(context.Context, string, string) ([]wfev1.WorkflowExecution, error) {
	return nil, nil
}

func (recon2833GoneK8s) GetExecution(context.Context, string, string) (*wfev1.WorkflowExecution, error) {
	return nil, nil //nolint:nilnil // the post-cleanup registry state: the CR is gone
}

var _ = Describe("BR-AUDIT-005: CR-lifetime boundary honesty (#2833 Milestone D)",
	Label("integration", "execution-history", "reconstruction-boundary"), func() {
		var (
			h      *recon2833Harness
			seeded []string
		)

		BeforeEach(func() {
			GinkgoHelper()
			seeded = nil
			h = newRecon2833Harness()
		})

		AfterEach(func() {
			// C7 round 3 (#4914389316): deletion before the close-error
			// assertion, mirroring the sibling teardown's ordering.
			closeErr := h.Close()
			for _, correlationID := range seeded {
				_, err := db.ExecContext(context.Background(),
					"DELETE FROM audit_events WHERE correlation_id = $1", correlationID)
				Expect(err).ToNot(HaveOccurred())
			}
			Expect(closeErr).NotTo(HaveOccurred())
		})

		It("IT-RECON-2833-040 [BR-AUDIT-005, CC7.2, AU-11]: the reconstruction is identical across simulated CR cleanup and the live read fails closed not_found while the history read serves the full row", func() {
			GinkgoHelper()
			testID := generateTestID()
			correlation := "rr-recon-" + testID[len("test-"):]
			seeded = append(seeded, correlation)
			execName := "wfe-recon-" + testID[len("test-"):]
			eaName := "ea-recon-" + testID[len("test-"):]
			base := h.orderedBase()

			seedRecon2833SuccessJourney(h, correlation, execName, eaName, "prod", "cluster-a", base)

			By("BEFORE cleanup: the full row reconstructs from the audit trail")
			before := h.historyRowsFor(correlation)
			Expect(before.Rows).To(HaveLen(1))
			// Flipped with the mapper fix (terminal started_at fold — see the
			// IT-RECON-2833-010 block): with the gap closed, the reconstructed
			// row is complete on BOTH sides of the cleanup boundary and every
			// reconstructable dimension is present on each side.
			Expect(string(before.Rows[0].Completeness)).To(Equal("complete"))
			Expect(string(before.Rows[0].LatestPhase.Value)).To(Equal("Completed"))

			By("AFTER simulated CR cleanup: the identical projection serves again")
			// There are no CRs to delete — the route never reads any. The
			// cleanup is therefore simulated as a no-op on the CR-registry
			// side, and the meaningful assertion is the one below: the audit
			// projection is identical across the boundary. Rows re-serialize
			// through the same ogen jx encoder the DS handler uses (plain
			// encoding/json cannot marshal unset Opt fields); observed_at is
			// the per-request reconstruction time and is normalized away.
			after := h.historyRowsFor(correlation)
			Expect(after.Rows).To(HaveLen(1))
			encodeRows := func(rows []ogenclient.ExecutionHistoryProjection) string {
				normalized := make([]ogenclient.ExecutionHistoryProjection, len(rows))
				copy(normalized, rows)
				for i := range normalized {
					normalized[i].ObservedAt = time.Time{}
				}
				encoder := &jx.Encoder{}
				encoded := ogenclient.ExecutionHistoryResponse{Rows: normalized}
				encoded.Encode(encoder)
				return encoder.String()
			}
			Expect(encodeRows(after.Rows)).To(Equal(encodeRows(before.Rows)),
				"the history projection must be identical before and after CR cleanup")

			By("The LIVE read of the same service fails closed not_found against the post-cleanup registry")
			// One AF service instance, both families: the live ExecutionSource
			// is the post-cleanup registry (no CR); the history source is the
			// same DS the journeys wrote to.
			ogenDS, err := afds.NewOgenClient(afds.OgenClientConfig{
				BaseURL:   h.ts.URL,
				Transport: recon2833BearerTransport{token: "it-recon-2833-token"},
				Timeout:   10 * time.Second,
				Logger:    logr.Discard(),
			})
			Expect(err).ToNot(HaveOccurred())
			service, err := execread.NewService(execread.Dependencies{
				Executions:       recon2833GoneK8s{},
				ExecutionHistory: ogenDS,
				Authorizer:       allowAllAuthorizer{},
				Logger:           logr.Discard(),
			})
			Expect(err).ToNot(HaveOccurred())

			ctx := context.Background()
			user := &auth.UserIdentity{Username: "recon-2833-user"}
			_, liveErr := service.GetExecution(ctx, user, execName)
			Expect(liveErr).To(HaveOccurred(), "the live read must fail for a correlation whose CR is gone")
			Expect(execread.StateOf(liveErr)).To(Equal(inventory.StateNotFound),
				"the live family's answer to a gone CR is not_found — it has no reconstruction equivalent")

			history, histErr := service.GetExecutionHistory(ctx, user, execName, execread.HistoryDetailScope{})
			Expect(histErr).ToNot(HaveOccurred())
			Expect(history.Source).To(Equal(execread.HistorySourceName))
			Expect(history.Execution).ToNot(BeNil())
			Expect(history.Execution.Phase).To(Equal("Completed"),
				"the history family of the SAME service reconstructs the deleted execution in full")

			By("The boundary honesty rides provenance, not totals (AU-11)")
			listRecorder := httptest.NewRecorder()
			newRecon2833AFChain(h).ServeHTTP(listRecorder,
				httptest.NewRequest(http.MethodGet, "/api/v1/console/execution-history?correlationId="+correlation, nil))
			Expect(listRecorder.Code).To(Equal(http.StatusOK))
			Expect(listRecorder.Body.String()).To(ContainSubstring(`"source":"` + execread.HistorySourceName + `"`))
			Expect(listRecorder.Body.String()).ToNot(ContainSubstring(`"total"`))
		})
	})
