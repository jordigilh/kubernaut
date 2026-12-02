// Package workflowread implements the authenticated, read-only Console
// workflow-catalog projection described by issue #2751 and DD-AF-018's
// console read pattern. The catalog source is the etcd RemediationWorkflow
// and ActionType CRDs (DD-WORKFLOW-018); DataStorage's retired workflow
// REST API is not consulted.
package workflowread

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"

	atv1alpha1 "github.com/jordigilh/kubernaut/api/actiontype/v1alpha1"
	rwv1alpha1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

const (
	// workflowListCapability is the named SAR capability for catalog list reads.
	workflowListCapability = "kubernaut_list_workflows"
	// workflowGetCapability is the named SAR capability for exact-version reads.
	workflowGetCapability = "kubernaut_get_workflow"

	// DefaultLimit is the page size applied when no limit is requested.
	DefaultLimit = 100
	// MaxLimit bounds one catalog page.
	MaxLimit = 500

	// DefaultOperationTimeout bounds one catalog read.
	DefaultOperationTimeout = 15 * time.Second
)

// Config contains startup-only workflow projection settings.
type Config struct {
	// Limit is the default page size; zero selects DefaultLimit.
	Limit int
	// OperationTimeout bounds one source read; zero selects DefaultOperationTimeout.
	OperationTimeout time.Duration
}

// Dependencies are the narrow source, authorization, and audit seams.
type Dependencies struct {
	Source     Source
	Authorizer Authorizer
	Auditor    audit.Emitter
	Logger     logr.Logger
}

// Source is the sanitized catalog source contract. Implementations must
// return only RemediationWorkflow and ActionType CRD records and must not
// expose arbitrary Kubernetes objects.
type Source interface {
	// ListWorkflows returns every RemediationWorkflow record across all
	// namespaces, unordered.
	ListWorkflows(ctx context.Context) ([]rwv1alpha1.RemediationWorkflow, error)
	// ListActionTypes returns every ActionType record across all namespaces.
	ListActionTypes(ctx context.Context) ([]atv1alpha1.ActionType, error)
}

// Authorizer checks the named Console read capability SARs.
type Authorizer interface {
	Check(ctx context.Context, user string, groups []string, capability string) (bool, error)
}

// WorkflowSummary is one stored workflow version record. Only stored fields
// are projected; absent optional fields are omitted, never synthesized.
type WorkflowSummary struct {
	// ID is the deterministic content-hash UUID (status.workflowId).
	ID string `json:"id"`
	// Version is the exact semantic version (spec.version).
	Version string `json:"version"`
	// Name is the CRD metadata.name.
	Name string `json:"name"`
	// Description is spec.description.what.
	Description string `json:"description,omitempty"`
	// Applicability is spec.description.whenToUse.
	Applicability string `json:"applicability,omitempty"`
	// ActionType is the workflow's single action type with its description
	// resolved from the ActionType CR when present.
	ActionType ActionTypeRef `json:"actionType"`
	// Status is the authoritative publication/lifecycle label
	// (status.catalogStatus), not health.
	Status string `json:"status,omitempty"`
	// CreatedAt is metadata.creationTimestamp, immutable for a given ID
	// because content changes produce a new CR and a new content-hash ID.
	CreatedAt *time.Time `json:"createdAt,omitempty"`
	// RegisteredAt is status.registeredAt.
	RegisteredAt *time.Time `json:"registeredAt,omitempty"`
}

// WorkflowDetail adds the remaining stored description fields to the summary.
type WorkflowDetail struct {
	WorkflowSummary `json:",inline"`
	// WhenNotToUse is spec.description.whenNotToUse.
	WhenNotToUse string `json:"whenNotToUse,omitempty"`
	// Preconditions is spec.description.preconditions.
	Preconditions string `json:"preconditions,omitempty"`
}

// ActionTypeRef names the workflow's single action type.
type ActionTypeRef struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// WorkflowListPage is the typed, sanitized catalog list response. Items is
// always emitted (empty array for an empty page): the console's fail-closed
// adapter requires the items array to be present and classifies its absence
// as a contract mismatch, not an empty catalog (#2751/console #211).
type WorkflowListPage struct {
	State        inventory.State             `json:"state"`
	ObservedAt   time.Time                   `json:"observedAt"`
	Completeness inventory.CompletenessState `json:"completeness"`
	Items        []WorkflowSummary           `json:"items"`
	NextCursor   string                      `json:"nextCursor,omitempty"`
}

// WorkflowDetailPage is the typed, sanitized exact-version response.
type WorkflowDetailPage struct {
	State      inventory.State `json:"state"`
	ObservedAt time.Time       `json:"observedAt"`
	Workflow   *WorkflowDetail `json:"workflow,omitempty"`
}

// Filters are the validated v1 server-side catalog filters.
type Filters struct {
	Status     string
	ActionType string
	Limit      int
	Cursor     string
}

// StateError carries a safe wire state while retaining an internal cause.
type StateError struct {
	State inventory.State
	Err   error
}

func (e *StateError) Error() string {
	if e == nil || e.Err == nil {
		return string(e.State)
	}
	return fmt.Sprintf("%s: %v", e.State, e.Err)
}

func (e *StateError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// StateOf returns a bounded read state for handler classification.
func StateOf(err error) inventory.State {
	var stateErr *StateError
	if errors.As(err, &stateErr) && stateErr != nil {
		return stateErr.State
	}
	return inventory.StateUnavailable
}

func stateError(state inventory.State, err error) error {
	if err == nil {
		err = errors.New(string(state))
	}
	return &StateError{State: state, Err: err}
}
