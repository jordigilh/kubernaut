package tools

// af_followup.go implements the kubernaut_followup_query tool for the
// AF-managed terminal-remediation follow-up session type (#2884,
// BR-INTERACTIVE-012). The session class itself (initialize discriminator,
// restricted MCP server, reuse registry, teardown) lives in
// pkg/apifrontend/handler/mcp_followup.go; this file owns the answering
// contract: rr_id-bound, read-only, assembled from recorded context only,
// audit-captured with sanitization applied before every audit write.
//
// Control objectives: AC-4 (information flow — session_id never forwards to
// KA; answering scope bounded by the session's rr_id binding), AC-6 (the
// single follow-up tool is the only granted surface), SI-10 (rr_id/question
// validation), AU-2/AU-3 (Q&A event capture with actor attribution),
// SOC2 CC7.2 (events land in the unified audit store under the rr_id
// correlation so the lifecycle reconstructs from traces alone).

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/shared/sanitization"
)

// FollowupQueryToolName is the single tool granted to a follow-up session.
const FollowupQueryToolName = "kubernaut_followup_query"

// maxFollowupQuestionBytesFallback bounds a question when no explicit limit
// is configured (SI-10). The handler rejects larger input fail-closed.
const maxFollowupQuestionBytesFallback = 8192

// FollowupQueryArgs is the wire input of kubernaut_followup_query.
type FollowupQueryArgs struct {
	RRID     string `json:"rr_id"`
	Question string `json:"question"`
}

// FollowupQueryResult is the wire output. AsOfTerminal labels the assembled
// context (the RR's terminal phase timestamp); the console's terminal-history
// view renders only the Q&A text, never the raw context envelope.
type FollowupQueryResult struct {
	RRID          string `json:"rr_id"`
	AsOfTerminal  string `json:"as_of_terminal,omitempty"`
	Answer        string `json:"answer,omitempty"`
	Refused       bool   `json:"refused,omitempty"`
	RefusalReason string `json:"refusal_reason,omitempty"`
}

// FollowupAnswer is the answerer's structured response. OutOfScope set means
// the question fell outside the remediation's recorded scope: the server
// withholds the text, refuses, and audits followup.out_of_scope_refused.
type FollowupAnswer struct {
	Text       string
	OutOfScope bool
}

// FollowupAnswerer answers one follow-up question from the assembled
// recorded context, under a constrained prompt with an empty tool set (no
// KA session, no live cluster reads — BR-INTERACTIVE-012 scope limits).
type FollowupAnswerer interface {
	AnswerFollowup(ctx context.Context, req FollowupAnswerRequest) (FollowupAnswer, error)
}

// FollowupAnswerRequest carries everything the answerer may see. The context
// is assembled server-side from recorded data only.
type FollowupAnswerRequest struct {
	RRID          string
	Question      string
	ContextPrompt string
}

// FollowupTimelineEvent is one correlation-scoped audit event rendered into
// the assembled context (sanitized, as-of-terminal).
type FollowupTimelineEvent struct {
	EventType  string `json:"event_type"`
	ActorID    string `json:"actor_id,omitempty"`
	ObservedAt string `json:"observed_at,omitempty"`
	Summary    string `json:"summary,omitempty"`
}

// FollowupContext is the lazily assembled, as-of-terminal context envelope.
// It is handed to the answerer only; the console never receives it raw.
type FollowupContext struct {
	RRID          string                    `json:"rr_id"`
	AsOfTerminal  string                    `json:"as_of_terminal"`
	Remediation   FollowupRemediationRecord `json:"remediation"`
	Timeline      []FollowupTimelineEvent   `json:"audit_timeline"`
	RecordedScope []FollowupTarget          `json:"recorded_targets"`
}

// FollowupRemediationRecord is the RR-record projection of the context.
type FollowupRemediationRecord struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Phase     string `json:"phase"`
	// TerminalAt is the RR's recorded terminal timestamp (Status.CompletedAt)
	// — the authoritative as-of-terminal label and timeline cutoff.
	TerminalAt time.Time `json:"-"`
	// TargetNamespace is the recorded target resource's namespace (empty for
	// cluster-scoped targets) — distinct from Namespace, the RR's controller
	// namespace (ADR-057).
	TargetNamespace string `json:"target_namespace,omitempty"`
	Kind            string `json:"kind,omitempty"`
	Target          string `json:"target,omitempty"`
	Signal          string `json:"signal,omitempty"`
	// InvestigationSummary is the bounded, sanitized root cause the
	// investigation recorded for this remediation (AIAnalysis
	// Status.RCAResult.RootCause — the same field the audit preview
	// truncates to 500). Empty when no analysis exists or it recorded no
	// root cause: the capability's context includes recorded evidence
	// only, never fabricated explanations (CodeRabbit round-4, thread
	// 4991002360).
	InvestigationSummary string `json:"investigation_summary,omitempty"`
}

// FollowupTarget is one recorded target from the remediation record. The
// answering scope derives ONLY from these (never from model judgment).
type FollowupTarget struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

// FollowupTimelineSource reads the correlation-scoped audit timeline for a
// remediation. Production wiring uses the same audit store the console's
// #2749 correlation read consumes (BR-AUDIT-005 reconstruction contract).
// notAfter bounds the timeline: events recorded after the remediation's
// terminal timestamp enter the as-of-terminal context only when they are the
// terminal transition's own events (a bounded grace window with type-level
// terminal-boundary association — see followup.CorrelationFollowupTimeline).
type FollowupTimelineSource interface {
	FollowupTimeline(ctx context.Context, rrID string, notAfter time.Time) ([]FollowupTimelineEvent, error)
}

// FollowupConfig carries the tool handler's dependencies.
type FollowupConfig struct {
	// K8sClient resolves the RemediationRequest (read-only).
	K8sClient client.Client
	// Namespace is the controller namespace (ADR-057): all RRs live there.
	Namespace string
	// Timeline supplies the correlation-scoped audit timeline and the
	// terminal timestamp (as_of_terminal).
	Timeline FollowupTimelineSource
	// Answerer runs the constrained LLM call.
	Answerer FollowupAnswerer
	// Auditor emits the followup.* events.
	Auditor audit.Emitter
	// MaxQuestionBytes bounds the question input (SI-10). Zero falls back
	// to maxFollowupQuestionBytesFallback.
	MaxQuestionBytes int
}

// resolveTerminalRR validates the rr_id, resolves the RR, and fails closed
// unless it is in a terminal phase. It returns the RR record projection.
func resolveTerminalRR(ctx context.Context, cfg FollowupConfig, rrID string) (FollowupRemediationRecord, error) {
	if cfg.K8sClient == nil {
		return FollowupRemediationRecord{}, ErrK8sUnavailable
	}
	ns, name, err := ParseRRID(rrID, cfg.Namespace, "")
	if err != nil {
		return FollowupRemediationRecord{}, err
	}
	rec, err := resolveTerminalRemediationRecord(ctx, cfg.K8sClient, ns, name)
	if err != nil {
		return FollowupRemediationRecord{}, err
	}
	return rec, nil
}

// ResolveTerminalRemediation is the exported production resolver used by
// the initialize-time gate (cmd wiring) and the query handler: it resolves
// the RR in the controller namespace and fails closed unless terminal.
func ResolveTerminalRemediation(ctx context.Context, k8sClient client.Client, namespace, rrID string) (FollowupRemediationRecord, error) {
	if k8sClient == nil {
		return FollowupRemediationRecord{}, ErrK8sUnavailable
	}
	if strings.TrimSpace(rrID) == "" {
		return FollowupRemediationRecord{}, fmt.Errorf("rr_id is required for a follow-up session")
	}
	ns, name, err := ParseRRID(strings.TrimSpace(rrID), namespace, "")
	if err != nil {
		return FollowupRemediationRecord{}, err
	}
	return resolveTerminalRemediationRecord(ctx, k8sClient, ns, name)
}

func resolveTerminalRemediationRecord(ctx context.Context, k8sClient client.Client, ns, name string) (FollowupRemediationRecord, error) {
	var rr remediationv1.RemediationRequest
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &rr); err != nil {
		return FollowupRemediationRecord{}, ToUserFriendlyError(err)
	}
	phase := string(rr.Status.OverallPhase)
	if !IsTerminalPhase(phase) {
		return FollowupRemediationRecord{}, fmt.Errorf("remediation %q is not terminal (phase %q): follow-up sessions require a terminal remediation", name, phase)
	}
	rec := FollowupRemediationRecord{
		Namespace: ns,
		Name:      name,
		Phase:     phase,
		Kind:      rr.Spec.TargetResource.Kind,
		Target:    rr.Spec.TargetResource.Name,
		// CodeRabbit: preserve the recorded target namespace — the target
		// resource's own namespace, not the controller namespace.
		TargetNamespace: rr.Spec.TargetResource.Namespace,
	}
	if rr.Status.CompletedAt != nil {
		rec.TerminalAt = rr.Status.CompletedAt.Time
	}
	summary, err := resolveInvestigationSummary(ctx, k8sClient, &rr)
	if err != nil {
		return FollowupRemediationRecord{}, err
	}
	rec.InvestigationSummary = summary
	return rec, nil
}

// maxFollowupInvestigationSummaryBytes bounds the recorded root cause carried
// into the follow-up context — the same 500-char preview bound the AIAnalysis
// audit payload applies (pkg/aianalysis/audit/audit.go:206).
const maxFollowupInvestigationSummaryBytes = 500

// resolveInvestigationSummary reads the recorded investigation explanation
// (RR → Status.GetPhaseProgress().AIAnalysisRef → AIAnalysis
// Status.GetRCAResult().RootCause) as a bounded, sanitized summary. An RR
// with NO analysis reference yields an empty summary — a terminal RR may
// legitimately have no analysis (e.g. dry-run), and the context never
// fabricates explanations. When the RR DOES reference an analysis, that
// reference proves the analysis was created (the RO creates the AIAnalysis
// before writing the ref, processing_handler.go:126/:142-148), so a missing
// AIAnalysis means the documented delete-and-recreate flow removed it: the
// recorded explanation existed (the audit payload retains the preview,
// pkg/aianalysis/audit/audit.go:203-213) and cannot be recovered from the
// CRD — the query fails closed rather than assert a false "none recorded"
// to the model. Other read failures (transient API-server error, RBAC
// misconfiguration) fail closed the same way (CodeRabbit round-4, thread
// 4991002360; round-5 reply 4991371915; fresh-eyes round-4 finding 6).
// The returned errors deliberately bypass ToUserFriendlyError — its generic
// NotFound mapping would strip the analysis name the message carries.
func resolveInvestigationSummary(ctx context.Context, k8sClient client.Client, rr *remediationv1.RemediationRequest) (string, error) {
	progress := rr.Status.GetPhaseProgress()
	if progress == nil || progress.AIAnalysisRef == nil || progress.AIAnalysisRef.Name == "" {
		return "", nil
	}
	aiaNS := progress.AIAnalysisRef.Namespace
	if aiaNS == "" {
		aiaNS = rr.Namespace
	}
	var aia aianalysisv1.AIAnalysis
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: aiaNS, Name: progress.AIAnalysisRef.Name}, &aia); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Errorf("the recorded investigation for remediation %q is no longer available (analysis %q was deleted; re-run the analysis to restore it)", rr.Name, progress.AIAnalysisRef.Name)
		}
		return "", fmt.Errorf("read the recorded investigation for remediation %q: %w", rr.Name, err)
	}
	rca := aia.Status.GetRCAResult()
	if rca == nil {
		return "", nil
	}
	summary := sanitization.SanitizeForLog(strings.TrimSpace(rca.RootCause))
	if len(summary) > maxFollowupInvestigationSummaryBytes {
		// Byte-slicing can split a multi-byte UTF-8 rune; drop the
		// trailing partial rune rather than hand the model invalid
		// UTF-8 (fresh-eyes round-4 finding 7).
		summary = strings.ToValidUTF8(summary[:maxFollowupInvestigationSummaryBytes], "")
	}
	return summary, nil
}

// AssembleFollowupContext builds the as-of-terminal context envelope from
// recorded data only: RR record + correlation-scoped audit timeline, scope
// list from the remediation record's recorded targets. The terminal
// timestamp is the RR's recorded Status.CompletedAt — the authoritative
// as-of-terminal label; a terminal RR without one fails closed rather than
// fabricating a zero timestamp (CodeRabbit: do not fabricate).
func AssembleFollowupContext(ctx context.Context, cfg FollowupConfig, rec FollowupRemediationRecord) (*FollowupContext, error) {
	if rec.TerminalAt.IsZero() {
		return nil, fmt.Errorf("remediation %q has no recorded terminal timestamp: the follow-up context cannot be labeled as-of-terminal", rec.Name)
	}
	fc := &FollowupContext{
		RRID: rec.Name,
		Remediation: FollowupRemediationRecord{
			Namespace:            rec.Namespace,
			Name:                 rec.Name,
			Phase:                rec.Phase,
			TerminalAt:           rec.TerminalAt,
			TargetNamespace:      rec.TargetNamespace,
			Kind:                 rec.Kind,
			Target:               rec.Target,
			InvestigationSummary: rec.InvestigationSummary,
		},
		RecordedScope: recordedTargets(rec),
	}
	fc.AsOfTerminal = rec.TerminalAt.UTC().Format(time.RFC3339)
	if cfg.Timeline != nil {
		timeline, err := cfg.Timeline.FollowupTimeline(ctx, rec.Name, rec.TerminalAt)
		if err != nil {
			return nil, fmt.Errorf("assemble follow-up timeline for %q: %w", rec.Name, err)
		}
		fc.Timeline = timeline
	}
	return fc, nil
}

// recordedTargets derives the answering scope exclusively from the RR
// record's recorded target resource.
func recordedTargets(rec FollowupRemediationRecord) []FollowupTarget {
	targets := make([]FollowupTarget, 0, 1)
	if rec.Kind != "" || rec.Target != "" {
		targets = append(targets, FollowupTarget{
			Kind:      rec.Kind,
			Name:      rec.Target,
			Namespace: rec.TargetNamespace,
		})
	}
	return targets
}

// renderFollowupPrompt renders the constrained answering prompt: recorded
// context only, strict scope, structured out-of-scope marker.
func renderFollowupPrompt(fc *FollowupContext, question string) string {
	var b strings.Builder
	b.WriteString("You answer questions about a completed (terminal) Kubernaut remediation, strictly from the recorded context below. The context is a snapshot as of the remediation's terminal phase; you have no access to live cluster state and no tools.\n")
	b.WriteString("If the question is not about this remediation, its recorded targets, its outcome, or its recorded history, respond with exactly the marker OUT_OF_SCOPE on its own line and nothing else.\n\n")
	b.WriteString("Remediation record:\n")
	fmt.Fprintf(&b, "  rr_id: %s\n  namespace: %s\n  phase: %s\n  target kind: %s\n  target name: %s\n",
		fc.Remediation.Name, fc.Remediation.Namespace, fc.Remediation.Phase, fc.Remediation.Kind, fc.Remediation.Target)
	b.WriteString("\nRecorded targets (the only in-scope resources):\n")
	for _, t := range fc.RecordedScope {
		fmt.Fprintf(&b, "  - kind=%s name=%s namespace=%s\n", t.Kind, t.Name, t.Namespace)
	}
	if fc.Remediation.InvestigationSummary != "" {
		b.WriteString("\nRecorded investigation summary (the root cause the investigation recorded, bounded and sanitized):\n")
		fmt.Fprintf(&b, "  %s\n", fc.Remediation.InvestigationSummary)
	} else {
		b.WriteString("\nRecorded investigation summary: none recorded for this remediation.\n")
	}
	b.WriteString("\nAudit timeline (as of terminal):\n")
	for _, ev := range fc.Timeline {
		fmt.Fprintf(&b, "  [%s] %s %s %s\n", ev.ObservedAt, ev.EventType, ev.ActorID, ev.Summary)
	}
	fmt.Fprintf(&b, "\nAs of terminal: %s\n\nQuestion:\n%s\n", fc.AsOfTerminal, question)
	return b.String()
}

// maxQuestionBytes returns the effective question size bound.
func (cfg FollowupConfig) maxQuestionBytes() int {
	if cfg.MaxQuestionBytes > 0 {
		return cfg.MaxQuestionBytes
	}
	return maxFollowupQuestionBytesFallback
}

// HandleFollowupQuery implements kubernaut_followup_query. sessionRRID is
// the rr_id the follow-up session was initialized with; sessionID is the
// MCP session id (carried on the Q&A audit events per #2887 A1); a query
// naming a different rr_id is refused and audited (AC-4: cross-RR
// escalation closed).
func HandleFollowupQuery(ctx context.Context, cfg FollowupConfig, args FollowupQueryArgs, sessionRRID, sessionID, username string) (FollowupQueryResult, error) {
	user := sanitization.SanitizeForLog(username)
	rrID := strings.TrimSpace(args.RRID)
	question := strings.TrimSpace(args.Question)

	if rrID == "" {
		return FollowupQueryResult{}, fmt.Errorf("rr_id is required")
	}
	if sessionRRID != "" && rrID != sessionRRID {
		return FollowupQueryResult{}, refuseFollowupRRMismatch(ctx, cfg, sessionRRID, rrID, user, sessionID)
	}
	if question == "" {
		return FollowupQueryResult{}, fmt.Errorf("question is required")
	}
	if len(question) > cfg.maxQuestionBytes() {
		emitFollowupAudit(ctx, cfg.Auditor, audit.EventFollowupOutOfScopeRefused, rrID, user, map[string]string{
			"reason": "question_too_large", "question_bytes": fmt.Sprintf("%d", len(question)),
			"mcp_session_id": sessionID,
		})
		return FollowupQueryResult{}, fmt.Errorf("question exceeds the maximum size of %d bytes", cfg.maxQuestionBytes())
	}

	rec, err := resolveTerminalRR(ctx, cfg, rrID)
	if err != nil {
		return FollowupQueryResult{}, err
	}

	// AU-2/AU-3: every question is audit-captured, sanitized before the
	// write (the #2839 lesson applied at the capture path). A7: the
	// question is sanitized BEFORE the prompt is built, so the model never
	// sees unsanitized operator input.
	sanitizedQuestion := sanitization.SanitizeForLog(question)
	// #2899 amendment (console#407 round-13): the exchange id is generated
	// at question-acceptance time and copied verbatim onto the outcome
	// event; pre-acceptance refusals above never reach this point.
	exchangeID := "fuex-" + uuid.New().String()
	emitFollowupAudit(ctx, cfg.Auditor, audit.EventFollowupQueryReceived, rrID, user, map[string]string{
		"question":             sanitizedQuestion,
		"mcp_session_id":       sessionID,
		"followup_exchange_id": exchangeID,
	})

	fc, err := AssembleFollowupContext(ctx, cfg, rec)
	if err != nil {
		return FollowupQueryResult{}, err
	}

	if cfg.Answerer == nil {
		return FollowupQueryResult{}, fmt.Errorf("follow-up answering is not configured (no LLM provider)")
	}
	answer, err := cfg.Answerer.AnswerFollowup(ctx, FollowupAnswerRequest{
		RRID: rrID, Question: sanitizedQuestion, ContextPrompt: renderFollowupPrompt(fc, sanitizedQuestion),
	})
	if err != nil {
		return FollowupQueryResult{}, fmt.Errorf("answer follow-up question: %w", err)
	}

	// A3: the marker ANYWHERE in the answer text (not only exact equality)
	// is a refusal — a refusal accompanied by other text must never be
	// presented as a grounded answer.
	if answer.OutOfScope || strings.Contains(answer.Text, "OUT_OF_SCOPE") {
		emitFollowupAudit(ctx, cfg.Auditor, audit.EventFollowupOutOfScopeRefused, rrID, user, map[string]string{
			"question":             sanitizedQuestion,
			"context_as_of":        fc.AsOfTerminal,
			"mcp_session_id":       sessionID,
			"followup_exchange_id": exchangeID,
			// I4: the model-generated refusal carries its classification.
			"reason": "out_of_scope",
		})
		return FollowupQueryResult{
			RRID: rrID, AsOfTerminal: fc.AsOfTerminal,
			Refused: true, RefusalReason: "the question is outside the recorded scope of this remediation",
		}, nil
	}

	// An empty answer is a failure, not a success: the supported OpenAI
	// adapter can return empty content with FinishReasonSafety on
	// content_filter responses (CodeRabbit) — it must not be audited or
	// delivered as a delivered answer.
	if strings.TrimSpace(answer.Text) == "" {
		return FollowupQueryResult{}, fmt.Errorf("the follow-up model returned an empty answer")
	}

	sanitizedAnswer := sanitization.SanitizeForLog(answer.Text)
	emitFollowupAudit(ctx, cfg.Auditor, audit.EventFollowupAnswerDelivered, rrID, user, map[string]string{
		"question":             sanitizedQuestion,
		"answer":               sanitizedAnswer,
		"context_as_of":        fc.AsOfTerminal,
		"mcp_session_id":       sessionID,
		"followup_exchange_id": exchangeID,
	})
	return FollowupQueryResult{RRID: rrID, AsOfTerminal: fc.AsOfTerminal, Answer: sanitizedAnswer}, nil
}

// refuseFollowupRRMismatch emits the cross-RR binding-mismatch refusal
// (AC-4: cross-RR escalation closed) and returns its error.
//
// AB1 (round-4): the session's rr_id is the VERIFIED binding target; the
// caller-supplied id was never verified for follow-up, so the refusal
// correlates under the verified id and the requested id rides in the detail
// map (requested_rr_id). R4-6: the session id is carried so the refusal is
// session-linkable.
func refuseFollowupRRMismatch(ctx context.Context, cfg FollowupConfig, sessionRRID, rrID, user, sessionID string) error {
	emitFollowupAudit(ctx, cfg.Auditor, audit.EventFollowupOutOfScopeRefused, sessionRRID, user, map[string]string{
		"reason":          "rr_id_mismatch",
		"rr_id":           sanitization.SanitizeForLog(sessionRRID),
		"requested_rr_id": sanitization.SanitizeForLog(rrID),
		"mcp_session_id":  sessionID,
	})
	return fmt.Errorf("follow-up query rr_id %q does not match the session's remediation %q", rrID, sessionRRID)
}

// emitFollowupAudit emits one followup.* event with rr_id correlation
// (CC7.2 reconstruction joins on the correlation id).
func emitFollowupAudit(ctx context.Context, emitter audit.Emitter, eventType audit.EventType, rrID, user string, detail map[string]string) {
	if emitter == nil {
		return
	}
	safe := make(map[string]string, len(detail)+2)
	for k, v := range detail {
		safe[k] = sanitization.SanitizeForLog(v)
	}
	safe["session_class"] = "followup"
	if _, ok := safe["rr_id"]; !ok && rrID != "" {
		safe["rr_id"] = sanitization.SanitizeForLog(rrID)
	}
	emitter.Emit(ctx, &audit.Event{
		Type:          eventType,
		CorrelationID: rrID,
		UserID:        user,
		Detail:        safe,
	})
}
