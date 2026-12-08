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
	"time"

	"github.com/go-logr/logr"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/fleet"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	weexecutor "github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
)

// RunStartupProvenancePass closes the #2792 upgrade window (DD-AF-022): a
// WorkflowExecution created by an older controller carries neither an
// ExecutionRef nor the ConditionExecutionCreationAttempted evidence, so a
// fleet-disabled reconcile after the upgrade could terminal-mark a WFE whose
// backend is still running and let finalization skip backend cleanup. The
// pass runs once per replica BEFORE the manager starts and, for every
// Pending WFE in the controller namespace without evidence, probes the
// execution resource:
//
//   - NotFound → proven backend-less: no stamp, normal behavior.
//   - found, fleet disabled (fleet.ErrFleetDisabled), or a transient
//     gateway/session error → stamp ConditionExecutionProvenanceUnknown
//     (backend-may-exist: the WFE is never terminal-marked on the
//     fleet-disabled class, and finalization keeps both safeguards).
//   - a probe or client-acquisition request deadline (*PassRequestDeadlineError)
//     → fails the pass (and startup): a stamp after an unanswered request
//     would let the pass succeed without proving the backend absent
//     (#2796, CodeRabbit 7A1GB0).
//   - per-WFE resource-name resolution errors (e.g. legacy Job WFEs without
//     a RemediationRequestRef UID) → skip and log: the reconcile lane
//     surfaces the same error per WFE and must not brick startup.
//
// hubClient MUST be an uncached direct client (client.New over the manager
// config): the manager's cached client reads empty informer stores before
// mgr.Start, silently answering NotFound for existing hub backends. The
// clientFactory serves remote identities only. Stamp failures FAIL the pass
// (and startup): a WFE that should be stamped but cannot be is exactly the
// upgrade window this pass closes, and skipping it would silently re-open
// it (CodeRabbit). The stamp path is bounded and conservative: NotFound on
// either side of the write (the WFE was deleted concurrently) is success;
// a blind-with-bound transient retry (3 whole-sequence attempts: fresh Get,
// evidence re-check, stamp) absorbs apiserver/webhook blips — including the
// authwebhook mutating webhook (failurePolicy: Fail on status UPDATEs)
// being unreachable during cold start, whose residual crash-loop is
// fail-closed visibility, as is a List-time apiserver blip; clearly
// permanent classes (Invalid/Forbidden) fail fast; conflict exhaustion
// retries with backoff, bounded at 3×6 attempts. Every sleep is
// ctx-aware (SIGTERM returns promptly; main distinguishes the ctx error
// from a genuine refusal). The optional sleepFn argument is a test
// injection point (instant tests); omitted or nil selects the ctx-aware
// default. The pass is idempotent across replicas. Post-stamp
// reconciliation is triggered by the execution-resource watches'
// initial-sync Create events and the RemediationRequest watch —
// status-only writes are filtered by the generation predicate by design.
// sleepFn resolves to the ctx-aware production default when omitted.
//
//nolint:revive // argument-limit: the variadic sleepFn is a test-injection seam (#2792); folding it into an options struct would change every production and IT call site for no functional gain.
func RunStartupProvenancePass(
	ctx context.Context,
	cfg *rest.Config,
	hubClient client.Client,
	clientFactory weexecutor.ClientFactory,
	executionNamespace string,
	controllerNS string,
	logger logr.Logger,
	sleepFn ...func(ctx context.Context, d time.Duration) error,
) error {
	sleep := resolvePassSleep(sleepFn...)
	// A direct (non-cached) client for the pass's own reads/writes:
	// mgr.GetClient()/StatusManager deadlock or misanswer before informer
	// sync (#2792 plan review, blocker).
	runtimeScheme := runtime.NewScheme()
	if err := workflowexecutionv1alpha1.AddToScheme(runtimeScheme); err != nil {
		return fmt.Errorf("startup provenance pass scheme: %w", err)
	}
	if err := clientgoscheme.AddToScheme(runtimeScheme); err != nil {
		return fmt.Errorf("startup provenance pass core scheme: %w", err)
	}
	directClient, err := client.New(cfg, client.Options{Scheme: runtimeScheme})
	if err != nil {
		return fmt.Errorf("startup provenance pass client: %w", err)
	}
	pass := startupProvenancePass{
		hubClient:          hubClient,
		clientFactory:      clientFactory,
		directClient:       directClient,
		executionNamespace: executionNamespace,
		sleep:              sleep,
		logger:             logger,
	}

	// Unfiltered paginated List scoped to the controller namespace (matching
	// the namespace-restricted WFE watch), filtered client-side: CRDs do not
	// support a status.phase field selector.
	list := &workflowexecutionv1alpha1.WorkflowExecutionList{}
	continueToken := ""
	stamped, skipped := 0, 0
	for {
		opts := []client.ListOption{client.InNamespace(controllerNS), client.Limit(500)}
		if continueToken != "" {
			opts = append(opts, client.Continue(continueToken))
		}
		if err := callWithPassDeadline(ctx, provenancePassRequestTimeout, "list WorkflowExecutions", func(ctx context.Context) error {
			return directClient.List(ctx, list, opts...)
		}); err != nil {
			return fmt.Errorf("startup provenance pass list: %w", err)
		}
		for i := range list.Items {
			stampedDelta, skippedDelta, wfeErr := pass.processListedWFE(ctx, &list.Items[i])
			if wfeErr != nil {
				return wfeErr
			}
			stamped += stampedDelta
			skipped += skippedDelta
		}
		continueToken = list.Continue
		if continueToken == "" {
			break
		}
	}
	logger.Info("Startup provenance pass complete (#2792)",
		"stamped", stamped, "skipped", skipped, "namespace", controllerNS)
	return nil
}

// startupProvenancePass carries the pass's per-replica dependencies so the
// per-WFE step stays within the cognitive-complexity and argument-count
// bounds (#2796).
type startupProvenancePass struct {
	hubClient          client.Client
	clientFactory      weexecutor.ClientFactory
	directClient       client.Client
	executionNamespace string
	sleep              func(ctx context.Context, d time.Duration) error
	logger             logr.Logger
}

// processListedWFE runs the pass's per-WFE step: classify the WFE, then
// stamp it when the classification demands. It reports 1/0 deltas for the
// pass's stamped and skipped counters; a returned error fails the pass
// (probe/client-acquisition deadline or stamp failure).
func (p *startupProvenancePass) processListedWFE(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
) (stampedDelta, skippedDelta int, err error) {
	outcome, reason, outcomeErr := provenanceOutcomeForWFE(ctx, p.hubClient, p.clientFactory, p.executionNamespace, wfe, p.logger)
	if outcomeErr != nil {
		// A probe or client-acquisition request deadline: fail the
		// pass (and startup) — main and the elected re-pass classify
		// the sentinel as a refusal, never as shutdown (#2796,
		// CodeRabbit 7A1GB0).
		return 0, 0, fmt.Errorf("startup provenance pass probe %s/%s: %w", wfe.Namespace, wfe.Name, outcomeErr)
	}
	switch outcome {
	case provenanceSkip:
		return 0, 1, nil
	case provenanceNoStamp:
		// Backend-less: nothing to do.
		return 0, 0, nil
	default:
		// #2792 (CodeRabbit): a WFE that should be stamped but
		// cannot be is exactly the upgrade window this pass closes —
		// skipping it would silently re-open the window (the WFE
		// could later be terminal-marked and its cleanup skipped).
		// Fail the pass (and startup) instead; the UT-WE-2792-005
		// hazard baseline documents why.
		if stampErr := stampProvenanceUnknown(ctx, p.directClient, wfe, reason, p.sleep); stampErr != nil {
			return 0, 0, fmt.Errorf("startup provenance pass stamp %s/%s: %w", wfe.Namespace, wfe.Name, stampErr)
		}
		return 1, 0, nil
	}
}

type provenanceOutcome int

const (
	provenanceNoStamp provenanceOutcome = iota
	provenanceSkip
	provenanceStamp
)

// provenancePassRequestTimeout bounds each individual API request the pass
// issues (List pages, client acquisition — fleet-mode ClientFor performs
// gateway discovery — backend probes, stamp reads and writes). Without it, a
// request the API server or gateway accepts but never answers blocks the
// pass until shutdown — before the manager starts, with no health checks
// registered (CodeRabbit #2796).
const provenancePassRequestTimeout = 30 * time.Second

// PassRequestDeadlineError reports that a single pass request exceeded its
// per-request deadline while the pass's parent context was still alive.
// Its chain deliberately does NOT wrap context.DeadlineExceeded: main and
// the elected re-pass classify ctx-class errors as shutdown-interrupted,
// and a request deadline must be a startup refusal / re-pass failure
// instead — a misclassified one would leave the pending-lane gate closed
// with the manager running as leader and no error recorded (a silent
// liveness hole, #2796 plan review).
type PassRequestDeadlineError struct {
	Op string
}

func (e *PassRequestDeadlineError) Error() string {
	return fmt.Sprintf("startup provenance pass request deadline exceeded: %s (bound %s)", e.Op, provenancePassRequestTimeout)
}

// callWithPassDeadline runs one pass request under a per-request timeout,
// translating a child deadline that fired while the parent context is alive
// into a *PassRequestDeadlineError. A parent shutdown propagates the raw
// error so callers keep classifying it as shutdown-interrupted.
func callWithPassDeadline(ctx context.Context, timeout time.Duration, op string, call func(ctx context.Context) error) error {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := call(reqCtx)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		// Parent shutdown arrived: keep the ctx-class error.
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		// Only a genuine deadline error is translated; a different error
		// that coincided with child-ctx expiry surfaces with its true cause.
		return &PassRequestDeadlineError{Op: op}
	}
	return err
}

// acquireProbeClient resolves the client to probe one WFE's backend with:
// hub identities probe through the uncached hubClient; remote identities
// through the ClientFactory — itself under the pass's per-request deadline,
// because fleet-mode ClientFor performs gateway discovery (ListTools) that a
// nonresponsive gateway can block indefinitely (#2796, CodeRabbit 7A1GB0).
// Returns (nil, outcome, reason, nil) when the classification is already
// decided (fleet-disabled or transient stamp), and a non-nil error only for
// a request deadline, which fails the pass.
func acquireProbeClient(
	ctx context.Context,
	hubClient client.Client,
	clientFactory weexecutor.ClientFactory,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	logger logr.Logger,
) (weexecutor.ExecutorClient, provenanceOutcome, string, error) {
	if wfe.Spec.ClusterID == "" {
		return hubClient, provenanceNoStamp, "", nil
	}
	var factoryClient weexecutor.ExecutorClient
	clientErr := callWithPassDeadline(ctx, provenancePassRequestTimeout, "acquire probe client for "+wfe.Spec.ClusterID, func(ctx context.Context) error {
		var err error
		factoryClient, err = clientFactory.ClientFor(ctx, wfe.Spec.ClusterID)
		return err
	})
	if clientErr != nil {
		var deadlineErr *PassRequestDeadlineError
		if errors.As(clientErr, &deadlineErr) {
			// Client acquisition is itself a pass request: its deadline
			// fails the pass (and startup), never a conservative stamp —
			// a successful stamp after an unanswered request would let
			// the pass succeed without proving the backend absent
			// (#2796, CodeRabbit 7A1GB0).
			return nil, provenanceSkip, "", clientErr
		}
		if errors.Is(clientErr, fleet.ErrFleetDisabled) {
			return nil, provenanceStamp, "FleetDisabledAtStartup", nil
		}
		// Transient gateway/session error: stamping is conservative (it
		// only converts terminal-marking into a bounded requeue and
		// resolves correctly once the gateway returns), but the error
		// itself must be observable.
		logger.Error(clientErr, "Startup provenance pass: transient probe failure; stamping conservatively",
			"wfe", wfe.Name, "namespace", wfe.Namespace, "clusterID", wfe.Spec.ClusterID)
		return nil, provenanceStamp, "ProbeFailedAtStartup", nil
	}
	return factoryClient, provenanceNoStamp, "", nil
}

// provenanceOutcomeForWFE classifies one WFE for the pass. It performs no
// writes; the caller owns idempotent stamping. The returned reason names the
// probe outcome in the stamped condition. Hub identities probe through the
// uncached hubClient (the cached manager client reads empty informer stores
// pre-Start); remote identities probe through the ClientFactory. A returned
// error (a probe or client-acquisition request deadline) FAILS the pass:
// degrading it to a conservative stamp could let the pass succeed while a
// request the gateway/API server accepted went unanswered (#2796, CodeRabbit
// 7A1GB0); non-deadline probe errors keep the conservative stamp.
func provenanceOutcomeForWFE(
	ctx context.Context,
	hubClient client.Client,
	clientFactory weexecutor.ClientFactory,
	executionNamespace string,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	logger logr.Logger,
) (provenanceOutcome, string, error) {
	// The reconcile lane treats an empty phase as Pending (a freshly created
	// WFE carries no status); the pass must share that view or it would skip
	// exactly the WFEs it exists to protect.
	if wfe.Status.Phase != "" && wfe.Status.Phase != workflowexecutionv1alpha1.PhasePending {
		return provenanceSkip, "", nil
	}
	if wfe.Status.ExecutionRef != nil ||
		meta.FindStatusCondition(wfe.Status.Conditions, weconditions.ConditionExecutionCreationAttempted) != nil ||
		meta.FindStatusCondition(wfe.Status.Conditions, weconditions.ConditionExecutionProvenanceUnknown) != nil {
		return provenanceSkip, "", nil
	}
	// Ansible has no K8s resource to probe: ExecutionRef is its only
	// idempotency signal, already covered by the evidence check above. The
	// AWX-launched-but-ref-write-failed window is recorded as accepted risk
	// in DD-AF-022.
	if wfe.Spec.WorkflowRef.ExecutionEngine == executionEngineAnsible {
		return provenanceSkip, "", nil
	}
	resourceName, resolveErr := resolveExecutionResourceNameForPass(wfe)
	if resolveErr != nil {
		// Per-WFE defect (e.g. legacy Job WFE without RemediationRequestRef
		// UID): the reconcile lane surfaces the same error per WFE; never
		// brick startup over one malformed WFE.
		logger.Info("Startup provenance pass: skipping WFE whose execution resource name cannot be resolved",
			"wfe", wfe.Name, "namespace", wfe.Namespace, "reason", resolveErr.Error())
		return provenanceSkip, "", nil
	}
	probeClient, clientOutcome, clientReason, clientErr := acquireProbeClient(ctx, hubClient, clientFactory, wfe, logger)
	if clientErr != nil {
		// A client-acquisition request deadline: fail the pass (and
		// startup) rather than stamping conservatively (#2796, CodeRabbit
		// 7A1GB0).
		return provenanceSkip, "", clientErr
	}
	if clientOutcome == provenanceStamp {
		return clientOutcome, clientReason, nil
	}
	var probe client.Object
	switch wfe.Spec.WorkflowRef.ExecutionEngine {
	case workflowexecutionv1alpha1.ExecutionEngineTekton:
		pr := &tektonv1.PipelineRun{}
		pr.SetGroupVersionKind(tektonv1.SchemeGroupVersion.WithKind("PipelineRun"))
		probe = pr
	case executionEngineJob:
		job := &batchv1.Job{}
		job.SetGroupVersionKind(batchv1.SchemeGroupVersion.WithKind("Job"))
		probe = job
	default:
		return provenanceSkip, "", nil
	}
	getErr := callWithPassDeadline(ctx, provenancePassRequestTimeout, "probe backend "+resourceName, func(ctx context.Context) error {
		return probeClient.Get(ctx, client.ObjectKey{Name: resourceName, Namespace: executionNamespace}, probe)
	})
	if getErr != nil {
		if apierrors.IsNotFound(getErr) {
			return provenanceNoStamp, "", nil
		}
		var deadlineErr *PassRequestDeadlineError
		if errors.As(getErr, &deadlineErr) {
			// A backend-probe request deadline fails the pass (and
			// startup): a successful stamp after an unanswered probe
			// would let the pass succeed without proving the backend
			// absent (#2796, CodeRabbit 7A1GB0). Non-deadline probe
			// errors keep the conservative stamp below.
			return provenanceSkip, "", getErr
		}
		return provenanceStamp, "ProbeFailedAtStartup", nil
	}
	return provenanceStamp, "BackendFoundAtStartup", nil
}

// resolveExecutionResourceNameForPass mirrors the reconcile lane's name
// resolution (recordPendingSelectionAudit): Tekton uses the deterministic
// target-derived name; Job uses the DD-WE-010 per-WFE/RR identity, which
// errors for legacy WFEs without a RemediationRequestRef UID — the caller
// skips those.
func resolveExecutionResourceNameForPass(wfe *workflowexecutionv1alpha1.WorkflowExecution) (string, error) {
	if wfe.Spec.WorkflowRef.ExecutionEngine == executionEngineJob {
		return weexecutor.ResolveJobExecutionResourceName(wfe)
	}
	return weexecutor.ExecutionResourceName(wfe.Spec.TargetResource), nil
}

// Stamp-failure bounds (#2792, CodeRabbit): a blind-with-bound retry. The
// outer loop re-runs the WHOLE sequence (fresh Get + evidence re-check +
// stamp) for transient non-conflict errors; the inner loop retries
// conflicts with backoff. Total bound: 3 outer × 6 inner attempts.
const (
	stampTransientAttempts = 3
	stampConflictAttempts  = 6
	stampTransientSleep    = 250 * time.Millisecond
)

// resolvePassSleep selects the ctx-aware production sleep unless a test
// injected one.
func resolvePassSleep(sleepFn ...func(ctx context.Context, d time.Duration) error) func(ctx context.Context, d time.Duration) error {
	if len(sleepFn) > 0 && sleepFn[0] != nil {
		return sleepFn[0]
	}
	return sleepWithContext
}

// sleepWithContext is the production sleep: ctx-aware so SIGTERM during a
// retry backoff returns promptly (the deferred audit-flush hooks then run).
func sleepWithContext(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// stampProvenanceUnknown idempotently stamps the condition through the
// status subresource. Semantics (#2792, CodeRabbit):
//   - NotFound on either the re-get or the Update is SUCCESS (the WFE was
//     deleted concurrently — no upgrade window).
//   - Each attempt begins with a fresh Get and full evidence re-check (an
//     old-version controller may still be dispatching during a rolling
//     upgrade); evidence arriving mid-retry is success with no stamp.
//   - Conflict errors retry with inter-attempt backoff (100ms…500ms).
//   - Other errors retry whole-sequence up to stampTransientAttempts
//     (blind-with-bound: no transient/permanent classification), except
//     clearly-permanent classes (Invalid/Forbidden) which fail fast.
//   - A failure to stamp is an ERROR: skipping would silently re-open the
//     upgrade window this stamp exists to close.
//
// sleepFn is injectable for instant tests; the caller resolves the default.
func stampProvenanceUnknown(ctx context.Context, directClient client.Client, listWFE *workflowexecutionv1alpha1.WorkflowExecution, reason string, sleepFn func(ctx context.Context, d time.Duration) error) error {
	var lastErr error
	for transientAttempt := 0; transientAttempt < stampTransientAttempts; transientAttempt++ {
		if transientAttempt > 0 {
			if err := sleepFn(ctx, stampTransientSleep); err != nil {
				return err
			}
		}
		lastErr = stampOnceWithConflictRetry(ctx, directClient, listWFE, reason, sleepFn)
		if lastErr == nil {
			return nil
		}
		if apierrors.IsInvalid(lastErr) || apierrors.IsForbidden(lastErr) {
			// Clearly permanent: burning the bounded retries adds nothing.
			return lastErr
		}
		if errors.Is(lastErr, context.Canceled) || errors.Is(lastErr, context.DeadlineExceeded) {
			// Shutdown arrived mid-attempt: return promptly, not after a
			// no-op extra iteration.
			return lastErr
		}
		var deadlineErr *PassRequestDeadlineError
		if errors.As(lastErr, &deadlineErr) {
			// A per-request deadline fired while the pass context is alive:
			// the server accepted the request but never answered. Retrying
			// adds ~30s per attempt with the same expected outcome — return
			// promptly; the caller fails the pass (and startup).
			return lastErr
		}
	}
	return lastErr
}

// stampOnceWithConflictRetry performs one whole-sequence stamp attempt:
// fresh Get, evidence re-check, then the status write, retrying only
// conflict errors (with backoff) within the attempt.
func stampOnceWithConflictRetry(ctx context.Context, directClient client.Client, listWFE *workflowexecutionv1alpha1.WorkflowExecution, reason string, sleepFn func(ctx context.Context, d time.Duration) error) error {
	key := types.NamespacedName{Namespace: listWFE.Namespace, Name: listWFE.Name}
	var lastErr error
	for attempt := 0; attempt < stampConflictAttempts; attempt++ {
		if attempt > 0 {
			// Inter-attempt backoff: 5 sleeps of 100ms…500ms (~1.5s total).
			if err := sleepFn(ctx, time.Duration(attempt)*100*time.Millisecond); err != nil {
				return err
			}
		}
		stampErr := stampOneAttempt(ctx, directClient, key, listWFE.UID, reason)
		if stampErr == nil {
			return nil
		}
		lastErr = stampErr
		if !apierrors.IsConflict(stampErr) {
			return stampErr
		}
	}
	return lastErr
}

// stampOneAttempt is one Get + evidence-re-check + status write. NotFound on
// either side and evidence-arrival are success; conflicts are returned for
// the caller's retry loop. listedUID is the UID of the object the pass's
// List observed: if the name now maps to a different UID the WFE was
// deleted and recreated after the List, and the new object must not receive
// a stamp decided for the old one (CodeRabbit #2796).
func stampOneAttempt(ctx context.Context, directClient client.Client, key types.NamespacedName, listedUID types.UID, reason string) error {
	fresh := &workflowexecutionv1alpha1.WorkflowExecution{}
	if err := callWithPassDeadline(ctx, provenancePassRequestTimeout, "re-get "+key.String(), func(ctx context.Context) error {
		return directClient.Get(ctx, key, fresh)
	}); err != nil {
		if apierrors.IsNotFound(err) {
			// The WFE was deleted concurrently: nothing to protect.
			return nil
		}
		return err
	}
	if listedUID != "" && fresh.UID != listedUID {
		// Recreated with the same name: the stamp decision belonged to the
		// deleted object. The new WFE's own lifecycle will produce its
		// evidence; leave it unstamped.
		return nil
	}
	if fresh.Status.ExecutionRef != nil ||
		meta.FindStatusCondition(fresh.Status.Conditions, weconditions.ConditionExecutionCreationAttempted) != nil ||
		meta.FindStatusCondition(fresh.Status.Conditions, weconditions.ConditionExecutionProvenanceUnknown) != nil {
		// Evidence arrived between the List and this write (rolling
		// upgrade race): nothing to stamp.
		return nil
	}
	meta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
		Type:               weconditions.ConditionExecutionProvenanceUnknown,
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            "Execution backend provenance could not be ruled out at controller startup (#2792); treated as backend-may-exist",
		ObservedGeneration: fresh.Generation,
	})
	if err := callWithPassDeadline(ctx, provenancePassRequestTimeout, "stamp "+key.String(), func(ctx context.Context) error {
		return directClient.Status().Update(ctx, fresh)
	}); err != nil {
		if apierrors.IsNotFound(err) {
			// The WFE was deleted between the re-get and this write.
			return nil
		}
		return err
	}
	return nil
}
