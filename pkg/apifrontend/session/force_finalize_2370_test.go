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
	"errors"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	adksession "google.golang.org/adk/v2/session"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

// #2370 CodeRabbit F4: ForceFinalizeSessionsByRR is the browser-safe cancel
// path's authoritative IS record — Cancelled must win over a racing
// reconciler-written Completed, across every sibling session for the RR.
var _ = Describe("ForceFinalizeSessionsByRR (#2370)", func() {
	var ctx context.Context

	newIndexedFakeClient := func(objs ...client.Object) client.Client {
		return fake.NewClientBuilder().
			WithScheme(newScheme()).
			WithObjects(objs...).
			WithStatusSubresource(&v1alpha1.InvestigationSession{}).
			WithIndex(&v1alpha1.InvestigationSession{}, session.FieldIndexRRName,
				func(obj client.Object) []string {
					is := obj.(*v1alpha1.InvestigationSession)
					if is.Spec.RemediationRequestRef.Name == "" {
						return nil
					}
					return []string{is.Spec.RemediationRequestRef.Name}
				}).
			Build()
	}

	isCRD := func(name, rrName string, phase v1alpha1.SessionPhase, completedAt *metav1.Time) *v1alpha1.InvestigationSession {
		return &v1alpha1.InvestigationSession{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-ns"},
			Spec: v1alpha1.InvestigationSessionSpec{
				RemediationRequestRef: v1alpha1.ObjectRef{Namespace: "test-ns", Name: rrName},
				UserIdentity:          v1alpha1.SessionUser{Username: "sre-alice"},
			},
			Status: v1alpha1.InvestigationSessionStatus{Phase: phase, CompletedAt: completedAt},
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("UT-AF-2370-018: overrides a racing Completed with Cancelled, preserving the original CompletedAt", func() {
		// metav1.Time serializes at second precision; truncate so the
		// round-trip through the fake client compares equal.
		originalCompletion := metav1.NewTime(metav1.Now().Truncate(time.Second))
		k8s := newIndexedFakeClient(isCRD("is-2370-raced", "rr-2370-force", v1alpha1.SessionPhaseCompleted, &originalCompletion))
		recorder := &recordingEmitter{}
		svc := session.NewCRDSessionService(adksession.InMemoryService(), k8s, newScheme(), "test-ns",
			session.WithAuditor(recorder))

		Expect(svc.ForceFinalizeSessionsByRR(ctx, "test-ns", "rr-2370-force", v1alpha1.SessionPhaseCancelled)).To(Succeed())

		var is v1alpha1.InvestigationSession
		Expect(k8s.Get(ctx, types.NamespacedName{Namespace: "test-ns", Name: "is-2370-raced"}, &is)).To(Succeed())
		Expect(is.Status.Phase).To(Equal(v1alpha1.SessionPhaseCancelled),
			"a successful user cancellation must record Cancelled even over a racing Completed write")
		Expect(is.Status.CompletedAt).NotTo(BeNil())
		Expect(is.Status.CompletedAt.Equal(&originalCompletion)).To(BeTrue(),
			"the original terminal timestamp is preserved")
		Expect(is.Status.Message).To(ContainSubstring("forced"))

		evts := recorder.events()
		Expect(evts).NotTo(BeEmpty(),
			"the bypassing write must still emit the phase-change audit (AU-2)")
		last := evts[len(evts)-1]
		Expect(last.Type).To(Equal(audit.EventSessionPhaseChanged))
		Expect(last.Detail["forced"]).To(Equal("true"))
		Expect(last.Detail["from_phase"]).To(Equal(string(v1alpha1.SessionPhaseCompleted)))
		Expect(last.Detail["to_phase"]).To(Equal(string(v1alpha1.SessionPhaseCancelled)))
	})

	It("UT-AF-2370-019: transitions every sibling session and no-ops on an exact match", func() {
		k8s := newIndexedFakeClient(
			isCRD("is-2370-sib-a", "rr-2370-siblings", v1alpha1.SessionPhaseActive, nil),
			isCRD("is-2370-sib-b", "rr-2370-siblings", v1alpha1.SessionPhaseCancelled, nil),
		)
		svc := session.NewCRDSessionService(adksession.InMemoryService(), k8s, newScheme(), "test-ns")

		Expect(svc.ForceFinalizeSessionsByRR(ctx, "test-ns", "rr-2370-siblings", v1alpha1.SessionPhaseCancelled)).To(Succeed())

		var a v1alpha1.InvestigationSession
		Expect(k8s.Get(ctx, types.NamespacedName{Namespace: "test-ns", Name: "is-2370-sib-a"}, &a)).To(Succeed())
		Expect(a.Status.Phase).To(Equal(v1alpha1.SessionPhaseCancelled), "the non-terminal sibling transitions")

		var b v1alpha1.InvestigationSession
		Expect(k8s.Get(ctx, types.NamespacedName{Namespace: "test-ns", Name: "is-2370-sib-b"}, &b)).To(Succeed())
		Expect(b.Status.Phase).To(Equal(v1alpha1.SessionPhaseCancelled), "already-Cancelled is a no-op, not an error")
	})

	It("UT-AF-2370-020: returns nil when no session exists for the RR", func() {
		k8s := newIndexedFakeClient()
		svc := session.NewCRDSessionService(adksession.InMemoryService(), k8s, newScheme(), "test-ns")

		Expect(svc.ForceFinalizeSessionsByRR(ctx, "test-ns", "rr-2370-none", v1alpha1.SessionPhaseCancelled)).To(Succeed())
	})

	It("UT-AF-2370-021: a racer writing the target phase mid-retry is a clean no-op (no audit, no gauge move)", func() {
		// #2370 impl-review round-1 findings 1-3 regression: the first
		// Status().Update conflicts AFTER a racer has already written
		// Cancelled; the retry's phase-equality early return must leave
		// changed=false — no phase-changed audit, no double gauge move,
		// no error.
		k8s := newIndexedFakeClient(isCRD("is-2370-race", "rr-2370-race", v1alpha1.SessionPhaseActive, nil))
		racing := &racingStatusClient{Client: k8s}
		recorder := &recordingEmitter{}
		svc := session.NewCRDSessionService(adksession.InMemoryService(), racing, newScheme(), "test-ns",
			session.WithAuditor(recorder))

		Expect(svc.ForceFinalizeSessionsByRR(ctx, "test-ns", "rr-2370-race", v1alpha1.SessionPhaseCancelled)).To(Succeed())

		var is v1alpha1.InvestigationSession
		Expect(k8s.Get(ctx, types.NamespacedName{Namespace: "test-ns", Name: "is-2370-race"}, &is)).To(Succeed())
		Expect(is.Status.Phase).To(Equal(v1alpha1.SessionPhaseCancelled))

		for _, evt := range recorder.events() {
			Expect(evt.Type).NotTo(Equal(audit.EventSessionPhaseChanged),
				"the racer's write is not ours to audit; a no-op must not double-count")
		}
	})
	// isCRDWithUID pins the UID so the replacement guard is exercisable
	// (the fake client does not synthesize UIDs for WithObjects).
	isCRDWithUID := func(name, rrName string, phase v1alpha1.SessionPhase, uid types.UID) *v1alpha1.InvestigationSession {
		is := isCRD(name, rrName, phase, nil)
		is.UID = uid
		return is
	}

	It("UT-AF-2370-024: a replaced IS (same name, new UID) is skipped, not force-cancelled (CodeRabbit round 2)", func() {
		// The List snapshot sees the OLD investigation; by the time the
		// closure re-reads by name, a new investigation for the same RR
		// holds the name. The replacement must be left untouched.
		k8s := newIndexedFakeClient(isCRDWithUID("is-2370-replaced", "rr-2370-repl", v1alpha1.SessionPhaseActive, "uid-old"))
		replacing := &replacingGetClient{Client: k8s, name: "is-2370-replaced", replacement: isCRDWithUID("is-2370-replaced", "rr-2370-repl", v1alpha1.SessionPhaseActive, "uid-new")}
		recorder := &recordingEmitter{}
		svc := session.NewCRDSessionService(adksession.InMemoryService(), replacing, newScheme(), "test-ns",
			session.WithAuditor(recorder))

		Expect(svc.ForceFinalizeSessionsByRR(ctx, "test-ns", "rr-2370-repl", v1alpha1.SessionPhaseCancelled)).To(Succeed())

		var is v1alpha1.InvestigationSession
		Expect(k8s.Get(ctx, types.NamespacedName{Namespace: "test-ns", Name: "is-2370-replaced"}, &is)).To(Succeed())
		Expect(is.Status.Phase).To(Equal(v1alpha1.SessionPhaseActive),
			"the replacement investigation belongs to a different investigation and must not be force-cancelled")
		for _, evt := range recorder.events() {
			Expect(evt.Type).NotTo(Equal(audit.EventSessionPhaseChanged))
		}
	})
})

// replacingGetClient returns a different-UID object for one name on Get,
// simulating delete+recreate between the List snapshot and the write.
type replacingGetClient struct {
	client.Client
	name        string
	replacement *v1alpha1.InvestigationSession
}

func (c *replacingGetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if objInfo, ok := obj.(*v1alpha1.InvestigationSession); ok && key.Name == c.name {
		*objInfo = *c.replacement
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// racingStatusClient simulates a concurrent writer: the first status
// subresource Update persists the RACER's target phase and then returns a
// conflict, so the caller's retry observes the phase already at the target.
type racingStatusClient struct {
	client.Client
	raced bool
}

func (c *racingStatusClient) Status() client.SubResourceWriter {
	return &racingStatusWriter{parent: c, inner: c.Client.Status()}
}

type racingStatusWriter struct {
	parent *racingStatusClient
	inner  client.SubResourceWriter
}

func (w *racingStatusWriter) Create(ctx context.Context, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
	return w.inner.Create(ctx, obj, subResource, opts...)
}

func (w *racingStatusWriter) Apply(ctx context.Context, obj runtime.ApplyConfiguration, applyOpts ...client.SubResourceApplyOption) error {
	return w.inner.Apply(ctx, obj, applyOpts...)
}

func (w *racingStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	return w.inner.Patch(ctx, obj, patch, opts...)
}

func (w *racingStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if !w.parent.raced {
		w.parent.raced = true
		racer, ok := obj.DeepCopyObject().(*v1alpha1.InvestigationSession)
		if !ok {
			return fmt.Errorf("unexpected object type %T", obj)
		}
		racer.Status.Phase = v1alpha1.SessionPhaseCancelled
		if err := w.inner.Update(ctx, racer, opts...); err != nil {
			return err
		}
		return apierrors.NewConflict(
			schema.GroupResource{Group: "kubernaut.ai", Resource: "investigationsessions"},
			racer.Name, errors.New("racer won"))
	}
	return w.inner.Update(ctx, obj, opts...)
}
