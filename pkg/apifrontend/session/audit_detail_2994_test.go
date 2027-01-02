package session_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	adksession "google.golang.org/adk/v2/session"

	v1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

// BR-AUDIT-005 (#2994 Slice 1): session.created Detail must use the keys
// audit.buildSessionCreatedPayload reads (session_id = CRD name per schema,
// a2a_task_id, user_identity), or the REQUIRED payload fields persist empty
// (SOC2 CC7.2, FedRAMP AU-2/AU-3, ASVS v5.0.0 V16.2.1/V16.2.4/V16.5.3).
var _ = Describe("session.created audit detail keys (#2994)", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("UT-AF-2994-004: CRD-create path writes session_id, a2a_task_id and user_identity", func() {
		k8s := newFakeClient(newScheme())
		recorder := &recordingEmitter{}
		svc := session.NewCRDSessionService(adksession.InMemoryService(), k8s, newScheme(), "test-ns",
			session.WithAuditor(recorder),
		)

		_, err := svc.CreateInvestigationSession(ctx, session.CreateISConfig{
			RRNamespace: "prod",
			RRName:      "rr-2994-001",
			TaskID:      "task-2994-001",
			Username:    "sre-alice",
			JoinMode:    v1alpha1.SessionJoinModeTakeover,
		})
		Expect(err).NotTo(HaveOccurred())

		var found bool
		for _, e := range recorder.events() {
			if e.Type != audit.EventSessionCreated {
				continue
			}
			found = true
			Expect(e.Detail["session_id"]).To(Equal("is-rr-2994-001"),
				"BR-AUDIT-005/AU-3: session_id is the InvestigationSession CRD name per the schema description")
			Expect(e.Detail["a2a_task_id"]).To(Equal("task-2994-001"),
				"BR-AUDIT-005/AU-3: buildSessionCreatedPayload reads a2a_task_id; the old task_id key was dropped")
			Expect(e.Detail["user_identity"]).To(Equal("sre-alice"),
				"BR-AUDIT-005/AU-3: buildSessionCreatedPayload reads user_identity")
		}
		Expect(found).To(BeTrue(), "expected EventSessionCreated audit event")
	})

	It("UT-AF-2994-005: deferred path writes session_id = CRD name, not the ADK session UUID", func() {
		k8s := newFakeClient(newScheme())
		recorder := &recordingEmitter{}
		svc := session.NewCRDSessionService(adksession.InMemoryService(), k8s, newScheme(), "test-ns",
			session.WithAuditor(recorder),
		)

		// Empty SessionID: the CRD name is generated as isess-<unixnano>
		// while ADK assigns its own UUID, so the two values genuinely differ
		// and the assertion discriminates the CRD-name semantics.
		req := adksession.CreateRequest{
			AppName: "kubernaut-apifrontend",
			UserID:  "jane.doe",
			State:   createConfigState(),
		}
		_, err := svc.Create(ctx, &req)
		Expect(err).NotTo(HaveOccurred())

		var found bool
		for _, e := range recorder.events() {
			if e.Type != audit.EventSessionCreated {
				continue
			}
			found = true
			Expect(e.Detail["session_id"]).To(HavePrefix("isess-"),
				"BR-AUDIT-005/CC7.2: session_id carries the CRD name everywhere (DD owner decision #2), not the ADK session UUID")
		}
		Expect(found).To(BeTrue(), "expected EventSessionCreated audit event")
	})
})

// BR-AUDIT-005 (#2994 Slice 1, OCR round-1): session.deleted must carry the
// same session_id semantics as session.created (CRD name, DD owner decision
// #2) or the created→deleted trail cannot be joined from audit traces alone
// (SOC2 CC7.2, FedRAMP AU-2/AU-3, ASVS v5.0.0 V16.2.1/V16.2.4).
var _ = Describe("session.deleted audit detail keys (#2994)", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("UT-AF-2994-029: delete path writes session_id = CRD name so the created→deleted trail joins", func() {
		k8s := newFakeClient(newScheme())
		recorder := &recordingEmitter{}
		svc := session.NewCRDSessionService(adksession.InMemoryService(), k8s, newScheme(), "test-ns",
			session.WithAuditor(recorder),
		)

		// Empty SessionID: the CRD name is generated as isess-<unixnano>
		// while ADK assigns its own UUID, so the two values genuinely differ.
		createReq := adksession.CreateRequest{
			AppName: "kubernaut-apifrontend",
			UserID:  "jane.doe",
			State:   createConfigState(),
		}
		resp, err := svc.Create(ctx, &createReq)
		Expect(err).NotTo(HaveOccurred())

		var crdName string
		for _, e := range recorder.events() {
			if e.Type == audit.EventSessionCreated {
				crdName = e.Detail["session_id"]
			}
		}
		Expect(crdName).To(HavePrefix("isess-"), "created event must carry the CRD name")

		err = svc.Delete(ctx, &adksession.DeleteRequest{
			AppName:   "kubernaut-apifrontend",
			UserID:    "jane.doe",
			SessionID: resp.Session.ID(),
		})
		Expect(err).NotTo(HaveOccurred())

		var found bool
		for _, e := range recorder.events() {
			if e.Type != audit.EventSessionDeleted {
				continue
			}
			found = true
			Expect(e.Detail["session_id"]).To(Equal(crdName),
				"BR-AUDIT-005/CC7.2: the deleted record joins the created record's CRD-name session_id")
		}
		Expect(found).To(BeTrue(), "expected EventSessionDeleted audit event")
	})
})
