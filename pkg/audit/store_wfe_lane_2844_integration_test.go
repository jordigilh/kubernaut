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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	audit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	wfeaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"
)

// IT-AU-2844-033 (CodeRabbit #2851 pre-merge check, issue #2844 AC5):
// a mandatory-audit CALLER — the WFE cancel lane, driven through the REAL
// workflowexecution audit manager's storeMandatoryAudit path
// (RecordPhaseTransitionedFor for the Cancelling -> Cancelled pair) —
// survives a bounded DataStorage outage window with ZERO permanent event
// loss and ZERO quarantined retryable failures.
//
// This closes the gap between the store-level outage IT (IT-AU-2844-014)
// and the production caller: the full chain WFE manager -> Store+Flush
// verification -> BufferedAuditStore admission/retry -> OpenAPIClientAdapter
// -> real HTTP runs end-to-end, with only the DataStorage wire mocked.
//
// Deterministic per #2844 amendment 4: the outage window starts when the
// FIRST request arrives (setup delays cannot consume it) and is pinned
// strictly inside the store's first backoff gap (~1s), far under the total
// retry budget (MaxRetries=3 => ~1s+2s backoff).
//
// BR-AUDIT-005 / ADR-032 / SOC2 CC7.2 / FedRAMP AU-2/AU-3/AU-9.
var _ = Describe("WFE cancel lane across a DataStorage outage window (Issue #2844 AC5, BR-AUDIT-005)", func() {
	var (
		ctx            context.Context
		rejected       int64
		accepted       int64
		server         *httptest.Server
		writeErrs      chan error // CodeRabbit #2851: fixture write failures must fail the spec, not hide
		bodiesMu       sync.Mutex // CodeRabbit #2851 (4922874563): guards acceptedBodies
		acceptedBodies []string   // captured request bodies for identity assertions
	)

	BeforeEach(func() {
		ctx = context.Background()
		rejected = 0
		accepted = 0
		writeErrs = make(chan error, 16)
		acceptedBodies = nil

		var outageEnds atomic.Value // time.Time; set on first request
		var firstOnce sync.Once

		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.Method).To(Equal(http.MethodPost))
			Expect(r.URL.Path).To(Equal("/api/v1/audit/events/batch"))

			body, readErr := io.ReadAll(r.Body)
			Expect(readErr).ToNot(HaveOccurred())
			eventCount := int64(strings.Count(string(body), `"event_action"`))

			// The outage window starts on the first request so setup delays
			// cannot consume it (CodeRabbit #2851).
			firstOnce.Do(func() {
				outageEnds.Store(time.Now().Add(200 * time.Millisecond))
			})

			ends, _ := outageEnds.Load().(time.Time)
			if time.Now().Before(ends) {
				atomic.AddInt64(&rejected, 1)
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusServiceUnavailable)
				if _, writeErr := w.Write([]byte(`{"type":"about:blank","title":"Service Unavailable","status":503}`)); writeErr != nil {
					// CodeRabbit #2851: fixture write failures must fail the
					// spec, distinct from the outage behavior under test.
					select {
					case writeErrs <- writeErr:
					default:
					}
				}
				return
			}
			atomic.AddInt64(&accepted, eventCount)
			// CodeRabbit #2851 (4922874563): capture the accepted body (under
			// the mutex — the store's retries can serve concurrent requests)
			// so the spec can assert the event IDENTITY, not just the count.
			bodiesMu.Lock()
			acceptedBodies = append(acceptedBodies, string(body))
			bodiesMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			if _, writeErr := w.Write([]byte(`{"event_ids":[],"message":"Batch created successfully"}`)); writeErr != nil {
				select {
				case writeErrs <- writeErr:
				default:
				}
			}
		}))
	})

	AfterEach(func() {
		server.Close()
	})

	It("IT-AU-2844-033: the WFE cancel lane survives the outage with zero permanent loss and zero quarantine", func() {
		client, err := audit.NewOpenAPIClientAdapterWithTransport(server.URL, 5*time.Second, http.DefaultTransport)
		Expect(err).ToNot(HaveOccurred())

		store, err := audit.NewBufferedStore(client, audit.Config{
			BufferSize:    100,
			BatchSize:     50,
			FlushInterval: 500 * time.Millisecond,
			MaxRetries:    3, // retry budget (~1s+~2s backoff) exceeds the 200ms outage window
		}, "workflowexecution", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		defer func() { ExpectWithOffset(1, store.Close()).To(Succeed()) }()

		concrete := store.(*audit.BufferedAuditStore)

		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "wfe-2844",
				Namespace:         "default",
				UID:               "wfe-uid-2844",
				CreationTimestamp: metav1.Now(),
			},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				RemediationRequestRef: corev1.ObjectReference{
					Name: "rr-2844",
					UID:  "rr-uid-2844",
				},
				TargetResource: "Deployment/sig-2844",
				ClusterID:      "cluster-2844",
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase: "Cancelled",
			},
		}

		mgr := wfeaudit.NewManager(store, logr.Discard())

		// The cancel-lane event is emitted INTO the outage window; the
		// mandatory Store+Flush verification retries through it and returns
		// nil only once the event is durably written (ADR-032).
		start := time.Now()
		err = mgr.RecordPhaseTransitionedFor(ctx, wfe, "Cancelling", "Cancelled")
		Expect(err).ToNot(HaveOccurred(), "the WFE cancel lane must survive the outage with zero permanent loss")
		Expect(time.Since(start)).To(BeNumerically("<", 15*time.Second),
			"the deterministic outage resolves within the store's retry budget")

		// Zero permanent loss, zero quarantine of retryable failures.
		Expect(atomic.LoadInt64(&accepted)).To(Equal(int64(1)),
			"exactly one cancel-lane event durably written")
		Expect(atomic.LoadInt64(&rejected)).To(BeNumerically(">", 0),
			"the outage window must actually have rejected writes")
		Expect(concrete.QuarantinedCount()).To(Equal(int64(0)),
			"a retryable 503 outage must never quarantine events")

		// CodeRabbit #2851 (4922874563): verify the expected event IDENTITIES
		// after recovery — decode the accepted batch structurally and assert
		// the WFE identity and the Cancelling -> Cancelled phase pair, not
		// just raw substrings. A structural decode cannot pass on a wrong
		// wire shape.
		bodiesMu.Lock()
		captured := make([]string, len(acceptedBodies))
		copy(captured, acceptedBodies)
		bodiesMu.Unlock()
		Expect(captured).To(HaveLen(1), "exactly one accepted batch")

		var envelope []struct {
			EventType     string `json:"event_type"`
			CorrelationID string `json:"correlation_id"`
			EventData     struct {
				ogenclient.WorkflowExecutionAuditPayload
			} `json:"event_data"`
		}
		Expect(json.Unmarshal([]byte(captured[0]), &envelope)).To(Succeed(),
			"the accepted batch body must decode as the wire-shaped event envelope")
		Expect(envelope).To(HaveLen(1), "exactly one cancel-lane event")
		event := envelope[0]
		Expect(event.EventType).To(Equal(wfeaudit.EventTypePhaseTransitioned),
			"the written event must be the cancel lane's phase.transitioned event (identity, not count)")
		Expect(event.CorrelationID).To(Equal("rr-2844"),
			"the written event must carry the WFE's RemediationRequestRef correlation ID")
		payload := event.EventData.WorkflowExecutionAuditPayload
		Expect(string(payload.EventType)).To(Equal(wfeaudit.EventTypePhaseTransitioned),
			"the EventData discriminator must match the outer event_type")
		Expect(payload.ExecutionName).To(Equal("wfe-2844"),
			"the WFE identity: the recorded execution_name")
		Expect(string(payload.Phase)).To(Equal("Cancelled"),
			"the verbatim terminal CRD phase (crd_* discipline)")
		previous, hasPrevious := payload.PreviousPhase.Get()
		Expect(hasPrevious).To(BeTrue(),
			"the transition pair must carry the pre-transition phase for trajectory reconstruction")
		Expect(string(previous)).To(Equal("Cancelling"),
			"the cancel lane's verbatim Cancelling -> Cancelled pair")

		// CodeRabbit #2851: any fixture write failure surfaced by the handler
		// fails the spec instead of masquerading as outage behavior.
		Expect(writeErrs).To(BeEmpty())
	})
})
