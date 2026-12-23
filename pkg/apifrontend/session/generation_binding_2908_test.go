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

package session_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	adksession "google.golang.org/adk/v2/session"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

// IT-AF-2903-OWNER-021/022: CRD-generation binding hardening (CodeRabbit
// 5037493492 stale-observation guard, 5037493481 universal generation
// binding). The fake client does not assign UIDs on create; the probes
// seed the registry with the UID the lock-fresh force-claim record would
// capture against a real API server (SeedGenerationUIDForTest, documented
// per assertion).
var _ = Describe("IT-AF-2903-OWNER: CRD generation binding (CodeRabbit 5037493492/5037493481)", func() {
	var (
		svc *session.CRDSessionService
		dec *session.ServiceDecorator
		ctx context.Context
		k8s client.Client
	)

	BeforeEach(func() {
		scheme := newScheme()
		k8s = newFakeClient(scheme)
		svc = session.NewCRDSessionService(adksession.InMemoryService(), k8s, scheme, "test-ns",
			session.WithAPIReader(k8s))
		dec = session.NewServiceDecorator(svc)
		ctx = context.Background()
	})

	// seedGenerationUID stands in for the API-server-assigned UID the
	// lock-fresh force-claim record captures in production: pin the
	// object's generation AND record it in the registry exactly as the
	// locked path does (the fake client leaves UID empty on create).
	seedGenerationUID := func(crdName, uid string) {
		var crd v1alpha1.InvestigationSession
		Expect(k8s.Get(ctx, types.NamespacedName{Name: crdName, Namespace: "test-ns"}, &crd)).To(Succeed())
		crd.UID = types.UID(uid)
		Expect(k8s.Update(ctx, &crd)).To(Succeed())
		svc.SeedGenerationUIDForTest(crdName, types.UID(uid))
	}

	It("IT-AF-2903-OWNER-021a: records the UID when no generation record exists (guarded path fills the gap)", func() {
		// No lock-fresh record exists (e.g. a generation registered by an
		// idempotent join before any force path ran): the guarded
		// observation is the only source, so it is recorded.
		svc.RegisterTaskCRDLinkClaimForTest("is-stale", "task-first", false, "gen-first")
		Expect(string(svc.GenerationUIDForTest("is-stale"))).To(Equal("gen-first"),
			"an UNSET entry accepts the first guarded record")
	})

	It("IT-AF-2903-OWNER-021b: preserves an existing lock-fresh record against a stale guarded observation (5037493492)", func() {
		// The guarded idempotent path reads the UID BEFORE taking the
		// per-CRD lock (reconcileExistingIS runs outside it); a caller
		// paused across a generation replacement must not overwrite the
		// replacement's lock-fresh record with the OLD generation's UID.
		svc.SeedGenerationUIDForTest("is-stale", "gen-newer")

		// A stale guarded registration carrying the OLD generation's UID.
		svc.RegisterTaskCRDLinkClaimForTest("is-stale", "task-stale", false, "gen-older")

		Expect(string(svc.GenerationUIDForTest("is-stale"))).To(Equal("gen-newer"),
			"a stale guarded observation cannot overwrite the lock-fresh generation record")

		// The force path (create+claim under the lock) always refreshes.
		svc.RegisterTaskCRDLinkClaimForTest("is-stale", "task-replacement", true, "gen-newest")
		Expect(string(svc.GenerationUIDForTest("is-stale"))).To(Equal("gen-newest"),
			"the force path records its lock-fresh UID unconditionally")
	})

	It("IT-AF-2903-OWNER-022: ends a claiming session's replay when its bound CRD generation is replaced (5037493481)", func() {
		// Production early-CRD flow: the task CRD exists BEFORE the ADK
		// session, which claim-links to it.
		_, err := svc.CreateInvestigationSession(ctx, session.CreateISConfig{
			RRNamespace: "test-ns", RRName: "rr-022", TaskID: "task-022",
			Username: "alice@corp", Groups: []string{"sre"}, JoinMode: v1alpha1.SessionJoinModeStart,
		})
		Expect(err).NotTo(HaveOccurred())
		seedGenerationUID("is-rr-022", "gen-022-a")
		var early v1alpha1.InvestigationSession
		Expect(k8s.Get(ctx, types.NamespacedName{Name: "is-rr-022", Namespace: "test-ns"}, &early)).To(Succeed())
		early.Status.Phase = v1alpha1.SessionPhaseActive
		Expect(k8s.Status().Update(ctx, &early)).To(Succeed())

		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}})
		createCtx = session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-022"})
		_, err = dec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-022a"})
		Expect(err).NotTo(HaveOccurred())

		// The claiming session's generation binding records the live
		// generation (5037493481: EVERY materialized session is bound).
		bindName, bindUID, bound := svc.RetentionLinkForTest("sess-022a")
		Expect(bound).To(BeTrue(), "the claim-linked session carries a generation binding")
		Expect(bindName).To(Equal("is-rr-022"))
		Expect(string(bindUID)).To(Equal("gen-022-a"))

		// Readable while its generation lives.
		_, err = svc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-022a", UserID: "alice@corp"})
		Expect(err).NotTo(HaveOccurred())

		// The generation goes terminal and is REPLACED under a new task
		// (reconcile deletes terminal → fresh create → FORCE claim, all
		// under the per-CRD lock; the lock-fresh UID record follows).
		Expect(svc.UpdatePhase(ctx, "task-022", v1alpha1.SessionPhaseFailed, "terminal", "alice@corp")).To(Succeed())
		_, err = svc.CreateInvestigationSession(ctx, session.CreateISConfig{
			RRNamespace: "test-ns", RRName: "rr-022", TaskID: "task-022-gen2",
			Username: "alice@corp", Groups: []string{"sre"}, JoinMode: v1alpha1.SessionJoinModeStart,
		})
		Expect(err).NotTo(HaveOccurred())
		seedGenerationUID("is-rr-022", "gen-022-b")

		// The OLD claiming session fails closed against the replacement:
		// its bound generation (gen-022-a) is gone even though the name
		// still exists (5037493481's exact scenario).
		_, err = svc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-022a", UserID: "alice@corp"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not found"),
			"a replacement CRD reusing the name ends the old claiming session's replay (generation binding)")

		// The NEW generation's own session reads fine through the same name.
		gen2Ctx := session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-022-gen2"})
		_, err = dec.Create(gen2Ctx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-022b"})
		Expect(err).NotTo(HaveOccurred())
		_, err = svc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-022b", UserID: "alice@corp"})
		Expect(err).NotTo(HaveOccurred(),
			"the replacement generation's own session binds the live generation and reads")
	})
})
