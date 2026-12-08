package tools

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
	sharedK8s "github.com/jordigilh/kubernaut/pkg/shared/k8s"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

// ClusterLister lists the IDs of known fleet clusters for scope-refusal
// messaging when a target carries no cluster attribution (#2362). Satisfied
// structurally by registry.ClusterRegistry (List method) with no adapter;
// fakes implement one method. Nil-safe: a nil lister behaves as no known
// remotes (legacy message).
type ClusterLister interface {
	List() []registry.ClusterInfo
}

type restMapperContextKey struct{}

// ContextWithRESTMapper returns a new context carrying the given RESTMapper.
func ContextWithRESTMapper(ctx context.Context, mapper meta.RESTMapper) context.Context {
	if mapper == nil {
		return ctx
	}
	return context.WithValue(ctx, restMapperContextKey{}, mapper)
}

// RESTMapperFromContext extracts the RESTMapper stored in ctx, or nil if none.
func RESTMapperFromContext(ctx context.Context) meta.RESTMapper {
	v, _ := ctx.Value(restMapperContextKey{}).(meta.RESTMapper)
	return v
}

// checkRRScope validates that target is within Kubernaut's management scope
// (ADR-053/ADR-068) before HandleInvestigateAlert, HandleRemediate, or
// HandleInvestigationMCPWithRegistry create an RR — closing the gap where
// this was previously only caught downstream by RO's CheckUnmanagedResource,
// after an RR (and, for interactive tools, an InvestigationSession) had
// already been wastefully created (#2025, main clone of #2022; ADR-053
// Addendum "Point 3"). target is passed as a scope.ResourceIdentity
// (rather than four separate positional strings) to stay within this
// package's argument-count convention (revive argument-limit) and because
// it is exactly the shape checker.Check already expects.
//
// A nil checker means management scope cannot be verified. RR creation fails
// closed in that case; callers must never create a RemediationRequest without
// proving that its target is managed by Kubernaut.
//
// DD-FLEET-015: only verified managed permits creation. Verified unmanaged
// carries existing opt-in guidance; all other states, protocol failures and
// execution errors return ErrScopeUnavailable without label-change advice.
//
// On rejection, the message mirrors RO's exact wording (blocking.go) so an
// agent gets identical guidance whether rejected here (fail-fast) or
// downstream by RO (temporal-drift re-check), and an EventRRScopeRejected
// audit event is emitted (AU-3/AU-12) when auditor is non-nil.
//
// lister names known fleet clusters for the unattributed-refusal message
// (#2362). Nil-safe: a nil lister (fleet disabled, single cluster) preserves
// the legacy message byte-for-byte -- with no remotes, local is the only
// possible cluster and there is nothing to disambiguate.
// scopeRetry is the #2787 bounded retry policy for Retryable scope
// results: three attempts with a short backoff, covering the fleet
// registry's retire->re-LIST->install window (its designed rotation is
// 5:01; the invalid slice inside it is far shorter, so a fresh attempt
// typically observes the re-installed view within the first retry).
const (
	scopeRetryAttempts = 3
	scopeRetryBackoff  = 750 * time.Millisecond
)

// checkRRScopeWithRetry runs checker.Check, retrying while the result is
// non-verified AND Retryable (cluster_unknown during a registry rotation
// window). The first non-retryable outcome — verified, invalid, or a hard
// error — returns immediately. The last attempt's result is returned
// as-is so the caller's fail-closed path records the final reason.
func checkRRScopeWithRetry(ctx context.Context, checker scope.ScopeChecker, target scope.ResourceIdentity) (scope.ScopeResult, error) {
	var result scope.ScopeResult
	var err error
	for attempt := 1; attempt <= scopeRetryAttempts; attempt++ {
		result, err = checker.Check(ctx, target)
		if err != nil {
			return result, err
		}
		verified := result.State == scope.ScopeVerifiedManaged || result.State == scope.ScopeVerifiedUnmanaged
		if verified || !result.Retryable {
			return result, nil
		}
		if attempt == scopeRetryAttempts {
			return result, nil
		}
		logr.FromContextOrDiscard(ctx).Info("scope check retryable, retrying after backoff",
			"cluster", target.ClusterID, "namespace", target.Namespace, "kind", target.Kind, "name", target.Name,
			"scope_reason", result.Reason, "attempt", attempt, "max_attempts", scopeRetryAttempts)
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(scopeRetryBackoff):
		}
	}
	return result, nil
}

// CheckRRScopeForTest exposes the #2787 retry policy for unit-tier specs
// (the internal checkRRScope path requires the full ToolDeps surface).
func CheckRRScopeForTest(ctx context.Context, checker scope.ScopeChecker, target scope.ResourceIdentity) (scope.ScopeResult, error) {
	return checkRRScopeWithRetry(ctx, checker, target)
}

// ScopeRejectedReasonForTest exposes scopeRejectedReason for unit-tier
// assertion of the typed-discriminator contract.
func ScopeRejectedReasonForTest(result scope.ScopeResult, err error) string {
	return scopeRejectedReason(result, err)
}

// scopeRejectedReason surfaces the checker's typed failure reason in the
// audit event and error detail (#2787): the checker's instant-fail branches
// carry distinct Reasons (missing_cluster_attribution, cluster_unknown,
// registry_unhealthy) that were previously collapsed into the generic
// "scope validation unavailable", making the failure class undiagnosable
// from artifacts alone — three weeks of this family were judged flake
// partly because the discriminator was invisible.
func scopeRejectedReason(result scope.ScopeResult, err error) string {
	if result.Reason != "" {
		return result.Reason
	}
	if err != nil {
		return "remote_scope_failed"
	}
	return "scope validation unavailable"
}

func checkRRScope(ctx context.Context, checker scope.ScopeChecker, auditor audit.Emitter, username string, target scope.ResourceIdentity, lister ClusterLister) error {
	// #2792: log the target's actual cluster identity. An empty ClusterID is
	// the CRD contract for the hub cluster; label it explicitly instead of
	// fabricating the hub-local sentinel as if it were a fleet identity.
	clusterCtx := target.ClusterID
	if clusterCtx == "" {
		clusterCtx = "hub (empty cluster id)"
	}

	if checker == nil {
		detail := map[string]string{
			"namespace": target.Namespace,
			"kind":      target.Kind,
			"name":      target.Name,
			"reason":    "scope checker unavailable",
		}
		logr.FromContextOrDiscard(ctx).Error(nil, "scope validation unavailable — rejecting RR creation (fail-closed)",
			"cluster", clusterCtx, "namespace", target.Namespace, "kind", target.Kind, "name", target.Name)
		emitScopeRejected(ctx, auditor, username, target, detail)
		return fmt.Errorf("%w; refusing to create a remediation request", ErrScopeUnavailable)
	}

	// #2787 / #2660 n5 pattern extended to the AF-local lane: a Retryable
	// scope result (cluster_unknown against a briefly-invalid registry view
	// during the fleet watch's designed 5-minute rotation, or a transient
	// registry-view miss) is retried with a bounded backoff before failing
	// closed. The registry retires and re-installs on a 5:01 cadence by
	// design (defaultResyncPeriod), so a Retryable rejection is expected to
	// clear within one rotation window. Non-retryable results (ScopeInvalid:
	// missing_cluster_attribution, unmanaged) fail closed immediately — a
	// request defect must surface loudly, not be retried into noise.
	result, err := checkRRScopeWithRetry(ctx, checker, target)
	if err == nil {
		err = result.Validate()
	}
	if err != nil {
		logr.FromContextOrDiscard(ctx).Error(err, "scope validation failed — rejecting RR creation (fail-closed)",
			"cluster", clusterCtx, "namespace", target.Namespace, "kind", target.Kind, "name", target.Name)
		// #2592: a missing/malformed target identity is a request defect, not
		// an unmanaged resource — the message must point at api_version, not
		// at resource labels (mirrors RO's CheckUnmanagedResource branch).
		if errors.Is(err, scope.ErrInvalidIdentity) {
			detail := map[string]string{
				"namespace": target.Namespace,
				"kind":      target.Kind,
				"name":      target.Name,
				"reason":    "invalid_target_identity",
			}
			message := fmt.Sprintf("Target resource identity for %s/%s/%s (cluster=%s) is missing or invalid: %v. "+
				"Provide api_version (e.g. \"apps/v1\") for the target resource; identity is never inferred from Kind.",
				target.Namespace, target.Kind, target.Name, clusterCtx, err)
			emitScopeRejected(ctx, auditor, username, target, detail)
			return fmt.Errorf("%w: %s", ErrInvalidInput, message)
		}
	}
	if err == nil && result.State == scope.ScopeVerifiedManaged {
		return nil
	}
	if err != nil || result.State != scope.ScopeVerifiedUnmanaged {
		// #2787 instrumentation: the checker's instant-fail branches
		// (missing_cluster_attribution, cluster_unknown, remote failures)
		// return non-verified states with a nil error, so this path
		// previously emitted NO log at all — three verification rounds
		// misread the resulting silence. Record the typed reason,
		// provenance, and retryability so the failure class is diagnosable
		// from AF's log alone (AU-3).
		logr.FromContextOrDiscard(ctx).Error(err, "scope validation rejected RR creation (fail-closed)",
			"cluster", clusterCtx, "namespace", target.Namespace, "kind", target.Kind, "name", target.Name,
			"scope_state", string(result.State), "scope_reason", result.Reason,
			"scope_provenance", string(result.Provenance), "scope_retryable", result.Retryable)
		emitScopeRejected(ctx, auditor, username, target, map[string]string{
			"namespace": target.Namespace, "kind": target.Kind, "name": target.Name,
			"reason": scopeRejectedReason(result, err),
		})
		return fmt.Errorf("%w; refusing to create a remediation request", ErrScopeUnavailable)
	}

	detail := map[string]string{
		"namespace": target.Namespace,
		"kind":      target.Kind,
		"name":      target.Name,
	}
	if target.ClusterID == "" {
		if ids := knownRemoteClusterIDs(lister); len(ids) > 0 {
			detail["candidate_clusters"] = strings.Join(ids, ",")
			message := fmt.Sprintf("Resource %s/%s/%s has no cluster attribution; cannot determine "+
				"which of [local hub, %s] it belongs to. Specify cluster_id (e.g. from the alert's "+
				"cluster label); not acting.", target.Namespace, target.Kind, target.Name,
				strings.Join(ids, ", "))
			emitScopeRejected(ctx, auditor, username, target, detail)
			return fmt.Errorf("%w: %s", ErrResourceNotManaged, message)
		}
	}

	message := fmt.Sprintf("Resource %s/%s/%s (cluster=%s) not managed by Kubernaut. "+
		"Add label kubernaut.ai/managed=true to namespace or resource.", target.Namespace, target.Kind, target.Name, clusterCtx)

	emitScopeRejected(ctx, auditor, username, target, detail)
	return fmt.Errorf("%w: %s", ErrResourceNotManaged, message)
}

// knownRemoteClusterIDs returns the sorted IDs of fleet clusters known to
// lister, or nil when lister is nil or knows none. Sorted for deterministic
// refusal messages.
func knownRemoteClusterIDs(lister ClusterLister) []string {
	if lister == nil {
		return nil
	}
	var ids []string
	for _, ci := range lister.List() {
		if ci.ID != "" {
			ids = append(ids, ci.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

func emitScopeRejected(ctx context.Context, auditor audit.Emitter, username string, target scope.ResourceIdentity, detail map[string]string) {
	if auditor == nil {
		// No emitter to record the refusal -- fail LOUD rather than silent:
		// audit traces are not optional, so an unaudited denial is logged at
		// error level with the full refusal context. (Deliberately not a
		// behavior change: nil-auditor nil-safe convention is pervasive
		// across the tool layer and production always wires a real emitter;
		// fail-closed denial itself never depends on the auditor.)
		logr.FromContextOrDiscard(ctx).Error(nil, "scope refusal emitted without auditor -- no audit trace recorded",
			"user", username, "namespace", target.Namespace, "kind", target.Kind,
			"name", target.Name, "cluster", target.ClusterID, "detail", detail)
		return
	}
	auditor.Emit(ctx, &audit.Event{
		Type:      audit.EventRRScopeRejected,
		UserID:    username,
		ClusterID: target.ClusterID,
		Detail:    detail,
	})
}

// ResolveEffectiveNamespace returns the namespace to use for a Kubernetes API
// call. When the RESTMapper confirms the kind is cluster-scoped and a namespace
// was provided (e.g., by the LLM), the namespace is stripped (returns "") and a
// warning is logged (AU-3). When no mapper is available or lookup fails, the
// original namespace is returned unchanged (fail-open).
func ResolveEffectiveNamespace(mapper meta.RESTMapper, kind, namespace string, logger logr.Logger) string {
	if mapper == nil || namespace == "" {
		return namespace
	}
	gvk, err := sharedK8s.ResolveGVKForKind(mapper, kind)
	if err != nil {
		return namespace
	}
	mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return namespace
	}
	if mapping.Scope.Name() != meta.RESTScopeNameNamespace {
		if logger.Enabled() {
			logger.Info("stripping namespace for cluster-scoped resource",
				"kind", kind,
				"apiVersion", gvk.GroupVersion().String(),
				"stripped_namespace", namespace,
			)
		}
		return ""
	}
	return namespace
}
