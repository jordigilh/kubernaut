package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/launcher"
	"github.com/jordigilh/kubernaut/pkg/remediationapprovalrequest"
	"github.com/jordigilh/kubernaut/pkg/remediationrequest"
)

// AuditableInput is an opt-in interface that tool argument types can implement
// to enrich audit events with resource-specific context (e.g., namespace, resource name).
// Fields returned by AuditFields are merged into the audit event detail map on success.
type AuditableInput interface {
	AuditFields() map[string]string
}

// ClusterIDFromContext returns the server-side cluster identity attached to
// the active RR event bridge. Tool arguments may carry an ambient cluster hint
// for schema compatibility, but that hint is not an audit authority.
func ClusterIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	bridge := launcher.EventBridgeFromContext(ctx)
	if bridge == nil {
		return ""
	}
	if rrContext := bridge.RRContext(); rrContext != nil {
		return rrContext.ClusterID
	}
	return ""
}

// ErrNotFound indicates the requested resource was not found.
var ErrNotFound = errors.New("not found")

// ErrForbidden indicates the user does not have access.
var ErrForbidden = errors.New("access denied")

// ErrAlreadyTerminal indicates the resource is already in a terminal state.
var ErrAlreadyTerminal = errors.New("already in terminal state")

// ErrK8sUnavailable indicates the K8s cluster is not reachable.
var ErrK8sUnavailable = errors.New("kubernetes cluster is not available — contact your administrator")

// ErrInvalidInput indicates input validation failed (RFC 1123, empty fields, etc.).
var ErrInvalidInput = errors.New("invalid input")

// ErrStaleReview indicates the approval decision does not name the RAR
// instance and reviewed content the reviewer read (#2760, DD-AF-018). The wire
// layer reports it as a denial, not as a retryable error.
var ErrStaleReview = remediationapprovalrequest.ErrStaleReview

// ErrResourceNotManaged indicates the target resource is outside Kubernaut's
// management scope (ADR-053) — rejected before RR/session creation
// (#2025, main-tracking clone of #2022).
var ErrResourceNotManaged = errors.New("resource not managed by kubernaut")

// ErrScopeUnavailable distinguishes missing scope authority from an observed
// unmanaged target. DD-FLEET-015: it must never prompt an opt-in label change.
var ErrScopeUnavailable = errors.New("scope validation unavailable")

// maxToolOutputBytes is the maximum serialized output size for tool results.
// Matches the 16KB threshold used by session.MaxToolResultBytes for
// in-memory session size safety.
const maxToolOutputBytes = 16384

// ParseRRID resolves rr_id to namespace and name. The rr_id is always a plain
// resource name (no namespace prefix). If rr_id is empty, the explicit
// namespace and name arguments are used as fallback.
func ParseRRID(rrID, namespace, name string) (ns, n string, err error) {
	if rrID != "" {
		return namespace, rrID, nil
	}
	if name == "" {
		return "", "", fmt.Errorf("name is required when rr_id is not provided")
	}
	return namespace, name, nil
}

// ParseRARID resolves rar_id to namespace and name. The rar_id is always a
// plain resource name (no namespace prefix) — per ADR-057, every RAR lives in
// the controller namespace, so the namespace always comes from the injected
// argument, never from rar_id content (#1959). If rarID is empty, the
// explicit namespace and name arguments are used as fallback.
func ParseRARID(rarID, namespace, name string) (ns, n string, err error) {
	if rarID != "" {
		return namespace, rarID, nil
	}
	if name == "" {
		return "", "", fmt.Errorf("name is required when rar_id is not provided")
	}
	return namespace, name, nil
}

// ToUserFriendlyError translates K8s API errors into user-friendly messages.
// Internal details (namespace paths, resource versions, field paths) are not exposed.
func ToUserFriendlyError(err error) error {
	if err == nil {
		return nil
	}

	var statusErr *k8serrors.StatusError
	if errors.As(err, &statusErr) {
		switch statusErr.ErrStatus.Code {
		case http.StatusForbidden:
			return fmt.Errorf("%w: %s", ErrForbidden, buildForbiddenMsg(statusErr.ErrStatus.Message))
		case http.StatusNotFound:
			return fmt.Errorf("%w: the requested resource does not exist", ErrNotFound)
		case http.StatusConflict:
			return fmt.Errorf("operation conflict — the resource was modified concurrently, please retry")
		default:
			return fmt.Errorf("operation failed (code %d): the server could not process the request", statusErr.ErrStatus.Code)
		}
	}
	return err
}

func buildForbiddenMsg(msg string) string {
	parts := strings.SplitN(msg, "cannot", 2)
	if len(parts) == 2 {
		action := strings.TrimSpace(parts[1])
		if idx := strings.Index(action, "in API group"); idx > 0 {
			action = strings.TrimSpace(action[:idx])
		}
		return fmt.Sprintf("you lack access to %s -- contact your cluster administrator for RBAC permissions", action)
	}
	return "you lack access to this resource -- contact your cluster administrator for RBAC permissions"
}

// newlyCreatedRRContext builds the EventBridge RRContext seeded immediately
// after a new RemediationRequest is created (#1409, #1423). It is shared by
// the three create-path tools (kubernaut_investigate_alert, kubernaut_remediate,
// kubernaut_investigate's create branch), which previously each constructed
// an identical launcher.RRContext literal inline. Phase is always
// "Investigating" here since this only runs immediately after a fresh
// creation — the takeover (rr_id-only) path has its own distinct source
// (a fetched RemediationRequest, not a CreateRRResult) and is not a
// candidate for this helper.
func newlyCreatedRRContext(rrID, namespace, kind, name, alertName, clusterID, specSignalName string) *launcher.RRContext {
	return &launcher.RRContext{
		RRID:      rrID,
		Namespace: namespace,
		Kind:      kind,
		Target:    remediationrequest.FormatResourceDisplay(kind, name),
		AlertName: alertName,
		Phase:     "Investigating",
		ClusterID: clusterID,
		// #1414: spec.signalName as returned by HandleCreateRR. Empty on a
		// dedup hit, where it is not read from the existing RR.
		SignalName: specSignalName,
	}
}

// IsTerminalPhase returns true if the given RR phase is terminal.
func IsTerminalPhase(phase string) bool {
	switch phase {
	case "Completed", "Failed", "Cancelled", "TimedOut", "Skipped":
		return true
	}
	return false
}

// TrimSliceToFit removes trailing elements from a slice until its JSON
// serialization fits within maxToolOutputBytes, returning the trimmed slice
// and whether any trimming occurred. The marshal function should serialize
// the slice to JSON bytes.
func TrimSliceToFit[T any](items []T) ([]T, bool) {
	output, err := json.Marshal(items)
	if err != nil {
		return items, false
	}
	if len(output) <= maxToolOutputBytes {
		return items, false
	}
	for len(items) > 1 {
		items = items[:len(items)-1]
		output, err = json.Marshal(items)
		if err != nil || len(output) <= maxToolOutputBytes {
			break
		}
	}
	return items, true
}
