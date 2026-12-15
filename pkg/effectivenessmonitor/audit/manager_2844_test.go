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

package audit_test

import (
	"context"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	eav1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	pkgaudit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	emaudit "github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/audit"
)

// Issue #2844 AC3: write-verification for log-only (EM) callers.
// RecordAssessmentCompleted is EM's terminal event; it must gain the same
// Store+Flush write-verification WFE already has (storeMandatoryAudit).
//
// BR-AUDIT-005, ADR-032, SOC2 CC7.2, FedRAMP AU-2/AU-3.
func TestEffectivenessMonitorAuditManagerSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "EffectivenessMonitor Audit Manager Suite")
}

// flushRecordingStore is a minimal AuditStore double that records Store and
// Flush calls (mock of an external-dependency seam only; the real business
// logic under test is the EM audit Manager).
type flushRecordingStore struct {
	mu         sync.Mutex
	storeCalls int
	flushCalls int
	storeErr   error
	flushErr   error
	lastEvent  *ogenclient.AuditEventRequest
}

func (s *flushRecordingStore) StoreAudit(_ context.Context, event *ogenclient.AuditEventRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storeCalls++
	s.lastEvent = event
	return s.storeErr
}

func (s *flushRecordingStore) Flush(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushCalls++
	return s.flushErr
}

func (s *flushRecordingStore) Close() error { return nil }

func (s *flushRecordingStore) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.storeCalls, s.flushCalls
}

func newCompletedEA() *eav1.EffectivenessAssessment {
	return &eav1.EffectivenessAssessment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ea-2844",
			Namespace: "default",
		},
		Spec: eav1.EffectivenessAssessmentSpec{
			CorrelationID: "rr-2844",
			SignalName:    "sig-2844",
			ClusterID:     "cluster-2844",
		},
		Status: eav1.EffectivenessAssessmentStatus{
			Components: eav1.EAComponents{
				HealthAssessed: true,
				HashComputed:   true,
			},
			CompletedAt: &metav1.Time{Time: metav1.Now().Time},
		},
	}
}

var _ = Describe("Manager RecordAssessmentCompleted write-verification (Issue #2844, BR-AUDIT-005)", func() {
	var (
		ctx   context.Context
		store *flushRecordingStore
		mgr   *emaudit.Manager
	)

	BeforeEach(func() {
		ctx = context.Background()
		store = &flushRecordingStore{}
		mgr = emaudit.NewManager(store, logr.Discard())
	})

	// UT-EM-2844-011: the terminal event gains a verifiable write — Flush
	// must follow Store so persistence is verified before the caller
	// proceeds (RED on pre-#2844 code, which never flushed).
	It("flushes after storing the terminal assessment.completed event", func() {
		Expect(mgr.RecordAssessmentCompleted(ctx, newCompletedEA(), "full")).To(Succeed())

		storeCalls, flushCalls := store.counts()
		Expect(storeCalls).To(Equal(1))
		Expect(flushCalls).To(Equal(1), "RecordAssessmentCompleted must verify the write via Flush (issue #2844 AC3)")
		Expect(store.lastEvent).ToNot(BeNil())
		Expect(store.lastEvent.EventType).To(Equal("effectiveness.assessment.completed"))
	})

	// UT-EM-2844-012: a failed verification is surfaced to the caller —
	// EM's terminal event must not report success on an unverified write.
	It("surfaces a Flush failure to the caller", func() {
		store.flushErr = context.DeadlineExceeded
		err := mgr.RecordAssessmentCompleted(ctx, newCompletedEA(), "full")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("flush"))
	})

	// UT-EM-2844-013: a rejected admission is surfaced to the caller.
	It("surfaces a Store failure to the caller", func() {
		store.storeErr = pkgaudit.NewHTTPError(400, "rejected")
		err := mgr.RecordAssessmentCompleted(ctx, newCompletedEA(), "full")
		Expect(err).To(HaveOccurred())
		_, flushCalls := store.counts()
		Expect(flushCalls).To(Equal(0), "no flush after a failed admission")
	})
})
