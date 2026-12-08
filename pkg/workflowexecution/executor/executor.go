/*
Copyright 2025 Jordi Gil.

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

// Package executor defines the Strategy pattern interface for workflow execution backends.
// Each execution engine (Tekton, K8s Job) implements this interface to handle the
// lifecycle of its execution resource (PipelineRun, Job).
//
// Authority: BR-WE-014 (Kubernetes Job Execution Backend)
// Design: Strategy pattern dispatch based on spec.executionEngine
package executor

import (
	"context"
	"errors"
	"fmt"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/datastorage/models"
)

// ErrExecutionIdentityMismatch indicates that the named execution resource
// belongs to a different workflow or has a different immutable template. It
// is terminal for the WFE: retrying would risk observing or adopting foreign
// execution state.
var ErrExecutionIdentityMismatch = errors.New("execution resource identity mismatch")

// ErrUnverifiedCollision marks a create-collision whose backing resource
// could not be VERIFIED — the post-AlreadyExists verification read could
// not be performed (NotFound from a lagging informer cache or a deletion
// race, or any other read error such as ServiceUnavailable; the create
// itself is a server write, so AlreadyExists is server truth the resource
// exists at that moment). It is joined with the original AlreadyExists
// error so both apierrors.IsAlreadyExists and
// errors.Is(_, ErrUnverifiedCollision) hold: the controller routes the
// collision into its collision lane (AlreadyExists class) and requeues it
// as unverified instead of terminal-marking (#2796, CodeRabbit 7A1GDJ
// rounds 5/6) — an unverified collision is never terminal evidence, and
// Unknown is reserved for a verified identity mismatch.
var ErrUnverifiedCollision = errors.New("execution resource collision could not be verified")

// CreateOptions carries optional configuration for execution resource creation.
// Using a struct allows adding new fields without breaking the interface.
// DD-WE-006: Dependencies are passed here, queried from DS by the reconciler.
type CreateOptions struct {
	Dependencies *models.WorkflowDependencies

	// RetainFailedExecutions disables backend-native cleanup that could remove
	// failed diagnostics before the controller retention deadline (BR-WE-019).
	RetainFailedExecutions bool

	// DeclaredParameterNames is the set of parameter names declared in the
	// workflow schema (from DS catalog). Used by executors to strip undeclared
	// parameters before injecting them into execution resources.
	// #243: Defense-in-depth parameter filtering.
	//   nil   → no schema available, no filtering (backward compatible)
	//   empty → schema exists but declares no params, strip all
	DeclaredParameterNames map[string]bool
}

// Warning represents a non-fatal issue detected during execution resource
// creation. The reconciler translates warnings into WFE conditions and K8s
// events so operators can observe them via kubectl.
type Warning struct {
	Type    string // Condition type, e.g. "TokenTTLInsufficient"
	Reason  string // Machine-readable reason, e.g. "TokenTTLShortened"
	Message string // Human-readable detail
}

// CreateResult is the return value of Executor.Create.
// Issue #501: Extended from a bare resource name string to carry optional
// warnings (e.g. token TTL shortened by the API server).
type CreateResult struct {
	ResourceName string
	Warnings     []Warning
}

// Executor defines the interface for workflow execution backends.
// Tekton, Job, and Ansible executors implement this interface.
//
// Lifecycle:
//  1. Create - Creates the execution resource in the execution namespace
//  2. GetStatus - Polls the execution resource for current status
//  3. Cleanup - Deletes the execution resource during WFE deletion
type Executor interface {
	// Create builds and creates the execution resource (PipelineRun, Job, or
	// AWX job) in the specified execution namespace. Returns a CreateResult
	// containing the resource name and any non-fatal warnings.
	//
	// Execution-resource identity is backend-specific. Tekton retains its
	// target-derived compatibility identity, while Job uses the immutable
	// RemediationRequest/WFE identity from JobExecutionResourceName (DD-WE-010).
	// Active-target locking is owned by RemediationOrchestrator (DD-RO-002), not
	// by assuming that every backend name is a target lock.
	//
	// DD-WE-006: opts.Dependencies carries schema-declared infrastructure dependencies
	// to be mounted as volumes (Job) or workspace bindings (Tekton).
	Create(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, namespace string, opts CreateOptions) (*CreateResult, error)

	// GetStatus retrieves the current status of the execution resource.
	// Returns an ExecutionResult that maps the backend-specific status to WFE phases.
	//
	// Returns nil result with nil error if the execution resource is not found
	// (may have been externally deleted - BR-WE-007).
	GetStatus(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, namespace string) (*ExecutionResult, error)

	// Cleanup deletes the execution resource during WFE deletion (finalizer).
	// Returns nil if the resource doesn't exist (idempotent).
	Cleanup(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, namespace string) error

	// Engine returns the execution engine identifier ("tekton", "job", or "ansible")
	Engine() string
}

// StopState describes the independently verified state of an external
// execution resource during cooperative cancellation.
type StopState string

const (
	// StopStateStopped means the backend is terminal or no longer exists after
	// a verified stop request.
	StopStateStopped StopState = "Stopped"
	// StopStateRunning means the backend is still executing.
	StopStateRunning StopState = "Running"
	// StopStateUnknown means the controller cannot prove either outcome.
	StopStateUnknown StopState = "Unknown"
)

// StopVerification is the result of checking whether an external execution
// resource has stopped. Unknown is never treated as Stopped.
type StopVerification struct {
	State   StopState
	Message string
}

// CancellableExecutor is the optional executor capability required by issue
// #2588. RequestStop must be idempotent; VerifyStopped must provide positive
// evidence before the WorkflowExecution acknowledges cancellation.
type CancellableExecutor interface {
	Executor
	RequestStop(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, namespace string) error
	VerifyStopped(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, namespace string) (StopVerification, error)
}

// EphemeralResourceCleaner is an optional executor capability for deleting
// short-lived supporting resources without deleting the execution resource
// itself (BR-WE-015, ASVS V7.1.1).
type EphemeralResourceCleaner interface {
	CleanupEphemeralResources(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, namespace string) error
}

// ExecutionResult represents the mapped status of an execution resource.
// Both Tekton PipelineRun conditions and K8s Job conditions are mapped
// to this common structure.
type ExecutionResult struct {
	// Phase maps to WFE phase constants (Pending, Running, Completed, Failed)
	Phase string

	// Reason is a machine-readable reason for the current phase
	Reason string

	// Message is a human-readable description of the current state
	Message string

	// Summary contains the lightweight execution status for WFE status field
	Summary *workflowexecutionv1alpha1.ExecutionStatusSummary
}

// Registry maps execution engine names to Executor implementations.
// Used by the controller to dispatch to the correct executor.
type Registry struct {
	executors map[string]Executor
}

// NewRegistry creates a new executor registry.
func NewRegistry() *Registry {
	return &Registry{
		executors: make(map[string]Executor),
	}
}

// Register adds an executor for the given engine name.
func (r *Registry) Register(engine string, executor Executor) {
	r.executors[engine] = executor
}

// Get returns the executor for the given engine name.
// Returns an error if no executor is registered for the engine.
func (r *Registry) Get(engine string) (Executor, error) {
	exec, ok := r.executors[engine]
	if !ok {
		return nil, fmt.Errorf("unsupported execution engine: %q (registered: %v)", engine, r.Engines())
	}
	return exec, nil
}

// Engines returns the list of registered engine names.
func (r *Registry) Engines() []string {
	engines := make([]string, 0, len(r.executors))
	for engine := range r.executors {
		engines = append(engines, engine)
	}
	return engines
}

// EngineAvailability returns the list of registered engines and the subset of
// knownEngines that are not registered. This is used for startup logging and
// readyz reporting (Issue #868).
func (r *Registry) EngineAvailability(knownEngines []string) (available, unavailable []string) {
	available = r.Engines()
	for _, engine := range knownEngines {
		if _, ok := r.executors[engine]; !ok {
			unavailable = append(unavailable, engine)
		}
	}
	return available, unavailable
}
