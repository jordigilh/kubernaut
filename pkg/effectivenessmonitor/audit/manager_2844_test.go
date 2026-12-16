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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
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
// CodeRabbit #2851: these specs exercise the REAL BufferedAuditStore
// (admission, batching, retry, quarantine, flush verification) and mock
// ONLY the external DataStorage boundary, per AGENTS.md's mock strategy —
// a hand-rolled store double could not detect background-quarantine false
// success or a flush mislabeling an accepted loss.
//
// BR-AUDIT-005, ADR-032, SOC2 CC7.2, FedRAMP AU-2/AU-3.
func TestEffectivenessMonitorAuditManagerSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "EffectivenessMonitor Audit Manager Suite")
}

// recordingDSClient is a fake DataStorageClient (the ONLY external
// dependency mocked here): it records written batches and can be set to
// fail with a configurable error.
type recordingDSClient struct {
	mu      sync.Mutex
	batches [][]*ogenclient.AuditEventRequest
	err     error
}

func (c *recordingDSClient) StoreBatch(_ context.Context, events []*ogenclient.AuditEventRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	batch := make([]*ogenclient.AuditEventRequest, len(events))
	copy(batch, events)
	c.batches = append(c.batches, batch)
	return nil
}

func (c *recordingDSClient) totalEventsWritten() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := 0
	for _, b := range c.batches {
		total += len(b)
	}
	return total
}

func (c *recordingDSClient) setErr(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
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
		ctx      context.Context
		dsClient *recordingDSClient
		store    pkgaudit.AuditStore
		mgr      *emaudit.Manager
	)

	BeforeEach(func() {
		ctx = context.Background()
		dsClient = &recordingDSClient{}
		var err error
		store, err = pkgaudit.NewBufferedStore(dsClient, pkgaudit.Config{
			BufferSize:    100,
			BatchSize:     100,
			FlushInterval: 10 * time.Second,
			MaxRetries:    1,
		}, "effectivenessmonitor-controller", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		mgr = emaudit.NewManager(store, logr.Discard())
	})

	AfterEach(func() {
		// CodeRabbit #2851: never discard the shutdown result.
		Expect(store.Close()).To(Succeed(), "no-loss spec: clean shutdown is part of the contract")
	})

	// UT-EM-2844-011: the terminal event gains a verifiable write — the
	// event must be DURABLY WRITTEN (received by DataStorage) before
	// RecordAssessmentCompleted returns nil (RED on pre-#2844 code, which
	// never flushed — the event would still sit in the buffer).
	It("UT-EM-2844-011: durably writes the terminal assessment.completed event before returning", func() {
		Expect(mgr.RecordAssessmentCompleted(ctx, newCompletedEA(), "full")).To(Succeed())

		Expect(dsClient.totalEventsWritten()).To(Equal(1),
			"the Store+Flush verification contract means nil == durably written")
		Expect(dsClient.batches).To(HaveLen(1))
		event := dsClient.batches[0][0]
		Expect(event).ToNot(BeNil())
		Expect(event.EventType).To(Equal("effectiveness.assessment.completed"))
		Expect(event.CorrelationID).To(Equal("rr-2844"))
	})

	// UT-EM-2844-012: a failed verification is surfaced to the caller —
	// EM's terminal event must not report success on an unverified write.
	// The real store retains the batch for the tick loop to retry.
	It("UT-EM-2844-012: surfaces a Flush failure to the caller", func() {
		dsClient.setErr(pkgaudit.NewHTTPError(503, "datastorage unavailable"))
		err := mgr.RecordAssessmentCompleted(ctx, newCompletedEA(), "full")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("flush"))

		// The event is retained in the store, not lost: after recovery the
		// shutdown drain in Close() writes it. Close also discloses the
		// earlier failed batch (observable, not silent).
		dsClient.setErr(nil)
		closeErr := store.Close()
		Expect(closeErr).To(HaveOccurred(),
			"the earlier failed batch must be disclosed at shutdown")
		Expect(closeErr.Error()).To(ContainSubstring("failed batches"))
		Expect(dsClient.totalEventsWritten()).To(Equal(1),
			"retained event is durably written by the shutdown drain after recovery")
	})

	// UT-EM-2844-013: a rejected admission is surfaced to the caller, and
	// no flush/write happens for the rejected event.
	It("UT-EM-2844-013: surfaces an admission rejection to the caller", func() {
		// A closed store rejects admission at the real StoreAudit seam.
		Expect(store.Close()).To(Succeed())
		err := mgr.RecordAssessmentCompleted(ctx, newCompletedEA(), "full")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("closed"))
		Expect(dsClient.totalEventsWritten()).To(Equal(0),
			"no write for a rejected admission")
	})

	// UT-EM-2844-015 (CodeRabbit #2851, comment 4935323317; round-7 plan
	// M-R2-2/M-R3-2): the terminal event carries a deterministic
	// CONTENT-BOUND EventID — same assessment re-emitted → same id
	// (DD-AUDIT-010 same-id/same-content; dedup-able at the deferred-413
	// lane); a DIFFERENT assessment of the same RR → distinct id.
	It("UT-EM-2844-015: assigns a deterministic content-bound EventID", func() {
		ea := newCompletedEA()
		Expect(mgr.RecordAssessmentCompleted(ctx, ea, "full")).To(Succeed())
		first := dsClient.batches[0][0]
		id1, ok := first.EventID.Get()
		Expect(ok).To(BeTrue(), "the terminal event carries an explicit EventID")

		// Re-emission of the SAME assessment: same id.
		Expect(mgr.RecordAssessmentCompleted(ctx, ea, "full")).To(Succeed())
		second := dsClient.batches[1][0]
		id2, ok2 := second.EventID.Get()
		Expect(ok2).To(BeTrue())
		Expect(id2.String()).To(Equal(id1.String()),
			"a re-emission of the same assessment hashes to the same id")

		// A DIFFERENT assessment of the same RR (distinct CR name and
		// completed_at): distinct id.
		other := newCompletedEA()
		other.Name = "ea-2844-other"
		other.Status.CompletedAt = &metav1.Time{Time: metav1.Now().Add(time.Hour)}
		Expect(mgr.RecordAssessmentCompleted(ctx, other, "full")).To(Succeed())
		third := dsClient.batches[2][0]
		id3, ok3 := third.EventID.Get()
		Expect(ok3).To(BeTrue())
		Expect(id3.String()).ToNot(Equal(id1.String()),
			"a distinct assessment of the same RR hashes to a distinct id")

		// Fixture ground-truth fidelity (fresh-eyes review finding 3): the
		// recording client above ACCEPTS the same-id re-emission, which
		// pins the id-determinism but not the documented re-emission
		// outcome — production DataStorage 409s a deterministic-id
		// re-emission per DD-AUDIT-010, routing it to quarantine: NO data
		// lost (the persisted copy exists), observable at Close. This
		// phase pins that terminal (uses its own store — the AfterEach
		// clean-shutdown contract does not hold for accepted loss).
		rejecting := &recordingDSClient{}
		rejecting.setErr(pkgaudit.NewHTTPError(409, "event id conflict"))
		rejectingStore, err := pkgaudit.NewBufferedStore(rejecting, pkgaudit.Config{
			BufferSize: 100, BatchSize: 100, FlushInterval: 10 * time.Second, MaxRetries: 1,
		}, "effectiveness-monitor", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		rejectingMgr := emaudit.NewManager(rejectingStore, logr.Discard())
		err = rejectingMgr.RecordAssessmentCompleted(ctx, newCompletedEA(), "full")
		Expect(err).To(HaveOccurred(),
			"a 409-rejected terminal event must never be reported as stored")
		Expect(errors.Is(err, pkgaudit.ErrQuarantinedDuringFlush)).To(BeTrue(),
			"the re-emission terminates as observable accepted loss, per the DD-AUDIT-010 409 ruling")
		closeErr := rejectingStore.Close()
		Expect(closeErr).To(MatchError(ContainSubstring("quarantined")),
			"the loss is disclosed at shutdown, never silent")
		Expect(closeErr.Error()).ToNot(ContainSubstring("timeout waiting"),
			"a shutdown timeout must not pass as the quarantine disclosure")
	})

	// UT-EM-2844-016 (round-8 plan N1, CodeRabbit review 6361641116): the
	// typed hash-input struct must serialize BYTE-IDENTICALLY to the
	// previous sorted-map projection — the hashed identity is unchanged.
	// This spec recomputes the id with the PRE-change map projection (kept
	// here as ground truth: encoding/json sorts map keys; the typed struct
	// declares its fields in the same alphabetical tag order) and pins
	// equality, so any future field-order or field-set drift in the typed
	// projection changes an existing deterministic id and FAILS here.
	It("UT-EM-2844-016: the typed projection preserves the deterministic id byte-for-byte", func() {
		ea := newCompletedEA()
		Expect(mgr.RecordAssessmentCompleted(ctx, ea, "full")).To(Succeed())
		produced := dsClient.batches[0][0]
		idProduced, ok := produced.EventID.Get()
		Expect(ok).To(BeTrue(), "the terminal event carries an explicit EventID")

		// Ground truth: the legacy map-based projection (pre round-8).
		var legacyAssessed []string
		if ea.Status.Components.HealthAssessed {
			legacyAssessed = append(legacyAssessed, "health")
		}
		if ea.Status.Components.HashComputed {
			legacyAssessed = append(legacyAssessed, "hash")
		}
		if ea.Status.Components.AlertAssessed {
			legacyAssessed = append(legacyAssessed, "alert")
		}
		if ea.Status.Components.MetricsAssessed {
			legacyAssessed = append(legacyAssessed, "metrics")
		}
		legacyHashInput := map[string]any{
			"correlation_id":      ea.Spec.CorrelationID,
			"components_assessed": legacyAssessed,
			"signal_name":         ea.Spec.SignalName,
			"details":             fmt.Sprintf("Assessment completed: %s", "full"),
			"completed_at":        ea.Status.CompletedAt.Time.UTC().Format(time.RFC3339Nano),
			"reason":              "full",
		}
		legacyJSON, err := json.Marshal(legacyHashInput)
		Expect(err).ToNot(HaveOccurred())
		legacyHash := sha256.Sum256(legacyJSON)
		legacyID := uuid.NewSHA1(uuid.NameSpaceURL, []byte(fmt.Sprintf(
			"effectivenessmonitor/assessment-completed/%s/%s/%s/%s/%s",
			ea.UID,
			ea.Status.CompletedAt.Time.UTC().Format(time.RFC3339Nano),
			ea.Spec.CorrelationID, "full", hex.EncodeToString(legacyHash[:]),
		)))
		Expect(idProduced.String()).To(Equal(legacyID.String()),
			"the typed struct projection must not change any deterministic assessment id")
	})

	// UT-EM-2844-014 (round-6 review finding 1, BLOCKER pin): the terminal
	// event must NEVER be falsely certified when DataStorage 4xx-rejects it —
	// regardless of whether the store's tick flush or the helper's own flush
	// is the one that quarantines it. Uses its own store instance (the
	// AfterEach clean-shutdown contract does not hold for accepted loss).
	It("UT-EM-2844-014: never falsely succeeds when DataStorage rejects the terminal event", func() {
		rejecting := &recordingDSClient{}
		rejecting.setErr(pkgaudit.NewHTTPError(400, "schema violation"))
		rejectingStore, err := pkgaudit.NewBufferedStore(rejecting, pkgaudit.Config{
			BufferSize:    100,
			BatchSize:     100,
			FlushInterval: 10 * time.Second,
			MaxRetries:    1,
		}, "effectiveness-monitor", logr.Discard())
		Expect(err).ToNot(HaveOccurred())

		rejectingMgr := emaudit.NewManager(rejectingStore, logr.Discard())
		err = rejectingMgr.RecordAssessmentCompleted(ctx, newCompletedEA(), "full")
		Expect(err).To(HaveOccurred(),
			"AC3: a 4xx-rejected terminal event must never be reported as stored")
		Expect(errors.Is(err, pkgaudit.ErrQuarantinedDuringFlush)).To(BeTrue(),
			"the failure must be identifiable as accepted-loss quarantine, not a retryable outage")

		closeErr := rejectingStore.Close()
		Expect(closeErr).To(HaveOccurred())
		Expect(closeErr.Error()).To(ContainSubstring("quarantined"),
			"the loss is disclosed at shutdown, never silent")
		// CodeRabbit #2851 (4934935981): the timeout error also embeds
		// quarantined=N — reject it explicitly.
		Expect(closeErr.Error()).ToNot(ContainSubstring("timeout waiting"),
			"a shutdown timeout must not pass as the quarantine disclosure")
		Expect(rejecting.totalEventsWritten()).To(Equal(0))
	})
})
