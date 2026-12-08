package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/validate"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// ────────────────────────────────────────────────────────────────────────────
// kubernaut_list_approval_request_evidence (#2761, DD-AF-020)
//
// Typed, paged, redacted RAR-scoped review-evidence read for the approval
// reviewer. Contract: docs/tests/2761/CONTRACT.md (FROZEN v1.0). The RAR is
// addressed by name; the audit correlation is derived server-side from
// Spec.RemediationRequestRef.Name; the projection reuses the #2749
// audit-lifecycle core (single redaction/sanitization source of truth).
// Read-only: this tool neither emits nor consumes review_token (#2760 /
// DD-AF-018) and never gates a decision.
// ────────────────────────────────────────────────────────────────────────────

const (
	// rarEvidenceDefaultPageLimit is the default event page size (CONTRACT §2:
	// the 16 KB tool-output cap governs; console-confirmed 2026-12-07).
	rarEvidenceDefaultPageLimit = 25
	// rarEvidenceMaxPageLimit bounds the event page size (CONTRACT §2).
	rarEvidenceMaxPageLimit = 50
)

// ListApprovalRequestEvidenceArgs defines the input for
// kubernaut_list_approval_request_evidence.
type ListApprovalRequestEvidenceArgs struct {
	// Namespace is injected from the controller namespace (ADR-057), never
	// client-supplied.
	Namespace string `json:"-"`
	// RARID is the bare RAR name shorthand; it wins over Name (ParseRARID).
	RARID  string `json:"rar_id,omitempty"`
	Name   string `json:"name,omitempty"`
	Limit  int    `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

// AuditFields implements AuditableInput (AU-3/CC7.2): the read trail records
// which RAR's evidence was requested. The correlation fingerprint follows the
// #2749 non-echo rule — a sha256 over the requested RAR identity, never a raw
// correlation id (AuditFields runs pre-resolution, on the raw args).
func (a ListApprovalRequestEvidenceArgs) AuditFields() map[string]string {
	resourceName := a.RARID
	if resourceName == "" {
		resourceName = a.Name
	}
	fields := map[string]string{}
	if resourceName != "" {
		fields["resource_name"] = resourceName
		sum := sha256.Sum256([]byte("rar-evidence:" + resourceName))
		fields["correlation_fingerprint"] = "sha256:" + hex.EncodeToString(sum[:])
	}
	return fields
}

// RAREvidencePaging carries the honest paging signals (CONTRACT §4):
// next_cursor = offset + len(events_served) whenever has_more || truncated —
// never offset + limit, so a byte-trimmed or short page never skips events.
type RAREvidencePaging struct {
	Total      int    `json:"total"`
	Limit      int    `json:"limit"`
	Offset     int    `json:"offset"`
	HasMore    bool   `json:"has_more"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// ListApprovalRequestEvidenceResult is the typed output of
// kubernaut_list_approval_request_evidence. State enums mirror the #2749
// vocabulary; forbidden is absent by design — SAR denial is guard-level
// rejection, never a response state (CONTRACT §4/§7).
type ListApprovalRequestEvidenceResult struct {
	RARName       string                 `json:"rar_name"`
	CorrelationID string                 `json:"correlation_id"`
	CaseID        string                 `json:"case_id"`
	State         string                 `json:"state"`
	Completeness  string                 `json:"completeness"`
	Truncated     bool                   `json:"truncated"`
	Paging        RAREvidencePaging      `json:"paging"`
	Events        []auditlifecycle.Event `json:"events"`
}

// rarEvidenceQuery is the validated, resolved form of the tool arguments.
type rarEvidenceQuery struct {
	Namespace string
	Name      string
	Limit     int
	Offset    int
}

// validateRAREvidenceArgs applies the SI-10 contract (CONTRACT §2): RAR
// addressing via ParseRARID (rar_id wins), namespace/resource-name
// validation, limit 1-50 default 25, and the shared opaque-cursor validator.
func validateRAREvidenceArgs(args ListApprovalRequestEvidenceArgs) (rarEvidenceQuery, error) {
	if args.Namespace == "" {
		return rarEvidenceQuery{}, fmt.Errorf("%w: namespace is required", ErrInvalidInput)
	}
	ns, name, err := ParseRARID(args.RARID, args.Namespace, args.Name)
	if err != nil {
		return rarEvidenceQuery{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if err := validate.Namespace(ns); err != nil {
		return rarEvidenceQuery{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if err := validate.ResourceName(name); err != nil {
		return rarEvidenceQuery{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	limit := args.Limit
	if limit == 0 {
		limit = rarEvidenceDefaultPageLimit
	}
	if limit < 1 || limit > rarEvidenceMaxPageLimit {
		return rarEvidenceQuery{}, fmt.Errorf("%w: limit must be between 1 and %d", ErrInvalidInput, rarEvidenceMaxPageLimit)
	}
	offset := 0
	if args.Cursor != "" {
		offset, err = auditlifecycle.ValidateCursor(args.Cursor)
		if err != nil {
			return rarEvidenceQuery{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
		}
	}
	return rarEvidenceQuery{Namespace: ns, Name: name, Limit: limit, Offset: offset}, nil
}

// HandleListApprovalRequestEvidence implements the tool logic. Read-state
// branches (CONTRACT §5) return the typed envelope with their state; invalid
// arguments return ErrInvalidInput (client-error channel, consistent with
// sibling tools).
func HandleListApprovalRequestEvidence(ctx context.Context, client crclient.Client, dsClient ds.Client, args ListApprovalRequestEvidenceArgs) (ListApprovalRequestEvidenceResult, error) {
	if client == nil {
		return rarEvidenceUnavailable(""), nil
	}
	query, err := validateRAREvidenceArgs(args)
	if err != nil {
		return ListApprovalRequestEvidenceResult{}, err
	}
	if dsClient == nil {
		return rarEvidenceUnavailable(query.Name), nil
	}

	rar := &remediationv1.RemediationApprovalRequest{}
	if err := client.Get(ctx, crclient.ObjectKey{Namespace: query.Namespace, Name: query.Name}, rar); err != nil {
		if apierrors.IsNotFound(err) {
			return rarEvidenceState(query.Name, "", inventory.StateNotFound), nil
		}
		return rarEvidenceUnavailable(query.Name), nil
	}
	correlation := rar.Spec.RemediationRequestRef.Name
	if correlation == "" {
		return rarEvidenceState(query.Name, "", inventory.StateNotFound), nil
	}

	page, err := auditlifecycle.ReadPage(ctx, dsClient, correlation, query.Offset, query.Limit)
	if err != nil {
		result := rarEvidenceState(query.Name, correlation, auditlifecycle.StateOf(err))
		result.Paging = RAREvidencePaging{Total: page.Paging.Total, Limit: query.Limit, Offset: query.Offset}
		return result, nil
	}

	result := ListApprovalRequestEvidenceResult{
		RARName:       query.Name,
		CorrelationID: correlation,
		CaseID:        page.CaseID,
		State:         string(page.State),
		Completeness:  string(page.Completeness),
		// Truncated intentionally NOT copied from the #2749 Page (where it
		// duplicates has_more): on this wire truncated means byte-trim only
		// (CONTRACT §4) and is set by rarEvidenceFit below.
		Truncated: false,
		Paging: RAREvidencePaging{
			Total:   page.Paging.Total,
			Limit:   query.Limit,
			Offset:  query.Offset,
			HasMore: page.Paging.HasMore,
		},
		Events: page.Events,
	}
	if result.Events == nil {
		result.Events = []auditlifecycle.Event{}
	}

	// Byte-trim (CONTRACT §4/F1): drop the oldest (tail) events until the
	// serialized result fits the tool-output cap, keeping at least one event
	// so a single oversized event is served, never an empty trimmed page.
	rarEvidenceFit(&result)

	// Uniform cursor rule: offset + len(served) whenever more exists — a
	// byte-trimmed or short page therefore never skips events.
	if result.Paging.HasMore || result.Truncated {
		result.Paging.NextCursor = strconv.Itoa(query.Offset + len(result.Events))
	}
	return result, nil
}

// rarEvidenceState builds an event-less envelope for a terminal read state.
func rarEvidenceState(rarName, correlation string, state inventory.State) ListApprovalRequestEvidenceResult {
	return ListApprovalRequestEvidenceResult{
		RARName:       rarName,
		CorrelationID: correlation,
		State:         string(state),
		Completeness:  string(inventory.CompletenessComplete),
		Events:        []auditlifecycle.Event{},
	}
}

// rarEvidenceUnavailable is the fail-closed DS-unavailable envelope (state
// row 9 of CONTRACT §5).
func rarEvidenceUnavailable(rarName string) ListApprovalRequestEvidenceResult {
	return rarEvidenceState(rarName, "", inventory.StateUnavailable)
}

// rarEvidenceFit trims events from the tail (oldest, newest-first ordering)
// until the serialized result fits maxToolOutputBytes, keeping at least one
// event (trimResultToFit precedent). A trim marks the page truncated and
// partial: the served page is an honest subset, never a complete one.
func rarEvidenceFit(result *ListApprovalRequestEvidenceResult) {
	encoded, err := json.Marshal(result)
	if err != nil {
		return
	}
	if len(encoded) <= maxToolOutputBytes {
		return
	}
	for len(result.Events) > 1 {
		result.Events = result.Events[:len(result.Events)-1]
		encoded, err = json.Marshal(result)
		if err != nil {
			return
		}
		if len(encoded) <= maxToolOutputBytes {
			break
		}
	}
	result.Truncated = true
	result.State = string(inventory.StatePartial)
	result.Completeness = string(inventory.CompletenessPartial)
}

// NewListApprovalRequestEvidenceTool creates the
// kubernaut_list_approval_request_evidence tool.
func NewListApprovalRequestEvidenceTool(client crclient.Client, dsClient ds.Client, controllerNS string) (tool.Tool, error) {
	return functiontool.New(functiontool.Config{
		Name:        "kubernaut_list_approval_request_evidence",
		Description: "List the typed, redacted audit evidence for a remediation approval request's owning remediation (paged; pass next_cursor to page). Read-only review evidence; it does not affect approvals.",
	}, func(ctx agent.Context, args ListApprovalRequestEvidenceArgs) (ListApprovalRequestEvidenceResult, error) {
		args.Namespace = controllerNS
		return HandleListApprovalRequestEvidence(ctx, client, dsClient, args)
	})
}
