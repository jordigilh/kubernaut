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

package workflowexecution

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/go-logr/logr"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	weexecutor "github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
)

// UT-WE-2792-013 pins the stamp-failure fail-startup contract of the
// startup provenance pass (#2792, CodeRabbit): a WFE that should be stamped
// but cannot be is exactly the upgrade window the pass closes — skipping it
// would silently re-open the window. The hazard baseline (why an unstamped
// evidence-less WFE must never reach the reconcile lane) is UT-WE-2792-005.
// All variants run instantly: the injected sleepFn never sleeps.
var _ = Describe("Provenance stamp-failure contract (#2792)", func() {
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		schemeSR *runtime.Scheme
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		DeferCleanup(cancel)
		schemeSR = runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(schemeSR)).To(Succeed())
		Expect(workflowexecutionv1alpha1.AddToScheme(schemeSR)).To(Succeed())
	})

	newPassWFE := func(name string) *workflowexecutionv1alpha1.WorkflowExecution {
		return &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kubernaut-system"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web-" + name,
				ClusterID:      "prod-east",
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "tekton"},
				},
			},
		}
	}

	// passHarness builds an interceptor-instrumented client and the instant
	// sleep used by every variant.
	passHarness := func(wfe *workflowexecutionv1alpha1.WorkflowExecution, funcs interceptor.Funcs) (client.Client, func(context.Context, time.Duration) error) {
		c := fake.NewClientBuilder().WithScheme(schemeSR).
			WithObjects(wfe).
			WithStatusSubresource(wfe).
			WithInterceptorFuncs(funcs).
			Build()
		instantSleep := func(context.Context, time.Duration) error { return nil }
		return c, instantSleep
	}

	stampOf := func(c client.Client, name string) *metav1.Condition {
		wfe := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(context.Background(), types.NamespacedName{Namespace: "kubernaut-system", Name: name}, wfe)).To(Succeed())
		return meta.FindStatusCondition(wfe.Status.Conditions, weconditions.ConditionExecutionProvenanceUnknown)
	}

	conflictGR := schema.GroupResource{Group: "kubernaut.ai", Resource: "workflowexecutions"}

	It("variant 1: a persistent non-conflict status-write failure fails the pass (startup refused)", func() {
		wfe := newPassWFE("wfe-013-persistent")
		c, sleep := passHarness(wfe, interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				return fmt.Errorf("dial tcp: connection refused")
			},
		})
		err := stampProvenanceUnknown(ctx, c, wfe, "FleetDisabledAtStartup", sleep)
		Expect(err).To(HaveOccurred(),
			"the stamp could not be written: the pass must fail rather than silently re-open the upgrade window")
	})

	It("variant 2: perpetual Get conflicts without evidence exhaust the bounded retries and fail the pass", func() {
		wfe := newPassWFE("wfe-013-conflict")
		c, sleep := passHarness(wfe, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				return apierrors.NewConflict(conflictGR, key.Name, errors.New("optimistic lock"))
			},
		})
		err := stampProvenanceUnknown(ctx, c, wfe, "FleetDisabledAtStartup", sleep)
		Expect(err).To(HaveOccurred(),
			"3 outer x 6 inner attempts exhausted without evidence: fail the pass")
	})

	It("variant 3: NotFound on the re-get is success (the WFE was deleted concurrently)", func() {
		wfe := newPassWFE("wfe-013-notfound-get")
		c, sleep := passHarness(wfe, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				return apierrors.NewNotFound(conflictGR, key.Name)
			},
		})
		Expect(stampProvenanceUnknown(ctx, c, wfe, "FleetDisabledAtStartup", sleep)).To(Succeed())
	})

	It("variant 4: NotFound on the status Update is success too", func() {
		wfe := newPassWFE("wfe-013-notfound-update")
		c, sleep := passHarness(wfe, interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				return apierrors.NewNotFound(conflictGR, obj.GetName())
			},
		})
		Expect(stampProvenanceUnknown(ctx, c, wfe, "FleetDisabledAtStartup", sleep)).To(Succeed())
	})

	It("variant 5: a transient write failure recovers on the second whole-sequence attempt (Get re-run, stamp present)", func() {
		wfe := newPassWFE("wfe-013-transient-recover")
		var getCalls, updateCalls int32
		c, sleep := passHarness(wfe, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				atomic.AddInt32(&getCalls, 1)
				return c.Get(ctx, key, obj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if atomic.AddInt32(&updateCalls, 1) == 1 {
					return fmt.Errorf("dial tcp: connection refused")
				}
				return c.SubResource(subResourceName).Update(ctx, obj, opts...)
			},
		})
		Expect(stampProvenanceUnknown(ctx, c, wfe, "FleetDisabledAtStartup", sleep)).To(Succeed(),
			"the bounded transient retry absorbs the blip")
		Expect(atomic.LoadInt32(&getCalls)).To(BeNumerically(">=", 2),
			"each outer attempt re-runs the whole sequence: fresh Get + evidence re-check + stamp")
		Expect(stampOf(c, wfe.Name)).NotTo(BeNil(), "the stamp is present after recovery")
	})

	It("variant 6: evidence arriving during the outer retry is success with no stamp", func() {
		wfe := newPassWFE("wfe-013-evidence-arrives")
		var updateCalls int32
		c, sleep := passHarness(wfe, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				// After the first failed write, the (concurrently
				// dispatching old) controller records the evidence.
				if atomic.LoadInt32(&updateCalls) > 0 {
					fresh := obj.(*workflowexecutionv1alpha1.WorkflowExecution)
					meta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
						Type:   weconditions.ConditionExecutionCreationAttempted,
						Status: metav1.ConditionTrue,
					})
				}
				return nil
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if atomic.AddInt32(&updateCalls, 1) == 1 {
					return fmt.Errorf("dial tcp: connection refused")
				}
				return c.SubResource(subResourceName).Update(ctx, obj, opts...)
			},
		})
		Expect(stampProvenanceUnknown(ctx, c, wfe, "FleetDisabledAtStartup", sleep)).To(Succeed())
		Expect(stampOf(c, wfe.Name)).To(BeNil(),
			"evidence arrived: nothing to stamp")
	})

	It("variant 7: a cancelled ctx during the retry backoff returns promptly with the ctx error", func() {
		wfe := newPassWFE("wfe-013-ctx-cancel")
		cancelledCtx, cancelNow := context.WithCancel(context.Background())
		DeferCleanup(cancelNow)
		c, _ := passHarness(wfe, interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				cancelNow()
				return fmt.Errorf("dial tcp: connection refused")
			},
		})
		err := stampProvenanceUnknown(cancelledCtx, c, wfe, "FleetDisabledAtStartup", sleepWithContext)
		Expect(err).To(MatchError(context.Canceled),
			"the ctx-aware sleep surfaces the shutdown instead of blocking it")
	})
})

// UT-WE-2792-016 pins the pass's per-request deadline and stamp-identity
// contracts (#2796, CodeRabbit): a request the API server accepts but never
// answers must fail the pass as a refusal (never as shutdown, which would
// leave the elected re-pass gate closed with no error), and a stamp decided
// for a listed WFE must never land on a recreated same-name object.
var _ = Describe("Provenance pass request deadlines and stamp identity (#2796)", func() {
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		schemeSR *runtime.Scheme
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		DeferCleanup(cancel)
		schemeSR = runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(schemeSR)).To(Succeed())
		Expect(workflowexecutionv1alpha1.AddToScheme(schemeSR)).To(Succeed())
	})

	It("UT-WE-2792-016a: the deadline sentinel is not ctx-classified", func() {
		sentinel := &PassRequestDeadlineError{Op: "list WorkflowExecutions"}
		Expect(errors.Is(sentinel, context.DeadlineExceeded)).To(BeFalse(),
			"main and the elected re-pass classify ctx errors as shutdown; a request deadline must be a refusal")
		Expect(errors.Is(sentinel, context.Canceled)).To(BeFalse())
	})

	It("UT-WE-2792-016b: a request exceeding its deadline becomes the sentinel while the parent ctx is alive", func() {
		err := callWithPassDeadline(ctx, 5*time.Millisecond, "probe backend", func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
		var sentinel *PassRequestDeadlineError
		Expect(errors.As(err, &sentinel)).To(BeTrue(),
			"the child deadline must be translated, not passed through as ctx-class")
		Expect(sentinel.Op).To(Equal("probe backend"))
	})

	It("UT-WE-2792-016c: a parent shutdown propagates the raw ctx error, not the sentinel", func() {
		shutdownCtx, cancelNow := context.WithCancel(context.Background())
		cancelNow()
		err := callWithPassDeadline(shutdownCtx, time.Hour, "list WorkflowExecutions", func(ctx context.Context) error {
			return ctx.Err()
		})
		Expect(errors.Is(err, context.Canceled)).To(BeTrue(),
			"shutdown keeps the ctx-class error so callers classify it as shutdown-interrupted")
		var sentinel *PassRequestDeadlineError
		Expect(errors.As(err, &sentinel)).To(BeFalse())
	})

	It("UT-WE-2792-016d: a fired request deadline returns promptly instead of burning the stamp retry budget", func() {
		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "wfe-016-deadline", Namespace: "kubernaut-system"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web",
				ClusterID:      "prod-east",
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "tekton"},
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(schemeSR).
			WithObjects(wfe).
			WithStatusSubresource(wfe).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					return &PassRequestDeadlineError{Op: "stamp " + obj.GetName()}
				},
			}).
			Build()
		sleepCalls := 0
		countingSleep := func(context.Context, time.Duration) error { sleepCalls++; return nil }
		err := stampProvenanceUnknown(ctx, c, wfe, "FleetDisabledAtStartup", countingSleep)
		var sentinel *PassRequestDeadlineError
		Expect(errors.As(err, &sentinel)).To(BeTrue(),
			"the deadline error fails the pass (and startup)")
		Expect(sleepCalls).To(Equal(0),
			"the deadline must return promptly, not retry the whole sequence")
	})

	It("UT-WE-2792-016e: a recreated same-name WFE does not receive the old object's stamp", func() {
		// The pass's List saw UID "uid-listed"; by the time the stamp's
		// fresh Get runs, the name maps to a recreated object.
		listed := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "wfe-016-recreated", Namespace: "kubernaut-system", UID: "uid-listed"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web",
				ClusterID:      "prod-east",
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "tekton"},
				},
			},
		}
		recreated := listed.DeepCopy()
		recreated.UID = "uid-recreated"
		c := fake.NewClientBuilder().WithScheme(schemeSR).
			WithObjects(recreated).
			WithStatusSubresource(recreated).
			Build()
		instantSleep := func(context.Context, time.Duration) error { return nil }
		Expect(stampProvenanceUnknown(ctx, c, listed, "FleetDisabledAtStartup", instantSleep)).To(Succeed(),
			"a recreated object is not an error: its own lifecycle produces its evidence")
		fresh := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: "kubernaut-system", Name: "wfe-016-recreated"}, fresh)).To(Succeed())
		Expect(meta.FindStatusCondition(fresh.Status.Conditions, weconditions.ConditionExecutionProvenanceUnknown)).To(BeNil(),
			"the stamp decision belonged to the deleted object")
	})

	It("UT-WE-2792-016f: the elected re-pass treats the deadline sentinel as a failure, not shutdown", func() {
		elected := make(chan struct{})
		close(elected)
		var failed error
		var completed bool
		RunElectedProvenanceRepass(
			ctx,
			elected,
			func(context.Context) error { return &PassRequestDeadlineError{Op: "list WorkflowExecutions"} },
			func() { completed = true },
			func(err error) { failed = err },
			logr.Discard(),
		)
		Expect(failed).To(HaveOccurred(),
			"the re-pass must stop the manager: a silent return would leave the pending-lane gate closed forever")
		var sentinel *PassRequestDeadlineError
		Expect(errors.As(failed, &sentinel)).To(BeTrue())
		Expect(completed).To(BeFalse())
	})
})

// UT-WE-2792-018 pins the probe-path deadline and conservative-stamp contract
// of the startup provenance pass (#2796, CodeRabbit 7A1GB0): a client-
// acquisition or backend-probe request deadline FAILS the pass (a stamp after
// an unanswered request would let the pass succeed without proving the
// backend absent), while non-deadline probe errors keep the conservative
// ProbeFailedAtStartup stamp. Every variant runs instantly: the fakes return
// DeadlineExceeded-wrapping errors, which callWithPassDeadline translates to
// the sentinel without waiting out the 30s bound.
var _ = Describe("Provenance pass probe deadlines and conservative stamps (#2796)", func() {
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		schemeSR *runtime.Scheme
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		DeferCleanup(cancel)
		schemeSR = runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(schemeSR)).To(Succeed())
		Expect(workflowexecutionv1alpha1.AddToScheme(schemeSR)).To(Succeed())
	})

	newProbeWFE := func(name string) *workflowexecutionv1alpha1.WorkflowExecution {
		return &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kubernaut-system"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web-" + name,
				ClusterID:      "prod-east",
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "tekton"},
				},
			},
		}
	}

	// stubProbeExecutorClient is an ExecutorClient whose Get returns the
	// configured error (the pass only ever Get:s through it).
	stubProbeExecutorClient := func(getErr error) weexecutor.ExecutorClient {
		return &stubExecutorClient{getErr: getErr}
	}

	classify := func(factory weexecutor.ClientFactory, wfe *workflowexecutionv1alpha1.WorkflowExecution) (provenanceOutcome, string, error) {
		return provenanceOutcomeForWFE(ctx, nil, factory, "kubernaut-execution", wfe, logr.Discard())
	}

	It("UT-WE-2792-018a [#2792, BR-FLEET-054, AC-4]: a client-acquisition request deadline fails the classification, never a stamp", func() {
		factory := &stubPassClientFactory{clientForErr: fmt.Errorf("gateway discovery hung: %w", context.DeadlineExceeded)}
		outcome, _, err := classify(factory, newProbeWFE("wfe-018a"))
		Expect(err).To(HaveOccurred(),
			"fleet-mode ClientFor performs gateway discovery (ListTools): an unanswered request must fail the pass, not stamp conservatively")
		var sentinel *PassRequestDeadlineError
		Expect(errors.As(err, &sentinel)).To(BeTrue())
		Expect(sentinel.Op).To(ContainSubstring("acquire probe client"),
			"the error must be attributed to client acquisition")
		Expect(outcome).To(Equal(provenanceSkip))
	})

	It("UT-WE-2792-018b [#2792, BR-FLEET-054, AC-4]: a backend-probe request deadline fails the classification, never a stamp", func() {
		factory := &stubPassClientFactory{client: stubProbeExecutorClient(fmt.Errorf("probe hung: %w", context.DeadlineExceeded))}
		outcome, _, err := classify(factory, newProbeWFE("wfe-018b"))
		Expect(err).To(HaveOccurred(),
			"a probe the API server accepted but never answered must fail the pass: a successful stamp would let the pass succeed without proving the backend absent")
		var sentinel *PassRequestDeadlineError
		Expect(errors.As(err, &sentinel)).To(BeTrue())
		Expect(sentinel.Op).To(ContainSubstring("probe backend"),
			"the error must be attributed to the backend probe")
		Expect(outcome).To(Equal(provenanceSkip))
	})

	It("UT-WE-2792-018c [#2792, BR-FLEET-054, AC-4]: a non-deadline probe error keeps the conservative ProbeFailedAtStartup stamp", func() {
		factory := &stubPassClientFactory{client: stubProbeExecutorClient(errors.New("connection reset by peer"))}
		outcome, reason, err := classify(factory, newProbeWFE("wfe-018c"))
		Expect(err).NotTo(HaveOccurred(),
			"a transient probe error is not a pass failure: the conservative stamp converts terminal-marking into a bounded requeue")
		Expect(outcome).To(Equal(provenanceStamp))
		Expect(reason).To(Equal("ProbeFailedAtStartup"))
	})

	It("UT-WE-2792-018d [#2792, BR-FLEET-054, AC-4]: a non-deadline client-acquisition error keeps the conservative ProbeFailedAtStartup stamp", func() {
		factory := &stubPassClientFactory{clientForErr: errors.New("gateway session expired")}
		outcome, reason, err := classify(factory, newProbeWFE("wfe-018d"))
		Expect(err).NotTo(HaveOccurred(),
			"a transient gateway/session error is not a pass failure: the conservative stamp resolves once the gateway returns")
		Expect(outcome).To(Equal(provenanceStamp))
		Expect(reason).To(Equal("ProbeFailedAtStartup"))
	})
})

// stubPassClientFactory is a ClientFactory whose ClientFor returns the
// configured client or error (UT-WE-2792-018 test seam).
type stubPassClientFactory struct {
	client       weexecutor.ExecutorClient
	clientForErr error
}

func (f *stubPassClientFactory) ClientFor(_ context.Context, _ string) (weexecutor.ExecutorClient, error) {
	if f.clientForErr != nil {
		return nil, f.clientForErr
	}
	return f.client, nil
}

// stubExecutorClient is an ExecutorClient returning a configured error from
// every call (UT-WE-2792-018 test seam; the pass only Get:s through it).
type stubExecutorClient struct {
	getErr error
}

func (c *stubExecutorClient) Get(_ context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return c.getErr
}

func (c *stubExecutorClient) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return c.getErr
}

func (c *stubExecutorClient) Create(_ context.Context, _ client.Object, _ ...client.CreateOption) error {
	return c.getErr
}

func (c *stubExecutorClient) Delete(_ context.Context, _ client.Object, _ ...client.DeleteOption) error {
	return c.getErr
}
