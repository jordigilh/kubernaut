package workflowexecution

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	workflowexecutionv1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	pkgaudit "github.com/jordigilh/kubernaut/pkg/audit"
	"github.com/jordigilh/kubernaut/pkg/shared/cancellation"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	weaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"
	weexecutor "github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const workflowExecutionCancellationMaxRetries = cancellation.MaxCancellationRetries

// ensureCancellationFinalizer commits the deletion finalizer BEFORE the
// cancellation lane writes any state (C7, CodeRabbit #4911065699), mirroring
// the reconciler's own finalizer step (workflowexecution_controller.go): the
// pending transition-audit recovery record is only durable while the WFE
// survives, and a finalizer-less WFE (cancelled before its first normal
// reconcile; the creator installs none) could otherwise be deleted together
// with the record. Returns ensured=true when the finalizer was committed on
// this pass and the caller must requeue before committing cancellation
// state (the same two-step discipline the reconciler's own finalizer step
// uses). A WFE already being deleted cannot take a finalizer (the API server
// rejects finalizer additions on deleting objects) — that lane keeps its
// pre-existing deletion semantics.
func (r *WorkflowExecutionReconciler) ensureCancellationFinalizer(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	logger logr.Logger,
) (ensured bool, err error) {
	if !wfe.DeletionTimestamp.IsZero() || controllerutil.ContainsFinalizer(wfe, FinalizerName) {
		return false, nil
	}
	logger.Info("Adding finalizer before the first cancellation commit", "finalizer", FinalizerName)
	controllerutil.AddFinalizer(wfe, FinalizerName)
	if err := r.Update(ctx, wfe); err != nil {
		logger.Error(err, "Failed to add finalizer before the first cancellation commit")
		return false, err
	}
	return true, nil
}

// dispatchCancellationEntry routes the already-progressed cancellation states
// (C7: extracted to keep reconcileParentCancellation within the
// cognitive-complexity budget): an acknowledged cancellation is done, a
// terminal-phase WFE takes the terminal lane, and an exhausted retry budget
// takes the finalization lane. Returns handled=false when the WFE should
// enter the active cancellation attempt.
func (r *WorkflowExecutionReconciler) dispatchCancellationEntry(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	logger logr.Logger,
) (ctrl.Result, bool, error) {
	if cancellationAlreadyAcknowledged(wfe) {
		return ctrl.Result{}, true, nil
	}
	if isTerminalWFEPhase(wfe.Status.Phase) {
		return r.reconcileTerminalCancellation(ctx, wfe, logger)
	}
	if wfe.Status.CancellationRetryCount >= workflowExecutionCancellationMaxRetries {
		return r.finalizeCancellationRetryExhaustion(ctx, wfe, logger)
	}
	return ctrl.Result{}, false, nil
}

// reconcileParentCancellation stops the external execution before WFE claims
// cancellation. It also handles direct WFE deletion, because a deletion
// request is itself an authoritative stop request for the backend.
func (r *WorkflowExecutionReconciler) reconcileParentCancellation(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	logger logr.Logger,
) (ctrl.Result, bool, error) {
	parentStopRequested, err := r.parentCancellationRequested(ctx, wfe)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	if !parentStopRequested {
		return ctrl.Result{}, false, nil
	}

	// C7 (CodeRabbit #4911065699): the pending transition-audit recovery
	// record this lane commits (updateCancellationStatus) is only durable
	// while the WFE survives — a finalizer-less WFE (cancelled before its
	// first normal reconcile; the creator installs no finalizer) could be
	// deleted together with the record. Ensure the finalizer is committed
	// BEFORE the first cancellation commit.
	ensured, err := r.ensureCancellationFinalizer(ctx, wfe, logger)
	if err != nil || ensured {
		return ctrl.Result{Requeue: ensured}, true, err
	}

	if result, handled, err := r.dispatchCancellationEntry(ctx, wfe, logger); handled {
		return result, true, err
	}

	// Count one bounded cancellation attempt before resolving the executor so
	// configuration failures cannot bypass the retry budget.
	before := wfe.DeepCopy().Status
	wfe.Status.Phase = workflowexecutionv1.PhaseCancelling
	wfe.Status.CancellationRetryCount++

	// Already-terminal execution outcomes are preserved and do not need a new
	// stop request; the terminal backend observation is the acknowledgement.
	cancellable, err := r.cancellationExecutor(wfe)
	if err != nil {
		return r.recordCancellationFailureFromStatus(ctx, wfe, logger, before, err)
	}

	verification, err := requestAndVerifyStop(ctx, cancellable, wfe, r.ExecutionNamespace)
	if err != nil {
		return r.recordCancellationFailureFromStatus(ctx, wfe, logger, before, err)
	}

	backendStopped := applyStopVerification(wfe, verification)
	if !backendStopped && wfe.Status.CancellationRetryCount >= workflowExecutionCancellationMaxRetries {
		finalizeCancellationFailure(wfe, "cancellation retry budget exhausted before backend termination was verified")
	}
	if err := r.updateCancellationStatus(ctx, wfe, before); err != nil {
		return ctrl.Result{}, true, err
	}
	if backendStopped && !wfe.DeletionTimestamp.IsZero() {
		result, err := r.reconcileDelete(ctx, wfe, true)
		return result, true, err
	}
	if cancellation.IsFailed(wfe.Status.Conditions) {
		logger.Error(nil, "WorkflowExecution cancellation retry budget exhausted")
		return ctrl.Result{}, true, nil
	}
	return ctrl.Result{RequeueAfter: cancellation.RetryBackoff(wfe.Status.CancellationRetryCount)}, true, nil
}

func cancellationAlreadyAcknowledged(wfe *workflowexecutionv1.WorkflowExecution) bool {
	return cancellation.IsAcknowledged(wfe.Status.Conditions) &&
		isTerminalWFEPhase(wfe.Status.Phase) &&
		wfe.DeletionTimestamp.IsZero()
}

func (r *WorkflowExecutionReconciler) reconcileTerminalCancellation(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	logger logr.Logger,
) (ctrl.Result, bool, error) {
	if !wfe.DeletionTimestamp.IsZero() {
		// A terminal phase preserves the business outcome, but deletion still
		// requires a current backend stop verification before acknowledgement.
		result, handled, err := r.reconcileDeleteExecutionStop(ctx, wfe, logger)
		if err != nil || handled {
			return result, true, err
		}
	}
	if terminalBackendVerificationRequired(wfe) {
		return r.reconcileTerminalBackendCancellation(ctx, wfe, logger)
	}

	before := wfe.DeepCopy().Status
	wfe.Status.ObservedGeneration = wfe.Generation
	cancellation.SetAcknowledged(&wfe.Status.Conditions, wfe.Generation, "terminal workflow outcome preserved; no execution backend was recorded")
	if err := r.updateCancellationStatus(ctx, wfe, before); err != nil {
		return ctrl.Result{}, true, err
	}
	if !wfe.DeletionTimestamp.IsZero() {
		result, err := r.reconcileDelete(ctx, wfe, true)
		return result, true, err
	}
	return ctrl.Result{}, true, nil
}

// terminalBackendVerificationRequired distinguishes a terminal WFE that never
// recorded an execution identity from one that did. The former is positive
// evidence that no backend was created; the latter must still be stopped and
// verified before cancellation is acknowledged.
func terminalBackendVerificationRequired(wfe *workflowexecutionv1.WorkflowExecution) bool {
	return wfe.Status.ExecutionRef != nil ||
		wfe.Status.AWXLaunchLabel != "" ||
		weconditions.IsConditionTrue(wfe, weconditions.ConditionExecutionCreated)
}

func (r *WorkflowExecutionReconciler) reconcileTerminalBackendCancellation(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	logger logr.Logger,
) (ctrl.Result, bool, error) {
	if wfe.Status.CancellationRetryCount >= workflowExecutionCancellationMaxRetries {
		return r.finalizeTerminalCancellationRetryExhaustion(ctx, wfe, logger)
	}

	before := wfe.DeepCopy().Status
	wfe.Status.CancellationRetryCount++
	cancellable, err := r.cancellationExecutor(wfe)
	if err != nil {
		return r.recordTerminalCancellationFailure(ctx, wfe, logger, before, err)
	}
	verification, err := requestAndVerifyStop(ctx, cancellable, wfe, r.ExecutionNamespace)
	if err != nil {
		return r.recordTerminalCancellationFailure(ctx, wfe, logger, before, err)
	}

	backendStopped := applyStopVerification(wfe, verification)
	if !backendStopped && wfe.Status.CancellationRetryCount >= workflowExecutionCancellationMaxRetries {
		finalizeTerminalCancellationFailure(wfe, "cancellation retry budget exhausted before backend termination was verified")
	}
	if err := r.updateCancellationStatus(ctx, wfe, before); err != nil {
		return ctrl.Result{}, true, err
	}
	if backendStopped {
		return ctrl.Result{}, true, nil
	}
	if cancellation.IsFailed(wfe.Status.Conditions) {
		logger.Error(nil, "Terminal WorkflowExecution cancellation could not verify backend termination")
		return ctrl.Result{}, true, nil
	}
	return ctrl.Result{RequeueAfter: cancellation.RetryBackoff(wfe.Status.CancellationRetryCount)}, true, nil
}

func (r *WorkflowExecutionReconciler) recordTerminalCancellationFailure(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	logger logr.Logger,
	before workflowexecutionv1.WorkflowExecutionStatus,
	err error,
) (ctrl.Result, bool, error) {
	wfe.Status.FailureReason = err.Error()
	cancellation.SetFailed(&wfe.Status.Conditions, wfe.Generation, err.Error())
	if updateErr := r.updateCancellationStatus(ctx, wfe, before); updateErr != nil {
		logger.Error(updateErr, "Failed to record terminal WorkflowExecution cancellation failure")
		return ctrl.Result{}, true, updateErr
	}
	logger.Error(err, "Terminal WorkflowExecution backend cancellation is not verified")
	if wfe.Status.CancellationRetryCount >= workflowExecutionCancellationMaxRetries {
		return ctrl.Result{}, true, nil
	}
	return ctrl.Result{RequeueAfter: cancellation.RetryBackoff(wfe.Status.CancellationRetryCount)}, true, nil
}

func (r *WorkflowExecutionReconciler) finalizeTerminalCancellationRetryExhaustion(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	logger logr.Logger,
) (ctrl.Result, bool, error) {
	if !cancellation.IsFailed(wfe.Status.Conditions) {
		before := wfe.DeepCopy().Status
		finalizeTerminalCancellationFailure(wfe, "cancellation retry budget exhausted before backend termination was verified")
		if err := r.updateCancellationStatus(ctx, wfe, before); err != nil {
			logger.Error(err, "Failed to persist exhausted terminal WorkflowExecution cancellation")
			return ctrl.Result{}, true, err
		}
	}
	logger.Error(nil, "Terminal WorkflowExecution cancellation retry budget exhausted")
	return ctrl.Result{}, true, nil
}

func finalizeTerminalCancellationFailure(wfe *workflowexecutionv1.WorkflowExecution, message string) {
	if wfe.Status.FailureReason == "" {
		wfe.Status.FailureReason = message
	}
	cancellation.SetFailed(&wfe.Status.Conditions, wfe.Generation, wfe.Status.FailureReason)
}

func (r *WorkflowExecutionReconciler) parentCancellationRequested(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
) (bool, error) {
	if !wfe.DeletionTimestamp.IsZero() {
		return true, nil
	}
	ref := wfe.Spec.RemediationRequestRef
	if ref.Name == "" {
		return false, nil
	}
	parentNamespace := ref.Namespace
	if parentNamespace == "" {
		parentNamespace = wfe.Namespace
	}
	parent := &remediationv1.RemediationRequest{}
	err := r.Get(ctx, client.ObjectKey{Name: ref.Name, Namespace: parentNamespace}, parent)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("get parent RemediationRequest for cancellation: %w", err)
	}
	if apierrors.IsNotFound(err) {
		// Synthetic or legacy WFEs may carry a correlation reference without
		// being controller-owned by an RR. Only a persisted owner proves that a
		// missing parent represents an orphaned production child.
		return hasRemediationRequestOwner(wfe), nil
	}
	if !cancellation.ParentStopRequested(parent) {
		return false, nil
	}
	if !cancellation.MatchesCancellationIdentity(
		cancellation.ParentIdentity{Name: parent.Name, Namespace: parent.Namespace, UID: parent.UID},
		cancellation.ReferenceIdentity{
			Name:      ref.Name,
			Namespace: parentNamespace,
			UID:       ref.UID,
		},
		wfe.OwnerReferences,
		"RemediationRequest",
	) {
		return false, fmt.Errorf("validate workflowexecution parent identity: %w", cancellation.ErrIdentityMismatch)
	}
	return true, nil
}

func hasRemediationRequestOwner(wfe *workflowexecutionv1.WorkflowExecution) bool {
	for _, owner := range wfe.OwnerReferences {
		if owner.Controller != nil && *owner.Controller &&
			owner.Kind == "RemediationRequest" &&
			owner.Name == wfe.Spec.RemediationRequestRef.Name {
			return true
		}
	}
	return false
}

func (r *WorkflowExecutionReconciler) cancellationExecutor(wfe *workflowexecutionv1.WorkflowExecution) (weexecutor.CancellableExecutor, error) {
	if r.ExecutorRegistry == nil {
		return nil, fmt.Errorf("executor registry is not configured")
	}
	engine := wfe.Spec.WorkflowRef.ExecutionEngine
	exec, err := r.ExecutorRegistry.Get(engine)
	if err != nil {
		return nil, fmt.Errorf("get executor for cancellation: %w", err)
	}
	cancellable, ok := exec.(weexecutor.CancellableExecutor)
	if !ok {
		return nil, fmt.Errorf("executor %q does not support verified cancellation", engine)
	}
	return cancellable, nil
}

func requestAndVerifyStop(
	ctx context.Context,
	exec weexecutor.CancellableExecutor,
	wfe *workflowexecutionv1.WorkflowExecution,
	executionNamespace string,
) (weexecutor.StopVerification, error) {
	if err := exec.RequestStop(ctx, wfe, executionNamespace); err != nil {
		return weexecutor.StopVerification{}, fmt.Errorf("request backend stop: %w", err)
	}
	verification, err := exec.VerifyStopped(ctx, wfe, executionNamespace)
	if err != nil {
		return weexecutor.StopVerification{}, fmt.Errorf("verify backend stop: %w", err)
	}
	return verification, nil
}

func applyStopVerification(
	wfe *workflowexecutionv1.WorkflowExecution,
	verification weexecutor.StopVerification,
) bool {
	if verification.State == weexecutor.StopStateStopped {
		if !isTerminalWFEPhase(wfe.Status.Phase) {
			wfe.Status.Phase = workflowexecutionv1.PhaseCancelled
			wfe.Status.CompletionTime = pointerToTime(metav1.Now())
		}
		wfe.Status.ObservedGeneration = wfe.Generation
		cancellation.SetAcknowledged(&wfe.Status.Conditions, wfe.Generation, verification.Message)
		return true
	}
	wfe.Status.FailureReason = verification.Message
	if verification.State == weexecutor.StopStateUnknown {
		cancellation.SetFailed(&wfe.Status.Conditions, wfe.Generation, verification.Message)
	} else {
		cancellation.SetRequested(&wfe.Status.Conditions, wfe.Generation, verification.Message)
	}
	return false
}

func (r *WorkflowExecutionReconciler) recordCancellationFailureFromStatus(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	logger logr.Logger,
	before workflowexecutionv1.WorkflowExecutionStatus,
	err error,
) (ctrl.Result, bool, error) {
	wfe.Status.Phase = workflowexecutionv1.PhaseCancelling
	wfe.Status.FailureReason = err.Error()
	cancellation.SetFailed(&wfe.Status.Conditions, wfe.Generation, err.Error())
	if updateErr := r.updateCancellationStatus(ctx, wfe, before); updateErr != nil {
		logger.Error(updateErr, "Failed to record WorkflowExecution cancellation failure")
		return ctrl.Result{}, true, updateErr
	}
	logger.Error(err, "WorkflowExecution backend cancellation is not verified")
	if wfe.Status.CancellationRetryCount >= workflowExecutionCancellationMaxRetries {
		logger.Error(nil, "WorkflowExecution cancellation retry budget exhausted")
		return ctrl.Result{}, true, nil
	}
	return ctrl.Result{RequeueAfter: cancellation.RetryBackoff(wfe.Status.CancellationRetryCount)}, true, nil
}

func (r *WorkflowExecutionReconciler) finalizeCancellationRetryExhaustion(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	logger logr.Logger,
) (ctrl.Result, bool, error) {
	if !cancellation.IsFailed(wfe.Status.Conditions) {
		before := wfe.DeepCopy().Status
		finalizeCancellationFailure(wfe, "cancellation retry budget exhausted before backend termination was verified")
		if err := r.updateCancellationStatus(ctx, wfe, before); err != nil {
			logger.Error(err, "Failed to persist exhausted WorkflowExecution cancellation")
			return ctrl.Result{}, true, err
		}
	}
	logger.Error(nil, "WorkflowExecution cancellation retry budget exhausted")
	return ctrl.Result{}, true, nil
}

func finalizeCancellationFailure(wfe *workflowexecutionv1.WorkflowExecution, message string) {
	// Issue #2833 remediation A4 (CodeRabbit #4905414496): a terminal
	// (Completed/Failed/Cancelled) WFE whose stop verification exhausted its
	// budget KEEPS its terminal phase. Rewriting it to Cancelling would
	// commit a false Completed→Cancelling trajectory event and make the
	// reconstruction fail closed. The failed stop verification is recorded
	// by the cancellation condition below; no overwrite means no transition
	// commit and therefore no transition event (both exhaustion call sites —
	// reconcileParentCancellation and persistDeleteExecutionStopRetry —
	// inherit this guard). Nonterminal WFEs retain current behavior.
	if !isTerminalWFEPhase(wfe.Status.Phase) {
		wfe.Status.Phase = workflowexecutionv1.PhaseCancelling
	}
	if wfe.Status.FailureReason == "" {
		wfe.Status.FailureReason = message
	}
	cancellation.SetFailed(&wfe.Status.Conditions, wfe.Generation, wfe.Status.FailureReason)
}

// ensureExecutionStoppedForDelete is the deletion-finalizer gate. It is kept
// separate from status reconciliation so a direct Kubernetes delete cannot
// bypass verified backend termination.
func (r *WorkflowExecutionReconciler) ensureExecutionStoppedForDelete(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	logger logr.Logger,
) (bool, error) {
	if r.ExecutorRegistry == nil {
		return false, fmt.Errorf("executor registry is not configured; cannot verify backend termination")
	}
	exec, err := r.ExecutorRegistry.Get(wfe.Spec.WorkflowRef.ExecutionEngine)
	if err != nil {
		return false, fmt.Errorf("get executor for deletion cancellation: %w", err)
	}
	cancellable, ok := exec.(weexecutor.CancellableExecutor)
	if !ok {
		return false, fmt.Errorf("executor %q does not support verified cancellation", exec.Engine())
	}
	if err := cancellable.RequestStop(ctx, wfe, r.ExecutionNamespace); err != nil {
		return false, fmt.Errorf("request backend stop before finalizer removal: %w", err)
	}
	verification, err := cancellable.VerifyStopped(ctx, wfe, r.ExecutionNamespace)
	if err != nil {
		return false, fmt.Errorf("verify backend stop before finalizer removal: %w", err)
	}
	if verification.State != weexecutor.StopStateStopped {
		logger.Info("External execution is not yet stopped", "engine", exec.Engine(), "state", verification.State, "verification_message", verification.Message)
		return false, nil
	}
	return true, nil
}

func (r *WorkflowExecutionReconciler) updateCancellationStatus(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	before workflowexecutionv1.WorkflowExecutionStatus,
) error {
	if apiequality.Semantic.DeepEqual(before, wfe.Status) {
		return nil
	}
	transitionCommitted := before.Phase != wfe.Status.Phase &&
		(wfe.Status.Phase == workflowexecutionv1.PhaseCancelling ||
			wfe.Status.Phase == workflowexecutionv1.PhaseCancelled)
	if transitionCommitted {
		// Issue #2833 remediation A3 (CodeRabbit #4905414488, plan F-03):
		// flush any still-failed pending record BEFORE the single condition
		// slot is replaced by this commit; a failed flush holds the commit.
		if err := r.flushPendingTransitionAudit(ctx, wfe, before); err != nil {
			return err
		}
		// Issue #2833 remediation A1 (CodeRabbit #4905414477): the pending
		// recovery record (False, ReasonTransitionAuditFailed, message =
		// pre-transition phase) is part of the SAME status write that
		// commits the phase — if the audit emission or the follow-up
		// condition write then fails, the predecessor is ALREADY durably
		// recoverable. After A1, a nil condition can only mean "no
		// transition ever committed" (pre-upgrade objects); a False
		// condition with an empty message is a RECORDED empty predecessor,
		// not a loss.
		weconditions.SetCondition(wfe, weconditions.ConditionTransitionAuditRecorded,
			metav1.ConditionFalse, weconditions.ReasonTransitionAuditFailed, before.Phase)
	}
	if err := r.Status().Update(ctx, wfe); err != nil {
		return err
	}

	// Emitted exactly once per committed transition, AFTER the status update
	// durably lands (#1597 discipline); only for the phases that lack
	// dedicated terminal/start events (see the Issue #2833 note above).
	if !transitionCommitted {
		return nil
	}
	return r.recordTransitionAuditRecoverably(ctx, wfe, before.Phase)
}

// flushPendingTransitionAudit implements the A3/F-03 pending-flush rule
// (CodeRabbit #4905414488): the single PhaseTransitionAuditRecorded condition
// slot is lossy across consecutive transitions, so before a NEW
// Cancelling/Cancelled commit replaces a still-failed pending record, the
// pending pair is flushed — previous = the predecessor recorded in the
// condition message, current = before.Phase (the phase the pending transition
// durably committed — NOT the in-memory new phase). The flush is an
// explicit-phase emission via RecordPhaseTransitionedFor with NO
// status/condition write. On flush failure the NEW commit is held (fatal
// error, ADR-032 first-attempt discipline) and the pending record survives
// untouched.
func (r *WorkflowExecutionReconciler) flushPendingTransitionAudit(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	before workflowexecutionv1.WorkflowExecutionStatus,
) error {
	cond := weconditions.GetCondition(wfe, weconditions.ConditionTransitionAuditRecorded)
	if cond == nil ||
		cond.Status != metav1.ConditionFalse ||
		cond.Reason != weconditions.ReasonTransitionAuditFailed {
		return nil
	}
	if r.AuditManager == nil {
		return fmt.Errorf("AuditManager is nil: cannot flush pending phase-transition audit (%q -> %s) before committing %s",
			cond.Message, before.Phase, wfe.Status.Phase)
	}
	// AU-3 pair fidelity (review round 1, finding 4): the in-memory WFE may
	// already carry the NEW transition's status timing (e.g. CompletionTime
	// set by applyStopVerification for the not-yet-committed Cancelled
	// transition). The pending-pair event must carry the predecessor-era
	// timing recorded when that pair committed, so the emission is built from
	// a snapshot whose status timing is the durable before-state.
	flushSubject := wfe.DeepCopy()
	flushSubject.Status.StartTime = before.StartTime
	flushSubject.Status.CompletionTime = before.CompletionTime
	flushSubject.Status.Duration = before.Duration
	if err := r.AuditManager.RecordPhaseTransitionedFor(ctx, flushSubject, cond.Message, before.Phase); err != nil {
		return fmt.Errorf("flush pending phase-transition audit (%q -> %s) before committing %s: %w",
			cond.Message, before.Phase, wfe.Status.Phase, err)
	}
	return nil
}

// recordTransitionAuditRecoverably completes the two-phase commit for a
// Cancelling/Cancelled phase transition (Issue #2833 remediation A1,
// CodeRabbit #4905414477): the pending PhaseTransitionAuditRecorded condition
// (False, message = predecessor) was ALREADY persisted atomically with the
// phase by updateCancellationStatus, so this step only emits the mandatory
// event and flips the condition True in a second idempotent status write.
// On emission failure it errors out WITHOUT further writes — the durable
// pending record guarantees a later reconcile re-emits the SAME
// deterministic event (workflowExecutionTransitionEventID keys on the phase
// pair; the DS idempotency registry dedups on event_id ALONE — its primary
// key, see migrations/020_audit_events_idempotency_registry.sql — without
// double-storing) until the condition turns true. This mirrors the
// ADR-032/ConditionAuditRecorded
// recovery pattern: a transient DS outage during one cancel transition must
// never permanently drop a mandatory event (Issue #2833 review finding #3),
// but also never silently skip (fail-observable discipline).
func (r *WorkflowExecutionReconciler) recordTransitionAuditRecoverably(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	previous string,
) error {
	logger := log.FromContext(ctx)
	if r.AuditManager == nil {
		// Misconfigured controller: mandatory event lost. Fail observably —
		// never a silent skip (Issue #2833 review finding #8). The pending
		// condition persisted with the phase commit carries the predecessor
		// for a retry once the manager is configured.
		return fmt.Errorf("AuditManager is nil: mandatory %s audit event cannot be recorded", weaudit.EventTypePhaseTransitioned)
	}
	if err := r.AuditManager.RecordPhaseTransitioned(ctx, wfe, previous); err != nil {
		if errors.Is(err, pkgaudit.ErrQuarantinedDuringFlush) {
			// Issue #2844 (round-6 review finding 2): a quarantined event is
			// accepted loss with a futile retry (deterministic ID repeats the
			// same 4xx). Escalate to the terminal alarm instead of requeueing
			// forever: the persistent condition reason plus a warning event
			// are the alarm; the already-committed transition proceeds.
			return r.markTransitionAuditQuarantined(ctx, wfe, previous, err)
		}
		logger.Error(err, "Failed to record phase transition audit event",
			"previous", previous, "phase", wfe.Status.Phase)
		// The A1 pending condition (False, ReasonTransitionAuditFailed,
		// message = previous) is already durably persisted with the phase
		// commit — recovery re-emits via retryUnrecordedTransitionAudit.
		return fmt.Errorf("mandatory phase-transition audit event failed: %w", err)
	}

	// The event durably landed: flip the condition True as an idempotent
	// second status update (the same two-commit discipline recordTerminalAudit
	// uses for ConditionAuditRecorded).
	weconditions.SetCondition(wfe, weconditions.ConditionTransitionAuditRecorded,
		metav1.ConditionTrue, weconditions.ReasonTransitionAuditSucceeded,
		fmt.Sprintf("Phase transition audit %q -> %s recorded to DataStorage", previous, wfe.Status.Phase))
	if err := r.Status().Update(ctx, wfe); err != nil {
		logger.Error(err, "Failed to persist PhaseTransitionAuditRecorded condition",
			"previous", previous, "phase", wfe.Status.Phase)
		return fmt.Errorf("persist PhaseTransitionAuditRecorded condition: %w", err)
	}
	return nil
}

// markTransitionAuditQuarantined escalates a quarantined (accepted-loss)
// phase-transition audit to the TERMINAL alarm state: the persistent
// condition reason (ReasonTransitionAuditQuarantined, message = the
// pre-transition phase, preserved for forensics) plus a warning K8s event
// survive as the alarm; the already-committed transition proceeds — a
// futile deterministic-ID retry must never wedge the cancel lane
// (issue #2844 round-6 review finding 2, mirroring the
// ReasonTransitionAuditUnrecoverable adjudication).
//
// CodeRabbit #2851 adjudications:
//   - The warning event is emitted BEFORE the status update so a failed
//     status write cannot delete the deletion-surviving alarm evidence
//     (the K8s event outlives the object; the controller log also carries
//     the quarantine).
//   - The per-transition ConditionTransitionAuditRecorded slot is documented
//     lossy across consecutive transitions (#2833 A3): a LATER successful
//     transition overwrites a Quarantined condition with Succeeded.
//     (CodeRabbit #2851, comment 4923531822): the PERSISTENT on-object alarm
//     is the separate ConditionTransitionAuditQuarantined condition set
//     below — it survives later transitions because only this helper writes
//     it and nothing clears it. Rationale for overturning the earlier
//     "no new condition type" position: K8s warning events have ~1h TTL, so
//     they are NOT durable evidence; the alarm condition lives as long as
//     the object, is kubectl-inspectable, requires no schema change (generic
//     metav1.Condition list), and persists via the SAME status write (no
//     second write path).
//   - The warning K8s event, controller log, audit_events_quarantined_total,
//     and Close()'s disclosure remain the four SUPPLEMENTARY evidence
//     channels (the event survives object deletion; the alarm condition
//     survives condition-slot replacement — together they cover both).
func (r *WorkflowExecutionReconciler) markTransitionAuditQuarantined(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	previous string,
	cause error,
) error {
	logger := log.FromContext(ctx)
	logger.Error(cause, "Phase transition audit event quarantined (accepted loss); marking condition terminally",
		"previous", previous, "phase", wfe.Status.Phase)
	if r.Recorder != nil {
		r.Recorder.Event(wfe, corev1.EventTypeWarning, "PhaseTransitionAuditQuarantined",
			"Mandatory phase-transition audit event was rejected by DataStorage and quarantined (accepted loss)")
	}
	weconditions.SetCondition(wfe, weconditions.ConditionTransitionAuditRecorded,
		metav1.ConditionFalse, weconditions.ReasonTransitionAuditQuarantined, previous)
	// CodeRabbit #2851 (4923531822): the persistent alarm condition — same
	// status write, separate condition type, survives later transitions.
	weconditions.SetCondition(wfe, weconditions.ConditionTransitionAuditQuarantined,
		metav1.ConditionTrue, weconditions.ReasonTransitionAuditQuarantined,
		fmt.Sprintf("phase transition %q -> %s audit event quarantined (accepted loss)", previous, wfe.Status.Phase))
	if err := r.Status().Update(ctx, wfe); err != nil {
		return fmt.Errorf("persist quarantined PhaseTransitionAuditRecorded condition: %w", err)
	}
	return nil
}

// retryUnrecordedTransitionAudit re-emits the phase-transition audit for a
// committed Cancelling/Cancelled transition whose PhaseTransitionAuditRecorded
// condition is not yet true (a transient DS outage at commit time). The
// re-emitted event is identical (deterministic event ID keyed on the phase
// pair), so DS dedups it harmlessly. Called at the top of every reconcile so
// each requeue reaches it while the condition remains false.
//
// Two shapes (Issue #2833 remediation A1/A2, CodeRabbit #4905414481):
//   - condition False with ReasonTransitionAuditFailed: the message carries
//     the recorded pre-transition phase. An EMPTY message is a RECORDED empty
//     predecessor (the transition committed from no phase — the builder omits
//     previous_phase), not a loss; it is retried like any other failed
//     attempt.
//   - ABSENT condition: after A1 made the pending record atomic with the
//     phase commit, a Cancelling/Cancelled WFE with NO condition can only be
//     a pre-A1 mid-flight upgrade whose predecessor is unrecoverable. That is
//     the ONLY shape the terminal ReasonTransitionAuditUnrecoverable alarm
//     applies to: mark the condition terminally with a distinct reason (the
//     persistent condition IS the alarm — round 2 finding #5), warn once,
//     and never fabricate a pair.
func (r *WorkflowExecutionReconciler) retryUnrecordedTransitionAudit(
	ctx context.Context,
	wfe *workflowexecutionv1.WorkflowExecution,
	logger logr.Logger,
) error {
	if wfe.Status.Phase != workflowexecutionv1.PhaseCancelling &&
		wfe.Status.Phase != workflowexecutionv1.PhaseCancelled {
		return nil
	}
	cond := weconditions.GetCondition(wfe, weconditions.ConditionTransitionAuditRecorded)
	if cond == nil {
		logger.Info("Phase transition audit unrecoverable: no PhaseTransitionAuditRecorded condition recorded",
			"phase", wfe.Status.Phase, "wfe", wfe.Name)
		weconditions.SetCondition(wfe, weconditions.ConditionTransitionAuditRecorded,
			metav1.ConditionFalse, weconditions.ReasonTransitionAuditUnrecoverable, "")
		if err := r.Status().Update(ctx, wfe); err != nil {
			return fmt.Errorf("persist unrecoverable PhaseTransitionAuditRecorded condition: %w", err)
		}
		if r.Recorder != nil {
			r.Recorder.Event(wfe, corev1.EventTypeWarning, "PhaseTransitionAuditUnrecoverable",
				"Mandatory phase-transition audit cannot be re-emitted: pre-transition phase unrecoverable")
		}
		return nil
	}
	if cond.Status == metav1.ConditionTrue {
		return nil
	}
	// Once terminally unrecoverable or terminally quarantined (issue #2844
	// round-6 finding 2), do not warn or requeue again (round 2 finding #5):
	// the persistent condition reason IS the alarm. For quarantined
	// transitions the separate ConditionTransitionAuditQuarantined alarm
	// condition (CodeRabbit #2851, 4923531822) additionally persists across
	// later transitions that replace this per-transition slot.
	if cond.Reason == weconditions.ReasonTransitionAuditUnrecoverable ||
		cond.Reason == weconditions.ReasonTransitionAuditQuarantined {
		return nil
	}
	// cond.Message is the pre-transition phase recorded atomically by the
	// A1 pending write; empty means the predecessor itself was empty.
	previous := cond.Message
	logger.Info("Retrying phase transition audit after earlier failure",
		"previous", previous, "phase", wfe.Status.Phase)
	return r.recordTransitionAuditRecoverably(ctx, wfe, previous)
}

func mapRemediationRequestToWorkflowExecution(_ context.Context, rr *remediationv1.RemediationRequest) []ctrl.Request {
	if rr == nil || rr.Status.GetPhaseProgress().WorkflowExecutionRef == nil {
		return nil
	}
	ref := rr.Status.GetPhaseProgress().WorkflowExecutionRef
	namespace := ref.Namespace
	if namespace == "" {
		namespace = rr.Namespace
	}
	return []ctrl.Request{{NamespacedName: client.ObjectKey{Namespace: namespace, Name: ref.Name}}}
}

func workflowExecutionEventPredicate() predicate.Predicate {
	generationChanged := predicate.GenerationChangedPredicate{}
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if _, ok := e.ObjectNew.(*remediationv1.RemediationRequest); ok {
				return true
			}
			return generationChanged.Update(e)
		},
	}
}

func isTerminalWFEPhase(current string) bool {
	return current == workflowexecutionv1.PhaseCompleted ||
		current == workflowexecutionv1.PhaseFailed ||
		current == workflowexecutionv1.PhaseCancelled
}

func pointerToTime(value metav1.Time) *metav1.Time {
	return &value
}
