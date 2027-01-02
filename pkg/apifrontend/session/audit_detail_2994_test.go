package session_test

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	adksession "google.golang.org/adk/v2/session"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/go-logr/logr"
)

// BR-AUDIT-005: session.created Detail must use the keys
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

// BR-AUDIT-005: session.deleted must carry the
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

// BR-AUDIT-005: the REUSED Delete
// branches deliberately keep session_id = CRD name even though the CRD now
// belongs to a DIFFERENT live session. The dying session's ADK UUID appears
// in no audit event of its own (its session.created is keyed by the same CRD
// name per DD owner decision #2), so writing the UUID would orphan the
// deleted record from its own trail; reused="true" + crd_name disambiguate
// the live session (SOC2 CC7.2, FedRAMP AU-2/AU-3, ASVS v5.0.0 V16.2.1).
var _ = Describe("session.deleted reuse-path audit detail (#2994)", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("UT-AF-2994-030: reuse-path Delete emits session_id = CRD name, reused=true — not the dying session's UUID", func() {
		k8s := newFakeClient(newScheme())
		recorder := &recordingEmitter{}
		svc := session.NewCRDSessionService(adksession.InMemoryService(), k8s, newScheme(), "test-ns",
			session.WithAuditor(recorder),
		)
		dec := session.NewServiceDecorator(svc)

		// Fixture derivation (mirrors IT-AF-2903-OWNER-018): generation 1
		// task CRD is-rr-030 is registered by task-030-gen1, then session
		// sess-030-s1 CLAIM-links to it (crdIndex[sess-030-s1] = is-rr-030,
		// crdOwners[is-rr-030] = sess-030-s1). Driving gen1 terminal and
		// creating the replacement under task-030-gen2 FORCE-claims the
		// name (crdOwners[is-rr-030] = task-030-gen2), so Delete of the
		// dying session hits the reuse branch: crdIndex still maps it to
		// is-rr-030, but the CRD belongs to a different live owner.
		_, err := svc.CreateInvestigationSession(ctx, session.CreateISConfig{
			RRNamespace: "test-ns", RRName: "rr-030", TaskID: "task-030-gen1",
			Username: "alice@corp", JoinMode: v1alpha1.SessionJoinModeStart,
		})
		Expect(err).NotTo(HaveOccurred())
		var gen1 v1alpha1.InvestigationSession
		Expect(k8s.Get(ctx, types.NamespacedName{Name: "is-rr-030", Namespace: "test-ns"}, &gen1)).To(Succeed())
		gen1.Status.Phase = v1alpha1.SessionPhaseActive
		Expect(k8s.Status().Update(ctx, &gen1)).To(Succeed())

		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp"})
		claimCtx := session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-030-gen1"})
		_, err = dec.Create(claimCtx, &adksession.CreateRequest{
			AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-030-s1",
		})
		Expect(err).NotTo(HaveOccurred())

		Expect(svc.UpdatePhase(ctx, "task-030-gen1", v1alpha1.SessionPhaseFailed, "terminal", "alice@corp")).To(Succeed())
		_, err = svc.CreateInvestigationSession(ctx, session.CreateISConfig{
			RRNamespace: "test-ns", RRName: "rr-030", TaskID: "task-030-gen2",
			Username: "alice@corp", JoinMode: v1alpha1.SessionJoinModeStart,
		})
		Expect(err).NotTo(HaveOccurred())

		// Trace-rebuttal ground truth: the dying session's UUID appears in
		// NO audit event of its own — every event in its trail so far is
		// keyed by the CRD name (its created event included).
		for _, e := range recorder.events() {
			for k, v := range e.Detail {
				Expect(v).NotTo(Equal("sess-030-s1"),
					"key %q: the dying session's UUID must not appear in its audit trail (CC7.2)", k)
			}
		}
		var createdFound bool
		for _, e := range recorder.events() {
			if e.Type == audit.EventSessionCreated && e.Detail["session_id"] == "is-rr-030" {
				createdFound = true
			}
		}
		Expect(createdFound).To(BeTrue(),
			"the dying session's created event is keyed by the CRD name — the join the deleted event must preserve")

		err = svc.Delete(ctx, &adksession.DeleteRequest{
			AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-030-s1",
		})
		Expect(err).NotTo(HaveOccurred())

		var deleted *audit.Event
		for _, e := range recorder.events() {
			if e.Type == audit.EventSessionDeleted && e.Detail["reused"] == "true" {
				deleted = e
			}
		}
		Expect(deleted).NotTo(BeNil(), "expected a reused=true EventSessionDeleted audit event")
		Expect(deleted.Detail["session_id"]).To(Equal("is-rr-030"),
			"BR-AUDIT-005/CC7.2: session_id carries the CRD name — the dying session's only audit identity")
		Expect(deleted.Detail["session_id"]).NotTo(Equal("sess-030-s1"),
			"the ADK UUID would orphan the deleted record from its own created→deleted trail")
		Expect(deleted.Detail["reused"]).To(Equal("true"),
			"AU-3: reused marks that the CRD now belongs to the live session")
		Expect(deleted.Detail["crd_name"]).To(Equal("is-rr-030"),
			"AU-3: crd_name disambiguates the re-registered CRD alongside reused=true")

		// The re-registered CRD belongs to the live session and survives.
		var gen2 v1alpha1.InvestigationSession
		Expect(k8s.Get(ctx, types.NamespacedName{Name: "is-rr-030", Namespace: "test-ns"}, &gen2)).To(Succeed(),
			"the reuse-path Delete must not destroy the live session's CRD")
	})
})

// capturing2994AuditStore mirrors BufferedAuditStore's persist contract: every
// stored event must pass ValidateAuditEventRequest against the embedded
// OpenAPI spec copy before buffering (validatingStore lineage).
type capturing2994AuditStore struct {
	stored []*ogenclient.AuditEventRequest
}

func (s *capturing2994AuditStore) StoreAudit(_ context.Context, event *ogenclient.AuditEventRequest) error {
	if err := sharedaudit.ValidateAuditEventRequest(event); err != nil {
		return err
	}
	s.stored = append(s.stored, event)
	return nil
}

func (*capturing2994AuditStore) Flush(context.Context) error { return nil }
func (*capturing2994AuditStore) Close() error                 { return nil }

var _ sharedaudit.AuditStore = (*capturing2994AuditStore)(nil)

// BR-AUDIT-005: the reused-branch session.deleted must stay distinguishable
// from an ordinary deletion in the PERSISTED typed payload. Both reuse
// branches drop every distinguishing key except via the Detail map's
// reused=true marker, which buildSessionDeletedPayload does not read — the
// stored record carried only session_id, indistinguishable from a normal
// deletion. The reuse branches now carry reason=crd_reused_by_newer_session
// (SOC2 CC7.2, FedRAMP AU-3, ASVS v5.0.0 V16.2.1).
var _ = Describe("session.deleted reuse-path persisted reason (#2994)", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("UT-AF-2994-037: the reuse-path Delete persists reason=crd_reused_by_newer_session in the typed payload", func() {
		k8s := newFakeClient(newScheme())
		store := &capturing2994AuditStore{}
		adapter := audit.NewStoreAdapter(store, logr.Discard())
		svc := session.NewCRDSessionService(adksession.InMemoryService(), k8s, newScheme(), "test-ns",
			session.WithAuditor(adapter),
		)
		dec := session.NewServiceDecorator(svc)

		// Fixture derivation (mirrors UT-AF-2994-030): generation 1 task CRD
		// is-rr-037 is registered by task-037-gen1, then session sess-037-s1
		// CLAIM-links to it. Driving gen1 terminal and creating the
		// replacement under task-037-gen2 FORCE-claims the name, so Delete of
		// the dying session hits the reuse branch.
		_, err := svc.CreateInvestigationSession(ctx, session.CreateISConfig{
			RRNamespace: "test-ns", RRName: "rr-037", TaskID: "task-037-gen1",
			Username: "alice@corp", JoinMode: v1alpha1.SessionJoinModeStart,
		})
		Expect(err).NotTo(HaveOccurred())
		var gen1 v1alpha1.InvestigationSession
		Expect(k8s.Get(ctx, types.NamespacedName{Name: "is-rr-037", Namespace: "test-ns"}, &gen1)).To(Succeed())
		gen1.Status.Phase = v1alpha1.SessionPhaseActive
		Expect(k8s.Status().Update(ctx, &gen1)).To(Succeed())

		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp"})
		claimCtx := session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-037-gen1"})
		_, err = dec.Create(claimCtx, &adksession.CreateRequest{
			AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-037-s1",
		})
		Expect(err).NotTo(HaveOccurred())

		Expect(svc.UpdatePhase(ctx, "task-037-gen1", v1alpha1.SessionPhaseFailed, "terminal", "alice@corp")).To(Succeed())
		_, err = svc.CreateInvestigationSession(ctx, session.CreateISConfig{
			RRNamespace: "test-ns", RRName: "rr-037", TaskID: "task-037-gen2",
			Username: "alice@corp", JoinMode: v1alpha1.SessionJoinModeStart,
		})
		Expect(err).NotTo(HaveOccurred())

		err = svc.Delete(ctx, &adksession.DeleteRequest{
			AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-037-s1",
		})
		Expect(err).NotTo(HaveOccurred())

		// The typed payload the Data Store persists — not just the Detail map.
		// The only session.deleted event keyed is-rr-037 in this fixture is
		// the reuse-path Delete of the dying session.
		var reused *ogenclient.AuditEventRequest
		for _, e := range store.stored {
			if payload, ok := e.EventData.GetApifrontendSessionDeletedPayload(); ok && payload.SessionID == "is-rr-037" {
				reused = e
			}
		}
		Expect(reused).NotTo(BeNil(), "expected the reuse-path session.deleted event to persist")
		payload, ok := reused.EventData.GetApifrontendSessionDeletedPayload()
		Expect(ok).To(BeTrue())
		// Reason is an OptString the builder always sets (empty when the
		// Detail lacks the key), so the distinguishing assertion is the value.
		Expect(payload.Reason.Value).To(Equal("crd_reused_by_newer_session"),
			"BR-AUDIT-005/AU-3: without reason the stored reuse-path record is indistinguishable from an ordinary deletion; the reuse vocabulary the code's branches share")
	})

	It("UT-AF-2994-037 (normal-path guard): an ordinary deletion still persists without a reason", func() {
		k8s := newFakeClient(newScheme())
		store := &capturing2994AuditStore{}
		adapter := audit.NewStoreAdapter(store, logr.Discard())
		svc := session.NewCRDSessionService(adksession.InMemoryService(), k8s, newScheme(), "test-ns",
			session.WithAuditor(adapter),
		)
		dec := session.NewServiceDecorator(svc)

		// A plain session with its own CRD (no reuse race): the normal
		// deletion branch must keep its unchanged reason semantics — unset.
		resp, err := dec.Create(ctx, &adksession.CreateRequest{
			AppName: "kubernaut-apifrontend", UserID: "jane.doe", SessionID: "sess-037-normal",
		})
		Expect(err).NotTo(HaveOccurred())
		err = svc.Delete(ctx, &adksession.DeleteRequest{
			AppName: "kubernaut-apifrontend", UserID: "jane.doe", SessionID: resp.Session.ID(),
		})
		Expect(err).NotTo(HaveOccurred())

		for _, e := range store.stored {
			if payload, ok := e.EventData.GetApifrontendSessionDeletedPayload(); ok {
				// The builder always sets the Opt; unchanged semantics means
				// the normal path keeps an EMPTY reason value.
				Expect(payload.Reason.Value).To(BeEmpty(),
					"the normal deletion path's reason must stay empty — only the reuse branches carry one")
			}
		}
	})
})

// BR-AUDIT-005: session.phase_changed and
// session.completed must carry session_id = CRD name (DD owner decision #2)
// on EVERY emission path — success, confirmed-degraded and unresolved —
// or the trail cannot join across phase transitions (SOC2 CC7.2, FedRAMP
// AU-2/AU-3, ASVS v5.0.0 V16.2.1/V16.2.4). The task-keyed registration
// (crdIndex[TaskID] = is-<rr>) makes the two identities genuinely differ,
// so these cells discriminate the CRD-name semantics.
var _ = Describe("session.phase_changed/completed audit session_id identity (#2994)", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	// createActiveIS builds the task-CRD fixture: CreateInvestigationSession
	// registers is-<rr> under the A2A Task ID, the CRD is driven Active, and
	// UpdatePhase(TaskID, ...) resolves crdName = is-<rr> while sessionID
	// stays the Task ID — the identity split the cells assert against.
	createActiveIS := func(recorder *recordingEmitter, k8s client.Client, rrName, taskID string) *session.CRDSessionService {
		svc := session.NewCRDSessionService(adksession.InMemoryService(), k8s, newScheme(), "test-ns",
			session.WithAuditor(recorder),
			session.WithAPIReader(k8s),
		)
		_, err := svc.CreateInvestigationSession(ctx, session.CreateISConfig{
			RRNamespace: "test-ns", RRName: rrName, TaskID: taskID,
			Username: "alice@corp", JoinMode: v1alpha1.SessionJoinModeStart,
		})
		Expect(err).NotTo(HaveOccurred())
		var crd v1alpha1.InvestigationSession
		Expect(k8s.Get(ctx, types.NamespacedName{Name: "is-" + rrName, Namespace: "test-ns"}, &crd)).To(Succeed())
		crd.Status.Phase = v1alpha1.SessionPhaseActive
		Expect(k8s.Status().Update(ctx, &crd)).To(Succeed())
		return svc
	}

	findByType := func(recorder *recordingEmitter, t audit.EventType) *audit.Event {
		for _, e := range recorder.events() {
			if e.Type == t {
				return e
			}
		}
		return nil
	}

	It("UT-AF-2994-031: success-path phase_changed writes session_id = CRD name, not the Task ID", func() {
		k8s := newFakeClient(newScheme())
		recorder := &recordingEmitter{}
		svc := createActiveIS(recorder, k8s, "rr-031", "task-031")

		Expect(svc.UpdatePhase(ctx, "task-031", v1alpha1.SessionPhaseFailed, "terminal", "alice@corp")).To(Succeed())

		phaseChanged := findByType(recorder, audit.EventSessionPhaseChanged)
		Expect(phaseChanged).NotTo(BeNil(), "expected EventSessionPhaseChanged audit event")
		Expect(phaseChanged.Detail["session_id"]).To(Equal("is-rr-031"),
			"BR-AUDIT-005/CC7.2: session_id carries the CRD name everywhere (DD owner decision #2)")
		Expect(phaseChanged.Detail["session_id"]).NotTo(Equal("task-031"),
			"the Task-ID key would orphan the phase record from the created event's CRD-name trail")
	})

	It("UT-AF-2994-032: terminal transition emits session.completed with session_id = CRD name", func() {
		k8s := newFakeClient(newScheme())
		recorder := &recordingEmitter{}
		svc := createActiveIS(recorder, k8s, "rr-032", "task-032")

		Expect(svc.UpdatePhase(ctx, "task-032", v1alpha1.SessionPhaseFailed, "terminal", "alice@corp")).To(Succeed())

		completed := findByType(recorder, audit.EventSessionCompleted)
		Expect(completed).NotTo(BeNil(), "expected EventSessionCompleted audit event")
		Expect(completed.Detail["session_id"]).To(Equal("is-rr-032"),
			"BR-AUDIT-005/CC7.2: session_id carries the CRD name everywhere (DD owner decision #2)")
		Expect(completed.Detail["session_id"]).NotTo(Equal("task-032"),
			"the Task-ID key would orphan the completed record from the CRD-name trail")
		Expect(completed.Detail["terminal_phase"]).To(Equal(string(v1alpha1.SessionPhaseFailed)))
	})

	It("UT-AF-2994-033: unresolved degraded recovery emits phase_changed/completed with session_id = CRD name", func() {
		recorder := &recordingEmitter{}
		statusFailures := 0
		verifyGetFailures := 0
		k8sAmb := fake.NewClientBuilder().
			WithScheme(newScheme()).
			WithStatusSubresource(&v1alpha1.InvestigationSession{}).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if statusFailures > 0 {
						statusFailures--
						return errors.New("etcd request timeout")
					}
					return c.SubResource(subResourceName).Update(ctx, obj, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key types.NamespacedName, obj client.Object, opts ...client.GetOption) error {
					if statusFailures == 0 && verifyGetFailures > 0 {
						verifyGetFailures--
						return errors.New("transient apiserver read error")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
		svc := createActiveIS(recorder, k8sAmb, "rr-033", "task-033")

		// Arm the failure injections only now (setup is fully healthy).
		statusFailures = 1
		verifyGetFailures = 1

		err := svc.UpdatePhase(ctx, "task-033", v1alpha1.SessionPhaseFailed, "ambiguous attempt", "alice@corp")
		Expect(err).To(HaveOccurred(), "the write failure surfaces to the caller")

		phaseChanged := findByType(recorder, audit.EventSessionPhaseChanged)
		Expect(phaseChanged).NotTo(BeNil(), "expected EventSessionPhaseChanged audit event")
		Expect(phaseChanged.Detail["degraded"]).To(Equal("unresolved"),
			"the AU-12 trail distinguishes the unresolved outcome from a confirmed transition")
		Expect(phaseChanged.Detail["session_id"]).To(Equal("is-rr-033"),
			"BR-AUDIT-005/CC7.2: session_id carries the CRD name everywhere (DD owner decision #2)")
		Expect(phaseChanged.Detail["session_id"]).NotTo(Equal("task-033"),
			"the Task-ID key would orphan the unresolved phase record from the CRD-name trail")

		completed := findByType(recorder, audit.EventSessionCompleted)
		Expect(completed).NotTo(BeNil(), "expected EventSessionCompleted audit event from the unresolved terminal recovery")
		Expect(completed.Detail["session_id"]).To(Equal("is-rr-033"),
			"BR-AUDIT-005/CC7.2: session_id carries the CRD name everywhere (DD owner decision #2)")
	})

	It("UT-AF-2994-034: confirmed degraded recovery emits phase_changed/completed with session_id = CRD name", func() {
		recorder := &recordingEmitter{}
		labelUpdateFailures := 0
		k8sDeg := fake.NewClientBuilder().
			WithScheme(newScheme()).
			WithStatusSubresource(&v1alpha1.InvestigationSession{}).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if labelUpdateFailures > 0 {
						labelUpdateFailures--
						return errors.New("etcd request timeout")
					}
					return c.Update(ctx, obj, opts...)
				},
			}).Build()
		svc := createActiveIS(recorder, k8sDeg, "rr-034", "task-034")

		// Arm the label-write failure only now (setup is fully healthy):
		// the status write commits, the label update fails once with a
		// non-conflict error — the confirmed degraded recovery path.
		labelUpdateFailures = 1

		err := svc.UpdatePhase(ctx, "task-034", v1alpha1.SessionPhaseFailed, "label failure", "alice@corp")
		Expect(err).To(HaveOccurred(), "the label failure surfaces to the caller")

		phaseChanged := findByType(recorder, audit.EventSessionPhaseChanged)
		Expect(phaseChanged).NotTo(BeNil(), "expected EventSessionPhaseChanged audit event")
		Expect(phaseChanged.Detail["degraded"]).To(Equal("true"),
			"the AU-12 trail distinguishes the confirmed-commit recovery from a clean transition")
		Expect(phaseChanged.Detail["session_id"]).To(Equal("is-rr-034"),
			"BR-AUDIT-005/CC7.2: session_id carries the CRD name everywhere (DD owner decision #2)")
		Expect(phaseChanged.Detail["session_id"]).NotTo(Equal("task-034"),
			"the Task-ID key would orphan the degraded phase record from the CRD-name trail")

		completed := findByType(recorder, audit.EventSessionCompleted)
		Expect(completed).NotTo(BeNil(), "expected EventSessionCompleted audit event from the confirmed degraded recovery")
		Expect(completed.Detail["session_id"]).To(Equal("is-rr-034"),
			"BR-AUDIT-005/CC7.2: session_id carries the CRD name everywhere (DD owner decision #2)")
	})
})
