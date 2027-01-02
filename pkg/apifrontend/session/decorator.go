package session

import (
	"context"
	"fmt"
	"time"

	adksession "google.golang.org/adk/v2/session"

	"github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
)

type sessionCreateContextKey struct{}

// CreateContext carries A2A task metadata through the context for
// the decorator to inject into the session creation request.
// Since this is injected as a pointer via context.WithValue, mutations
// by tool callbacks are visible to the AfterExecuteCallback.
type CreateContext struct {
	TaskID string
	// SessionID is the ADK session ID assigned after session creation.
	// Set by the launcher after Create, consumed by the kubernaut_remediate
	// after-callback to drive deferred CRD materialization (G6).
	SessionID string
	// TriageStartedAt is the BeforeExecute timestamp of the A2A task; the
	// AfterExecuteCallback computes triage_duration_ms from it (#2994).
	// Zero when no Before callback ran — consumers must omit, not default.
	TriageStartedAt time.Time
	// TODO(v1.6): RemediationRef is a forward-compatibility placeholder.
	// It will be populated when the A2A protocol carries remediation context
	// in the task params (tracked in issue #54). Currently only TaskID is set
	// by the BeforeExecuteCallback in launcher.go.
	RemediationRef v1alpha1.ObjectRef

	// RRName and RRNamespace are populated by the AfterToolCallback when
	// kubernaut_remediate succeeds during an A2A task, enabling the
	// AfterExecuteCallback to enrich EventA2ATaskCompleted with the RR
	// reference for bidirectional task-to-RR correlation (Issue #1189 AC 12).
	RRName      string
	RRNamespace string
}

// WithCreateContext returns a context enriched with session creation metadata.
func WithCreateContext(ctx context.Context, sc *CreateContext) context.Context {
	return context.WithValue(ctx, sessionCreateContextKey{}, sc)
}

// CreateContextFromContext extracts the CreateContext. Returns nil if not set.
func CreateContextFromContext(ctx context.Context) *CreateContext {
	v, _ := ctx.Value(sessionCreateContextKey{}).(*CreateContext)
	return v
}

// ServiceDecorator wraps an adksession.Service and enriches Create
// requests with CRD metadata from context. All other methods delegate unchanged.
type ServiceDecorator struct {
	inner adksession.Service
}

// NewServiceDecorator creates a decorator that wraps the given service.
// Panics if inner is nil (programming error — caught at startup, not runtime).
func NewServiceDecorator(inner adksession.Service) *ServiceDecorator {
	if inner == nil {
		panic("session.NewServiceDecorator: inner service must not be nil")
	}
	return &ServiceDecorator{inner: inner}
}

// Create enriches the request State with CreateConfig extracted from context,
// then delegates to the inner service.
func (d *ServiceDecorator) Create(ctx context.Context, req *adksession.CreateRequest) (*adksession.CreateResponse, error) {
	sc := CreateContextFromContext(ctx)
	if sc == nil {
		return d.inner.Create(ctx, req)
	}

	identity := auth.UserIdentityFromContext(ctx)
	if identity == nil || identity.Username == "" {
		return nil, fmt.Errorf("session creation requires authenticated user identity")
	}

	// BR-INTERACTIVE-010: Only human users may create InvestigationSession CRDs.
	// ServiceAccount callers (A2A agents) operate in autonomous mode only.
	if identity.IsServiceAccount {
		return nil, fmt.Errorf("interactive sessions cannot be created by service accounts (caller: %s)", identity.Username)
	}

	joinMode := v1alpha1.SessionJoinModeStart
	rrRef := sc.RemediationRef
	if rrRef.Name == "" {
		rrRef = v1alpha1.ObjectRef{Name: "pending", Namespace: "kubernaut-system"}
	}

	cfg := &CreateConfig{
		A2ATaskID: sc.TaskID,
		UserIdentity: v1alpha1.SessionUser{
			Username: identity.Username,
			Groups:   identity.Groups,
		},
		JoinMode:       joinMode,
		RemediationRef: rrRef,
	}

	if req.State == nil {
		req.State = make(map[string]any)
	}
	req.State[StateKeyCreateConfig] = cfg

	return d.inner.Create(ctx, req)
}

// Get delegates to the inner service.
func (d *ServiceDecorator) Get(ctx context.Context, req *adksession.GetRequest) (*adksession.GetResponse, error) {
	return d.inner.Get(ctx, req)
}

// List delegates to the inner service.
func (d *ServiceDecorator) List(ctx context.Context, req *adksession.ListRequest) (*adksession.ListResponse, error) {
	return d.inner.List(ctx, req)
}

// Delete delegates to the inner service.
func (d *ServiceDecorator) Delete(ctx context.Context, req *adksession.DeleteRequest) error {
	return d.inner.Delete(ctx, req)
}

// AppendEvent delegates to the inner service.
func (d *ServiceDecorator) AppendEvent(ctx context.Context, sess adksession.Session, event *adksession.Event) error {
	return d.inner.AppendEvent(ctx, sess, event)
}

// Compile-time interface assertion.
var _ adksession.Service = (*ServiceDecorator)(nil)
