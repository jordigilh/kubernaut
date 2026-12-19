package main

// followup_wiring.go wires the AF-managed terminal-remediation follow-up
// session class (#2884, BR-INTERACTIVE-012) into the production /mcp stack:
// the terminal-RR resolver (K8s typed client + tools.IsTerminalPhase), the
// correlation-scoped audit timeline source (the same DS read the console's
// #2749 lifecycle read consumes — the hard console-coupling requirement),
// the constrained LLM answerer (triager model, empty tool set), and the
// existing per-tool SAR gate. Wiring Manifest rows R5, R7, R8
// (docs/tests/2884/IMPLEMENTATION_PLAN.md); proven by IT-AF-2884-020/021.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/launcher"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

// followupTimelineLimit bounds the correlation-scoped timeline assembled
// into the follow-up context (SI-10 input bounding; the timeline is
// as-of-terminal recorded data, never live).
const followupTimelineLimit = 200

// buildFollowupConfig assembles the follow-up session class wiring. A nil
// return (with nil error) is the deliberate fail-closed degradation: the
// class is disabled when config, LLM provider, or dependencies are absent
// (UT-AF-2884-018: disabled → typed rejection; interactive class unaffected).
func buildFollowupConfig(ctx context.Context, d *handlerDeps) (*handler.FollowupConfig, error) {
	fcfg := d.Cfg.MCP.Followup
	if !fcfg.Enabled {
		// Explicit disabled config (not nil): the dispatcher must exist so a
		// follow-up initialize receives the typed unavailable refusal instead
		// of silently succeeding as an interactive session (UT-AF-2884-018).
		return &handler.FollowupConfig{Enabled: false}, nil
	}
	if d.Cfg.Agent.LLM.Provider == "" {
		// Answering requires the triager LLM; no provider = disabled, with
		// the same typed-refusal contract.
		return &handler.FollowupConfig{Enabled: false}, nil //nolint:nilnil // documented disabled state, not an error
	}
	if d.Backends == nil {
		return nil, fmt.Errorf("follow-up wiring requires the K8s typed client")
	}
	typedClient := d.Backends.TypedClient()
	if typedClient == nil {
		return nil, fmt.Errorf("follow-up wiring requires the K8s typed client")
	}
	if d.Backends.DSClient == nil {
		return nil, fmt.Errorf("follow-up wiring requires the DataStorage client (correlation audit read)")
	}
	if d.Authorizer == nil {
		return nil, fmt.Errorf("follow-up wiring requires the SAR authorizer")
	}

	llm, err := launcher.NewModelFromConfig(ctx, d.Cfg.Agent.LLM)
	if err != nil {
		return nil, fmt.Errorf("create follow-up LLM model: %w", err)
	}
	answerer := tools.NewLLMFollowupAnswerer(llm)
	if answerer == nil {
		return nil, fmt.Errorf("follow-up answering is not available")
	}

	lifetimeCap := fcfg.LifetimeCap
	if lifetimeCap <= 0 {
		lifetimeCap = 4 * time.Hour
	}

	return &handler.FollowupConfig{
		Enabled:     true,
		LifetimeCap: lifetimeCap,
		Resolver: &typedTerminalRRResolver{
			client:    typedClient,
			namespace: d.Cfg.Session.Namespace,
		},
		Authorizer: d.Authorizer,
		Auditor:    d.Auditor,
		Logger:     d.Logger.WithName("followup"),
		QueryDeps: tools.FollowupConfig{
			K8sClient:        typedClient,
			Namespace:        d.Cfg.Session.Namespace,
			Timeline:         &dsFollowupTimeline{client: d.Backends.DSClient},
			Answerer:         answerer,
			Auditor:          d.Auditor,
			MaxQuestionBytes: fcfg.MaxQuestionBytes,
		},
		// Bridge-parity execution limits (CodeRabbit: apply MCP tool limits).
		ToolTimeout:        d.Cfg.MCP.ToolTimeout,
		UserLimiter:        d.UserLimiter,
		MaxConcurrentTools: 10,
	}, nil
}

// typedTerminalRRResolver implements handler.FollowupRRResolver against the
// production K8s typed client (ADR-057: all RRs live in the controller
// namespace).
type typedTerminalRRResolver struct {
	client    client.Client
	namespace string
}

func (r *typedTerminalRRResolver) ResolveTerminalRR(ctx context.Context, rrID string) (string, error) {
	rec, err := tools.ResolveTerminalRemediation(ctx, r.client, r.namespace, rrID)
	if err != nil {
		return "", err
	}
	return rec.Phase, nil
}

// dsFollowupTimeline implements tools.FollowupTimelineSource over the DS
// correlation audit read — the same unified audit store the console's #2749
// lifecycle read consumes (CC7.2 reconstruction contract). The follow-up
// class's own events are excluded: a later question's assembled context
// must not feed back this session's earlier Q&A (post-impl review
// finding 12).
type dsFollowupTimeline struct {
	client ds.Client
}

func (s *dsFollowupTimeline) FollowupTimeline(ctx context.Context, rrID string, notAfter time.Time) ([]tools.FollowupTimelineEvent, error) {
	page, err := s.client.QueryCorrelationAuditEvents(ctx, ds.CorrelationAuditQuery{
		CorrelationID: rrID,
		Limit:         followupTimelineLimit,
	})
	if err != nil {
		return nil, fmt.Errorf("query correlation audit events: %w", err)
	}
	events := make([]tools.FollowupTimelineEvent, 0, len(page.Events))
	for _, ev := range page.Events {
		if strings.HasPrefix(ev.EventType, "followup.") {
			continue
		}
		// Bound the timeline by the remediation's recorded terminal
		// timestamp: later events must not enter the as-of-terminal context
		// (CodeRabbit: the terminal timestamp is the authoritative cutoff).
		if !notAfter.IsZero() && ev.Timestamp.After(notAfter) {
			continue
		}
		events = append(events, tools.FollowupTimelineEvent{
			EventType:  ev.EventType,
			ActorID:    ev.ActorID,
			ObservedAt: ev.Timestamp.UTC().Format(time.RFC3339),
			Summary:    ev.Action + " " + ev.Outcome,
		})
	}
	return events, nil
}
