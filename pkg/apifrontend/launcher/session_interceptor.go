package launcher

import (
	"context"
	"encoding/json"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2asrv"
	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

// SessionInterceptor implements a2asrv.CallInterceptor to provide multi-turn
// conversation continuity (BR-SESS-020) and stable user identity (BR-SESS-021).
//
// Before each A2A request it:
//  1. Sets callCtx.User to the authenticated username (AC-2 compliance).
//  2. Overrides msg.ContextID to the active investigation's context if one
//     exists for the user, routing the message into the same ADK session.
type SessionInterceptor struct {
	a2asrv.PassthroughCallInterceptor
	registry *ActiveContextRegistry
	logger   logr.Logger
}

// NewSessionInterceptor creates an interceptor backed by the given registry.
func NewSessionInterceptor(registry *ActiveContextRegistry, logger logr.Logger) *SessionInterceptor {
	return &SessionInterceptor{
		registry: registry,
		logger:   logger.WithName("session-interceptor"),
	}
}

// Before sets callCtx.User from the auth context and conditionally overrides
// the message ContextID when an active investigation exists for the user.
// For message/send it also injects the fresh-start decision holder (#2947,
// BR-SESS-026) that CRDSessionService.Create marks and After reads.
func (s *SessionInterceptor) Before(ctx context.Context, callCtx *a2asrv.CallContext, req *a2asrv.Request) (context.Context, error) {
	if params, ok := req.Payload.(*a2a.MessageSendParams); ok && params != nil {
		ctx, _ = session.WithFreshStartDecision(ctx)
	}

	identity := auth.UserIdentityFromContext(ctx)
	if identity == nil || identity.Username == "" {
		return ctx, nil
	}

	callCtx.User = &a2asrv.AuthenticatedUser{UserName: identity.Username}

	params, ok := req.Payload.(*a2a.MessageSendParams)
	if !ok || params == nil || params.Message == nil {
		return ctx, nil
	}

	msg := params.Message

	if msg.ContextID != "" {
		return ctx, nil
	}

	hadEntry := s.registry.HasEntry(identity.Username)
	activeCtx, found := s.registry.Get(identity.Username)
	if !found {
		if hadEntry {
			s.logger.Info("clearing stale context — idle-expired session will not redirect (#1446)",
				"user", identity.Username,
			)
		}
		return ctx, nil
	}

	s.logger.Info("overriding context_id for session continuity",
		"user", identity.Username,
		"original_context_id", msg.ContextID,
		"target_context_id", activeCtx,
	)
	msg.ContextID = activeCtx

	return ctx, nil
}

// After stamps the fresh-start discriminator on message/send results (#2947,
// BR-SESS-026). The holder is marked only by CRDSessionService.Create, so the
// stamp can underclaim (absent) but never overclaim. The event object is
// shared across queue subscribers (a2a-go broadcasts one payload; a
// resubscribing subscriber receives the same object) — stamp a deep copy,
// never the shared original (CodeRabbit #2949 Major). The final event is
// authoritative (events serialized before session creation may lack the key).
func (s *SessionInterceptor) After(ctx context.Context, _ *a2asrv.CallContext, resp *a2asrv.Response) error {
	if resp == nil {
		return nil
	}
	if !session.FreshStartDecisionFromContext(ctx).Started() {
		return nil
	}
	ev, ok := resp.Payload.(a2a.Event)
	if !ok {
		return nil
	}
	stamped, err := copyEvent(ev)
	if err == nil {
		stamped.SetMeta(session.ContextStartedMetadataKey, session.ContextStartedValue)
		resp.Payload = stamped
	} else {
		// Fail-open observability: a dropped stamp must never be silent
		// (OCR round #2947) — the send itself already succeeded.
		s.logger.Error(err, "fresh-start stamp dropped: event copy failed")
	}
	return nil
}

// copyEvent deep-copies an a2a.Event via its wire JSON so response-scoped
// metadata never mutates an object another subscription may serialize.
func copyEvent(ev a2a.Event) (a2a.Event, error) {
	data, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	return a2a.UnmarshalEventJSON(data)
}
