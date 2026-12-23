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

// RAREvidenceAuditFields returns the audit identity fields for the
// evidence-read tool from its addressing arguments (AU-3/CC7.2). Shared by
// the typed AuditableInput (MCP path) and the A2A callback's untyped input
// map, so both paths record the same read subject. The fingerprint follows
// the #2749 non-echo rule — a sha256 over the requested RAR identity, never
// a raw correlation id.
func RAREvidenceAuditFields(rarID, name string) map[string]string {
	resourceName := rarID
	if resourceName == "" {
		resourceName = name
	}
	fields := map[string]string{}
	if resourceName != "" {
		fields["resource_name"] = resourceName
		sum := sha256.Sum256([]byte("rar-evidence:" + resourceName))
		fields["correlation_fingerprint"] = "sha256:" + hex.EncodeToString(sum[:])
	}
	return fields
}

// AuditFields implements AuditableInput (AU-3/CC7.2): the read trail records
// which RAR's evidence was requested. AuditFields runs pre-resolution (the
// bridge lifts it from the raw args), so the fingerprint covers the requested
// RAR identity — see RAREvidenceAuditFields.
func (a ListApprovalRequestEvidenceArgs) AuditFields() map[string]string {
	return RAREvidenceAuditFields(a.RARID, a.Name)
}

// ResolvedCorrelationResult is implemented by tool results that resolve a
// remediation correlation server-side after the addressing arguments are
// consumed (#2808). The MCP bridge's post-resolution audit seam lifts the
// resolved correlation from the typed result and fingerprints it (AU-12):
// pre-resolution AuditableInput fields can only fingerprint the requested
// identity, so a retargeted RAR's reads would otherwise be indistinguishable.
type ResolvedCorrelationResult interface {
	// ResolvedCorrelation returns the server-resolved remediation
	// correlation for the operation, or empty when nothing was resolved
	// (terminal not_found/unavailable states resolve no correlation).
	ResolvedCorrelation() string
}

// ResolvedCorrelation implements ResolvedCorrelationResult (#2808): the
// server-resolved remediation correlation the read targeted, derived from the
// RAR's RemediationRequestRef. Retained even when the DS serves no events
// (partial/unavailable envelopes — the read still addressed this correlation).
// Empty for terminal states that resolved nothing.
func (r ListApprovalRequestEvidenceResult) ResolvedCorrelation() string {
	return r.CorrelationID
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
	query, err := validateRAREvidenceArgs(args)
	if err != nil {
		return ListApprovalRequestEvidenceResult{}, err
	}
	if client == nil || dsClient == nil {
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
		// (CONTRACT §4) and is set by rarEvidenceFinalize below.
		Truncated: false,
		Paging: RAREvidencePaging{
			Total:   page.Paging.Total,
			Limit:   query.Limit,
			Offset:  query.Offset,
			HasMore: page.Paging.HasMore,
		},
		Events: rarEvidenceRedactFollowup(page.Events),
	}
	if result.Events == nil {
		result.Events = []auditlifecycle.Event{}
	}

	// Byte-trim and cursor are finalized atomically (CONTRACT §4/F1): every
	// size measurement includes the final next_cursor and partial-state
	// flags, so the shipped serialization always fits the tool-output cap —
	// measuring before adding the cursor could ship past it (review finding).
	rarEvidenceFinalize(&result, query.Offset)
	return result, nil
}

// rarEvidenceRedactFollowup strips the #2899 follow-up transcript columns
// from the shared #2749 projection before the events cross the RAR
// evidence wire. Those columns are Console audit-grant content (l3-audit,
// AU-2/AU-3 CC7.2 parity): serving them here would widen the disclosure
// under the narrower remediation-approver grant alone (AC-6) and let a
// Console-sized Q&A event exceed the 16 KB tool-output budget
// (CodeRabbit PR #2913, architecture findings 1 and 3). The frozen #2761
// v1.0 event field allowlist is unchanged; the refusal/disposal reason
// already rides the shared Reason column.
func rarEvidenceRedactFollowup(events []auditlifecycle.Event) []auditlifecycle.Event {
	for i := range events {
		events[i].Question = ""
		events[i].Answer = ""
		events[i].ContextAsOf = ""
		events[i].McpSessionID = ""
		events[i].TerminalPhase = ""
		events[i].BoundPrincipal = ""
		events[i].RequestedRRID = ""
		events[i].RefusalCorrelation = ""
		events[i].FollowupExchangeID = ""
	}
	return events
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

// rarEvidenceFinalize applies the CONTRACT §4 wire signals and the 16 KB
// byte-trim atomically. The trim drops the oldest (tail) events until the
// serialized result fits maxToolOutputBytes, keeping at least one event
// (trimResultToFit precedent) so a single oversized event is served, never an
// empty trimmed page. A trim marks the page truncated and partial: the served
// page is an honest subset, never a complete one.
//
// The uniform cursor rule — next_cursor = offset + len(served) whenever
// has_more || truncated — is applied BEFORE every size measurement: the
// cursor bytes are part of the final wire shape, so a result measured without
// them could ship past the cap once they are added (adversarial review
// finding 2; the A2A session trimmer would then stub the whole envelope and
// strand the cursor).
func rarEvidenceFinalize(result *ListApprovalRequestEvidenceResult, offset int) {
	setCursor := func() {
		if result.Paging.HasMore || result.Truncated {
			result.Paging.NextCursor = strconv.Itoa(offset + len(result.Events))
			return
		}
		result.Paging.NextCursor = ""
	}

	setCursor()
	encoded, err := json.Marshal(result)
	if err != nil || len(encoded) <= maxToolOutputBytes {
		return
	}

	result.Truncated = true
	result.State = string(inventory.StatePartial)
	result.Completeness = string(inventory.CompletenessPartial)
	for {
		setCursor()
		encoded, err = json.Marshal(result)
		if err != nil || len(encoded) <= maxToolOutputBytes || len(result.Events) <= 1 {
			return
		}
		result.Events = result.Events[:len(result.Events)-1]
	}
}

// NewListApprovalRequestEvidenceTool creates the
// kubernaut_list_approval_request_evidence tool.
func NewListApprovalRequestEvidenceTool(client crclient.Client, dsClient ds.Client, controllerNS string) (tool.Tool, error) {
	return functiontool.New(functiontool.Config{
		// The tool name is a string literal (not a shared const) on purpose:
		// the RBAC roles-matrix scanner (test/infrastructure/rbacdocs/
		// roles_registry.go) collects production tool names by AST-scanning
		// for literal `Name:` values; an Ident here would silently drop the
		// tool from the authorizable registry (UT-INFRA-RBAC-003).
		Name:        "kubernaut_list_approval_request_evidence",
		Description: "List the typed, redacted audit evidence for a remediation approval request's owning remediation (paged; pass next_cursor to page). Read-only review evidence; it does not affect approvals.",
	}, func(ctx agent.Context, args ListApprovalRequestEvidenceArgs) (ListApprovalRequestEvidenceResult, error) {
		args.Namespace = controllerNS
		return HandleListApprovalRequestEvidence(ctx, client, dsClient, args)
	})
}
