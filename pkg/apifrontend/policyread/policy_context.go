package policyread

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/projection"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// policyContextCapability is the named SAR capability for the policy-context
// read. It is deliberately distinct from kubernaut_read_policy_scope: that
// grant covers scope metadata, while this read additionally discloses the
// operator-authored Rego source (AC-6 least privilege).
const policyContextCapability = "kubernaut_read_policy_context"

// ListPolicyContext returns the two-engine, policy-centric Console projection
// (#2772): revision, threshold, ConfigMap timestamp, health, capped Rego
// source and bounded recorded evaluations. It fails closed on every
// unavailable source; health is never coerced to healthy.
func (s *Service) ListPolicyContext(ctx context.Context, user *auth.UserIdentity) (page PolicyContextPage, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !projection.AuditBoundaryRequested(ctx) {
			// #2793: the policy-context read has no cluster dimension in its
			// contract, so the audit event records no cluster identity.
			s.emitRead(ctx, user, audit.EventConsolePolicyContextRead, "", state, "", "")
		}
	}()

	if err = s.authorizeCapability(ctx, user, policyContextCapability); err != nil {
		state = StateOf(err)
		return stateOnlyPolicyContext(state), err
	}
	if s.dependencies.PolicyContext == nil {
		state = inventory.StateUnavailable
		return stateOnlyPolicyContext(state), stateError(state, errors.New("policy context source unavailable"))
	}
	if s.dependencies.History == nil {
		state = inventory.StateUnavailable
		return stateOnlyPolicyContext(state), stateError(state, errors.New("policy context history source unavailable"))
	}

	operationCtx, cancel := context.WithTimeout(ctx, DefaultInventoryOperationTimeout)
	defer cancel()
	guardCtx, release, err := s.dependencies.PolicyContextReadGuard.Acquire(operationCtx)
	if err != nil {
		state = inventory.StateUnavailable
		return stateOnlyPolicyContext(state), stateError(state, err)
	}
	defer release()

	configs, err := s.dependencies.PolicyContext.ReadPolicyContext(guardCtx, s.config.Namespace)
	if err != nil {
		state = inventory.StateUnavailable
		return stateOnlyPolicyContext(state), stateError(state, fmt.Errorf("read policy context: %w", err))
	}
	// Validate the cheap engine set before the cluster-wide history scan.
	aiConfig, spConfig, err := validatePolicyEngineConfigs(configs)
	if err != nil {
		state = inventory.StateUnavailable
		return stateOnlyPolicyContext(state), stateError(state, err)
	}
	evaluations, health, err := s.readPolicyContextEvaluations(guardCtx)
	if err != nil {
		state = StateOf(err)
		return stateOnlyPolicyContext(state), err
	}
	engines := s.projectPolicyEngines(aiConfig, spConfig, evaluations, health)

	observedAt := time.Now().UTC()
	page = PolicyContextPage{
		APIVersion:   PolicyContextAPIVersion,
		Kind:         PolicyContextKind,
		State:        inventory.StateSuccess,
		Source:       PolicyContextSourceName,
		ObservedAt:   observedAt,
		Freshness:    inventory.Freshness{State: inventory.FreshnessFresh, AsOf: observedAt},
		Completeness: inventory.CompletenessComplete,
		Engines:      engines,
	}
	state = page.State
	return page, nil
}

// EmitPolicyContextAudit records the final HTTP outcome of a policy-context
// read. The read has no caller filters and no resource identity, so the event
// carries only result state and actor/request attribution.
func (s *Service) EmitPolicyContextAudit(ctx context.Context, user *auth.UserIdentity, state inventory.State) {
	// #2793: the policy-context read has no cluster dimension in its
	// contract, so the audit event records no cluster identity.
	s.emitRead(ctx, user, audit.EventConsolePolicyContextRead, "", state, "", "")
}

func stateOnlyPolicyContext(state inventory.State) PolicyContextPage {
	return PolicyContextPage{
		APIVersion:   PolicyContextAPIVersion,
		Kind:         PolicyContextKind,
		State:        state,
		Source:       PolicyContextSourceName,
		Completeness: inventory.CompletenessPartial,
	}
}

// validatePolicyEngineConfigs enforces the source contract before the
// cluster-wide history scan: exactly two known, distinct engines, an
// AIAnalysis threshold, no SignalProcessing threshold, and paired update
// metadata. Any violation fails the read closed.
func validatePolicyEngineConfigs(configs []PolicyConfig) (PolicyConfig, PolicyConfig, error) {
	if len(configs) != 2 {
		return PolicyConfig{}, PolicyConfig{}, fmt.Errorf("exactly two policy engines are required, got %d", len(configs))
	}
	byType := make(map[string]PolicyConfig, len(configs))
	for _, config := range configs {
		if config.Type != PolicyEngineAIAnalysis && config.Type != PolicyEngineSignalProcessing {
			return PolicyConfig{}, PolicyConfig{}, fmt.Errorf("unknown policy engine %q", config.Type)
		}
		if _, exists := byType[config.Type]; exists {
			return PolicyConfig{}, PolicyConfig{}, fmt.Errorf("duplicate policy engine %q", config.Type)
		}
		byType[config.Type] = config
	}
	aiConfig := byType[PolicyEngineAIAnalysis]
	if aiConfig.Threshold == nil {
		return PolicyConfig{}, PolicyConfig{}, fmt.Errorf("AIAnalysis policy threshold is required")
	}
	spConfig := byType[PolicyEngineSignalProcessing]
	if spConfig.Threshold != nil {
		return PolicyConfig{}, PolicyConfig{}, fmt.Errorf("SignalProcessing must not carry a policy threshold")
	}
	for _, config := range configs {
		if (config.UpdatedAt == nil) != (config.UpdatedAtSource == "") {
			return PolicyConfig{}, PolicyConfig{}, fmt.Errorf("policy engine %q must pair updatedAt with updatedAtSource", config.Type)
		}
	}
	return aiConfig, spConfig, nil
}

// projectPolicyEngines builds the deterministic AIAnalysis-then-SignalProcessing
// projection from configs that validatePolicyEngineConfigs has accepted.
func (s *Service) projectPolicyEngines(aiConfig, spConfig PolicyConfig, evaluations []HistoricalEvaluation, aiHealth PolicyHealth) []PolicyEngineContext {
	engines := make([]PolicyEngineContext, 0, 2)
	engines = append(engines, s.projectPolicyEngine(aiConfig, aiHealth, evaluations))
	engines = append(engines, s.projectPolicyEngine(spConfig, PolicyHealth{
		Status: PolicyHealthUnknown,
		Source: SPHealthSource,
	}, []HistoricalEvaluation{}))
	return engines
}

func (s *Service) projectPolicyEngine(config PolicyConfig, health PolicyHealth, evaluations []HistoricalEvaluation) PolicyEngineContext {
	if evaluations == nil {
		evaluations = []HistoricalEvaluation{}
	}
	source, truncated := boundedPolicySource(config.Content, DefaultPolicySourceBytes)
	return PolicyEngineContext{
		Type:              config.Type,
		ConfigMapName:     config.ConfigMapName,
		ConfigMapKey:      config.ConfigMapKey,
		Revision:          revision(config.Content),
		RevisionSource:    RevisionSourceConfigMapContent,
		UpdatedAt:         config.UpdatedAt,
		UpdatedAtSource:   config.UpdatedAtSource,
		Threshold:         cloneThreshold(config.Threshold),
		Health:            health,
		Source:            source,
		SourceTruncated:   truncated,
		RecentEvaluations: evaluations,
	}
}

func cloneThreshold(threshold *Threshold) *Threshold {
	if threshold == nil {
		return nil
	}
	cloned := *threshold
	return &cloned
}

// boundedPolicySource caps the read-only Rego disclosure without splitting a
// UTF-8 sequence. The cap is a response-safety default, never an evaluator
// limit.
func boundedPolicySource(value []byte, maxBytes int64) (string, bool) {
	if maxBytes <= 0 {
		maxBytes = DefaultPolicySourceBytes
	}
	if int64(len(value)) <= maxBytes {
		return string(value), false
	}
	truncated := value[:maxBytes]
	// The stored ConfigMap value is a Go string and therefore valid UTF-8, so
	// only the boundary rune can be split. At most utf8.UTFMax validations are
	// needed; each walks the prefix once, not once per removed byte.
	for i := 0; i < utf8.UTFMax && len(truncated) > 0 && !utf8.Valid(truncated); i++ {
		truncated = truncated[:len(truncated)-1]
	}
	return string(truncated), true
}

// readPolicyContextEvaluations traverses the AIAnalysis records once and
// returns the bounded newest-first evaluations plus the engine health derived
// from the newest record. It intentionally does not require a resolvable
// target identity: the policy-centric projection needs only the persisted
// policy evaluation and the remediation correlation.
func (s *Service) readPolicyContextEvaluations(ctx context.Context) ([]HistoricalEvaluation, PolicyHealth, error) {
	limit := s.historyLimit
	if limit <= 0 || limit > DefaultHistoryLimit {
		limit = DefaultHistoryLimit
	}
	collector := &boundedEvaluations{limit: limit}
	tracker := &policyObservationTracker{}

	visit := func(record aianalysisv1.AIAnalysis) error {
		s.observePolicyRecord(record, collector, tracker)
		return nil
	}

	var err error
	if streaming, ok := s.dependencies.History.(StreamingHistorySource); ok {
		err = streaming.ForEachAIAnalysis(ctx, visit)
	} else {
		var records []aianalysisv1.AIAnalysis
		records, err = s.dependencies.History.ListAIAnalysis(ctx)
		if err == nil {
			for _, record := range records {
				if visitErr := visit(record); visitErr != nil {
					return nil, PolicyHealth{}, stateError(inventory.StateUnavailable, visitErr)
				}
			}
		}
	}
	if err != nil {
		return nil, PolicyHealth{}, stateError(inventory.StateUnavailable, fmt.Errorf("list AIAnalysis history: %w", err))
	}
	return collector.items, tracker.health(), nil
}

// observePolicyRecord feeds one AIAnalysis record to the health tracker and,
// when it persisted a policy evaluation, to the bounded evaluation collector.
func (s *Service) observePolicyRecord(record aianalysisv1.AIAnalysis, collector *boundedEvaluations, tracker *policyObservationTracker) {
	observedAt := objectTime(record.CreationTimestamp, record.Status.CompletedAt)
	tracker.observe(record, observedAt)
	if evaluation, ok := s.policyEvaluation(record, observedAt); ok {
		collector.add(evaluation)
	}
}

// policyObservationTracker retains the newest record for which an evaluation
// ran. A non-nil Approval covers both auto-approved and approval-required
// outcomes; ApprovalContext exists only for approval-required results, so it
// must not gate health. In-flight and evaluation-failure records have a nil
// Approval and are skipped.
type policyObservationTracker struct {
	newest *aianalysisv1.AIAnalysis
	key    string
	at     time.Time
}

func (t *policyObservationTracker) observe(record aianalysisv1.AIAnalysis, observedAt time.Time) {
	if record.Status.Approval == nil {
		return
	}
	key := record.Namespace + "/" + record.Name
	if t.newest != nil && !newerAIAnalysis(observedAt, key, t.at, t.key) {
		return
	}
	copied := record
	t.newest = &copied
	t.key = key
	t.at = observedAt
}

func (t *policyObservationTracker) health() PolicyHealth {
	if t.newest == nil || t.newest.Status.InvestigationMetadata == nil {
		// "No evaluation ran" and "no DegradedMode recorded" are both unknown,
		// never healthy.
		return PolicyHealth{Status: PolicyHealthUnknown, Source: HealthSourceNotRecorded}
	}
	status := PolicyHealthHealthy
	if t.newest.Status.InvestigationMetadata.DegradedMode {
		status = PolicyHealthDegraded
	}
	observedAt := t.at.UTC()
	return PolicyHealth{Status: status, Source: AIAnalysisHealthSource, ObservedAt: &observedAt}
}

// newerAIAnalysis is a strict weak order: timestamp descending, then
// namespaced name ascending so traversal order cannot change health.
func newerAIAnalysis(observedAt time.Time, key string, currentAt time.Time, currentKey string) bool {
	if !observedAt.Equal(currentAt) {
		return observedAt.After(currentAt)
	}
	return key < currentKey
}

func (s *Service) policyEvaluation(record aianalysisv1.AIAnalysis, observedAt time.Time) (HistoricalEvaluation, bool) {
	if record.Status.Approval == nil || record.Status.Approval.ApprovalContext == nil ||
		record.Status.Approval.ApprovalContext.PolicyEvaluation == nil {
		return HistoricalEvaluation{}, false
	}
	policy := record.Status.Approval.ApprovalContext.PolicyEvaluation
	evaluation := HistoricalEvaluation{
		Source:       "AIAnalysis",
		ObservedAt:   observedAt.UTC(),
		PolicyHash:   normalizedPolicyHash(bounded(policy.PolicyHash, 128)),
		MatchedRules: boundedStrings(policy.MatchedRules, 16, 128),
		Decision:     string(policy.Decision),
	}
	// Only issue a case identity/link the audit-lifecycle target can actually
	// resolve. The CRD does not validate RemediationRequestRef.Name, so an
	// over-long or injection-bearing id is omitted rather than producing a
	// dead/400 link or a schema-invalid page.
	if correlationID := aiCorrelationID(record); auditlifecycle.ValidCorrelationID(correlationID) {
		evaluation.CaseID = correlationID
		if !s.config.DisableCaseLinks {
			evaluation.CaseLink = s.caseLink(correlationID)
		}
	}
	return evaluation, true
}

// normalizedPolicyHash renders the persisted evaluator hash in the same form
// as PolicyEngineContext.revision so the Console can compare them directly.
// The evaluator persists bare hex (BR-AI-030); the Console revision is
// sha256:-prefixed. Non-hash values pass through unchanged.
func normalizedPolicyHash(hash string) string {
	if len(hash) != 64 {
		return hash
	}
	for _, r := range hash {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return hash
		}
	}
	return "sha256:" + strings.ToLower(hash)
}

// aiCorrelationID mirrors the AIAnalysis audit correlation rule
// (DD-AUDIT-CORRELATION-001): RemediationRequestRef.Name, falling back to the
// deprecated RemediationID.
func aiCorrelationID(record aianalysisv1.AIAnalysis) string {
	if record.Spec.RemediationRequestRef.Name != "" {
		return record.Spec.RemediationRequestRef.Name
	}
	return record.Spec.RemediationID
}

// caseLink is the server-issued authorized case reference (the #2584
// inventoryLink precedent — no browser joins). The audit-lifecycle target
// enforces kubernaut_get_audit_trail independently; issuing the link does not
// imply the caller holds that separate capability.
func (s *Service) caseLink(correlationID string) string {
	return strings.TrimRight(s.config.BasePath, "/") + "/audit/lifecycle?correlation_id=" + url.QueryEscape(correlationID)
}

// boundedEvaluations keeps at most limit newest-first evaluations while the
// source traversal continues, so a large AIAnalysis corpus never accumulates
// in memory.
type boundedEvaluations struct {
	limit int
	items []HistoricalEvaluation
}

// policyContextEvaluationLess is a total order over every projected field plus
// the tie-breakers below, so an arbitrary source traversal order cannot change
// the retained set at the bound.
func policyContextEvaluationLess(a, b HistoricalEvaluation) bool {
	if !a.ObservedAt.Equal(b.ObservedAt) {
		return a.ObservedAt.After(b.ObservedAt)
	}
	if a.CaseID != b.CaseID {
		return a.CaseID < b.CaseID
	}
	if a.PolicyHash != b.PolicyHash {
		return a.PolicyHash < b.PolicyHash
	}
	if a.Decision != b.Decision {
		return a.Decision < b.Decision
	}
	return matchedRulesLess(a.MatchedRules, b.MatchedRules)
}

// matchedRulesLess compares arrays element by element, then by length. A
// delimiter join would collide for rule strings containing the delimiter.
func matchedRulesLess(a, b []string) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

func (b *boundedEvaluations) add(evaluation HistoricalEvaluation) {
	b.items = append(b.items, evaluation)
	sort.SliceStable(b.items, func(i, j int) bool {
		return policyContextEvaluationLess(b.items[i], b.items[j])
	})
	if len(b.items) > b.limit {
		b.items = b.items[:b.limit]
	}
}
