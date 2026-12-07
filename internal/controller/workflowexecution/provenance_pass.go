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
//   - per-WFE resource-name resolution errors (e.g. legacy Job WFEs without
//     a RemediationRequestRef UID) → skip and log: the reconcile lane
//     surfaces the same error per WFE and must not brick startup.
//
// hubClient MUST be an uncached direct client (client.New over the manager
// config): the manager's cached client reads empty informer stores before
// mgr.Start, silently answering NotFound for existing hub backends. The
// clientFactory serves remote identities only. Only pass-level
// infrastructure errors (List failures) fail startup; per-WFE write
// failures — including conflict-retry exhaustion under a rolling upgrade —
// are skipped and logged, restoring prior behavior for that one WFE. The
// pass is idempotent across replicas. Post-stamp reconciliation is
// triggered by the execution-resource watches' initial-sync Create events
// and the RemediationRequest watch — status-only writes are filtered by the
// generation predicate by design.
func RunStartupProvenancePass(
	ctx context.Context,
	cfg *rest.Config,
	hubClient client.Client,
	clientFactory weexecutor.ClientFactory,
	executionNamespace string,
	controllerNS string,
	logger logr.Logger,
) error {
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
		if err := directClient.List(ctx, list, opts...); err != nil {
			return fmt.Errorf("startup provenance pass list: %w", err)
		}
		for i := range list.Items {
			wfe := &list.Items[i]
			outcome, reason := provenanceOutcomeForWFE(ctx, hubClient, clientFactory, executionNamespace, wfe, logger)
			switch outcome {
			case provenanceSkip:
				skipped++
			case provenanceNoStamp:
				// Backend-less: nothing to do.
			default:
				if stampErr := stampProvenanceUnknown(ctx, directClient, wfe, reason); stampErr != nil {
					// Per-WFE write failure — including conflict-retry
					// exhaustion under a rolling upgrade — must not block
					// the replica: skip and log, restoring prior behavior
					// for that one WFE (#2792 implementation review).
					logger.Error(stampErr, "Startup provenance pass: could not stamp WFE; leaving it to the reconcile lane",
						"wfe", wfe.Name, "namespace", wfe.Namespace)
					skipped++
				} else {
					stamped++
				}
			}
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

type provenanceOutcome int

const (
	provenanceNoStamp provenanceOutcome = iota
	provenanceSkip
	provenanceStamp
)

// acquireProbeClient resolves the client to probe one WFE's backend with:
// hub identities probe through the uncached hubClient; remote identities
// through the ClientFactory. Returns (nil, outcome, reason) when the
// classification is already decided (fleet-disabled or transient stamp).
func acquireProbeClient(
	ctx context.Context,
	hubClient client.Client,
	clientFactory weexecutor.ClientFactory,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	logger logr.Logger,
) (weexecutor.ExecutorClient, provenanceOutcome, string) {
	if wfe.Spec.ClusterID == "" || wfe.Spec.ClusterID == fleet.ReservedHubClusterID {
		return hubClient, provenanceNoStamp, ""
	}
	factoryClient, clientErr := clientFactory.ClientFor(ctx, wfe.Spec.ClusterID)
	if clientErr != nil {
		if errors.Is(clientErr, fleet.ErrFleetDisabled) {
			return nil, provenanceStamp, "FleetDisabledAtStartup"
		}
		// Transient gateway/session error: stamping is conservative (it
		// only converts terminal-marking into a bounded requeue and
		// resolves correctly once the gateway returns), but the error
		// itself must be observable.
		logger.Error(clientErr, "Startup provenance pass: transient probe failure; stamping conservatively",
			"wfe", wfe.Name, "namespace", wfe.Namespace, "clusterID", wfe.Spec.ClusterID)
		return nil, provenanceStamp, "ProbeFailedAtStartup"
	}
	return factoryClient, provenanceNoStamp, ""
}

// provenanceOutcomeForWFE classifies one WFE for the pass. It performs no
// writes; the caller owns idempotent stamping. The returned reason names the
// probe outcome in the stamped condition. Hub identities probe through the
// uncached hubClient (the cached manager client reads empty informer stores
// pre-Start); remote identities probe through the ClientFactory.
func provenanceOutcomeForWFE(
	ctx context.Context,
	hubClient client.Client,
	clientFactory weexecutor.ClientFactory,
	executionNamespace string,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	logger logr.Logger,
) (provenanceOutcome, string) {
	// The reconcile lane treats an empty phase as Pending (a freshly created
	// WFE carries no status); the pass must share that view or it would skip
	// exactly the WFEs it exists to protect.
	if wfe.Status.Phase != "" && wfe.Status.Phase != workflowexecutionv1alpha1.PhasePending {
		return provenanceSkip, ""
	}
	if wfe.Status.ExecutionRef != nil ||
		meta.FindStatusCondition(wfe.Status.Conditions, weconditions.ConditionExecutionCreationAttempted) != nil ||
		meta.FindStatusCondition(wfe.Status.Conditions, weconditions.ConditionExecutionProvenanceUnknown) != nil {
		return provenanceSkip, ""
	}
	// Ansible has no K8s resource to probe: ExecutionRef is its only
	// idempotency signal, already covered by the evidence check above. The
	// AWX-launched-but-ref-write-failed window is recorded as accepted risk
	// in DD-AF-022.
	if wfe.Spec.WorkflowRef.ExecutionEngine == executionEngineAnsible {
		return provenanceSkip, ""
	}
	resourceName, resolveErr := resolveExecutionResourceNameForPass(wfe)
	if resolveErr != nil {
		// Per-WFE defect (e.g. legacy Job WFE without RemediationRequestRef
		// UID): the reconcile lane surfaces the same error per WFE; never
		// brick startup over one malformed WFE.
		logger.Info("Startup provenance pass: skipping WFE whose execution resource name cannot be resolved",
			"wfe", wfe.Name, "namespace", wfe.Namespace, "reason", resolveErr.Error())
		return provenanceSkip, ""
	}
	probeClient, clientOutcome, clientReason := acquireProbeClient(ctx, hubClient, clientFactory, wfe, logger)
	if clientOutcome == provenanceStamp {
		return clientOutcome, clientReason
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
		return provenanceSkip, ""
	}
	if getErr := probeClient.Get(ctx, client.ObjectKey{Name: resourceName, Namespace: executionNamespace}, probe); getErr != nil {
		if apierrors.IsNotFound(getErr) {
			return provenanceNoStamp, ""
		}
		return provenanceStamp, "ProbeFailedAtStartup"
	}
	return provenanceStamp, "BackendFoundAtStartup"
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

// stampProvenanceUnknown idempotently stamps the condition through the
// status subresource with conflict retry: re-get, re-check evidence (an
// old-version controller may still be dispatching during a rolling
// upgrade), then write.
func stampProvenanceUnknown(ctx context.Context, directClient client.Client, listWFE *workflowexecutionv1alpha1.WorkflowExecution, reason string) error {
	key := types.NamespacedName{Namespace: listWFE.Namespace, Name: listWFE.Name}
	var lastErr error
	for attempt := 0; attempt < 6; attempt++ {
		fresh := &workflowexecutionv1alpha1.WorkflowExecution{}
		if err := directClient.Get(ctx, key, fresh); err != nil {
			lastErr = err
			if !apierrors.IsConflict(err) {
				return err
			}
			continue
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
		if err := directClient.Status().Update(ctx, fresh); err != nil {
			lastErr = err
			if !apierrors.IsConflict(err) {
				return err
			}
			continue
		}
		return nil
	}
	return lastErr
}
