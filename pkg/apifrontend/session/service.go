package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8sretry "k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	adksession "google.golang.org/adk/v2/session"

	v1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/security"
)

// validCRDName matches a DNS label (lowercase alphanumeric and '-', must
// start/end with alphanumeric, max 253 chars). Dots are intentionally excluded
// to keep session IDs as simple labels rather than full DNS subdomains.
var validCRDName = regexp.MustCompile(`^[a-z0-9]([a-z0-9\-]{0,251}[a-z0-9])?$`)

// Label keys used on InvestigationSession CRDs.
const (
	LabelUser      = "kubernaut.ai/user"
	LabelRRName    = "kubernaut.ai/rr-name"
	LabelPhase     = "kubernaut.ai/phase"
	LabelManagedBy = "app.kubernetes.io/managed-by"
)

// FieldIndexRRName is the field index path for InvestigationSession's
// spec.remediationRequestRef.name, used for MatchingFields queries.
const FieldIndexRRName = "spec.remediationRequestRef.name"

// RegisterFieldIndexes registers required field indexes on the given manager's
// cache for InvestigationSession lookups by spec.remediationRequestRef.name.
func RegisterFieldIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	return indexer.IndexField(ctx, &v1alpha1.InvestigationSession{}, FieldIndexRRName,
		func(obj client.Object) []string {
			is, ok := obj.(*v1alpha1.InvestigationSession)
			if !ok {
				return nil
			}
			if is.Spec.RemediationRequestRef.Name == "" {
				return nil
			}
			return []string{is.Spec.RemediationRequestRef.Name}
		},
	)
}

// StateKeyCreateConfig is the session state key used to pass CRD creation
// parameters from the caller into the Create method. The value must be a
// *CreateConfig. The key uses the "temp:" prefix so ADK strips it after
// the invocation completes.
const StateKeyCreateConfig = "temp:af_create_config"

// CreateConfig holds the parameters needed to create an InvestigationSession
// CRD alongside the ADK in-memory session.
type CreateConfig struct {
	OwnerRef       metav1.OwnerReference
	A2ATaskID      string
	UserIdentity   v1alpha1.SessionUser
	JoinMode       v1alpha1.SessionJoinMode
	RemediationRef v1alpha1.ObjectRef
}

// CRDSessionService wraps ADK's InMemoryService as a delegate, syncing
// InvestigationSession CRD metadata on each session lifecycle operation.
// Session objects returned by Create/Get/List are the delegate's native types,
// which satisfies the InMemoryService.AppendEvent type assertion on *session.
type CRDSessionService struct {
	delegate       adksession.Service
	client         client.Client
	apiReader      client.Reader
	scheme         *runtime.Scheme
	namespace      string
	logger         logr.Logger
	auditor        audit.Emitter
	sessionsActive *prometheus.GaugeVec

	mu              sync.RWMutex
	crdIndex        map[string]string                // sessionID -> CRD name
	crdOwners       map[string]string                // CRD name -> sessionID (reverse of crdIndex; lets CRD-name-keyed flows resolve tracked sessions)
	crdMaterialized map[string]bool                  // sessionID -> the CRD was actually created (MaterializeCRD / early-CRD paths); distinguishes retention deletion from a never-materialized active session in the prune sweep
	sessionPhases   map[string]v1alpha1.SessionPhase // CRD name -> last gauge phase (mirrors incSessionGauge so the retention wipe can decrement; keyed by CRD name because both the wipe and the forced-transition paths see the CRD name)
	pendingConfigs  map[string]*CreateConfig         // sessionID -> deferred CreateConfig; cleaned on Delete(). Since #1293, MaterializeCRD is deprecated so entries persist until session deletion (bounded by active session count).
	appNames        map[string]string                // sessionID -> ADK AppName the session was created under (#2903: transcript reads address the store by it)
	retentionLinks  map[string]retentionLink         // sessionID -> CRD generation a redelivery session is retention-bound to but does NOT own (A2A redelivery over a claimed CRD; CodeRabbit r5027845921) — the read-time backstop checks this link so a retention-deleted CRD ends replay for the redelivery session too; cleared in Delete and the sweep
	crdUIDs         map[string]types.UID             // CRD name -> UID of the generation this process registered/verified (ocr-gate round-15): binds the retention check to the exact CRD generation so a replacement reusing the name cannot resurrect an expired redelivery's transcript
	// phaseLocks serializes each session's commit + gauge effects
	// (CodeRabbit r5027208770): two transitions can commit in order but
	// invoke their gauge callbacks in reverse, leaving the gauge at an
	// intermediate phase while the CRD holds the final one. Holding the
	// per-CRD lock across the whole UpdatePhase/forceSessionPhase body
	// (attempt, commit, gauge move) makes the callback order follow the
	// lock order, which follows the commit order.
	//
	// Growth note (OCR round-7): entries are never deleted — one mutex
	// per distinct CRD name persists for the process lifetime
	// (~O(sessions ever served), accepted). Deleting a held mutex from
	// the sync.Map mid-transition would let a concurrent LoadOrStore
	// create a second lock for the same name and break the
	// serialization; eviction would require the lock itself to track
	// holders. The bounded alternative — keying by sessionID-keyed state
	// that IS swept — reintroduces the same problem after a sweep. If
	// long-lived-process growth ever matters, replace with a refcounted
	// lock pool.
	phaseLocks sync.Map
	// phaseCommitHook is a test-only seam fired between a transition's
	// successful commit and its gauge move (OWNER-015): it lets the
	// interleaving test pause the first transition exactly where the
	// out-of-order-callback bug lives. Nil in production (zero cost).
	// Guarded by mu (OCR round-7: the test installs/clears it while
	// transitions are in flight). The hook runs while the per-CRD
	// phase lock is HELD — a hook that waits on the same session's next
	// transition will deadlock; wait on test channels instead.
	phaseCommitHook func()
}

// NewCRDSessionService creates a new CRDSessionService. The delegate should
// typically be adksession.InMemoryService(). The auditor may be nil to disable
// audit emission (e.g. in tests).
func NewCRDSessionService(delegate adksession.Service, c client.Client, scheme *runtime.Scheme, ns string, opts ...Option) *CRDSessionService {
	svc := &CRDSessionService{
		delegate:        delegate,
		client:          c,
		scheme:          scheme,
		namespace:       ns,
		logger:          logr.Discard(),
		crdIndex:        make(map[string]string),
		crdOwners:       make(map[string]string),
		crdMaterialized: make(map[string]bool),
		sessionPhases:   make(map[string]v1alpha1.SessionPhase),
		pendingConfigs:  make(map[string]*CreateConfig),
		appNames:        make(map[string]string),
		retentionLinks:  make(map[string]retentionLink),
		crdUIDs:         make(map[string]types.UID),
	}
	for _, o := range opts {
		o(svc)
	}
	svc.logger.Info("WARNING: session hydration from CRDs is NOT active — pod restart will lose in-memory sessions (deferred to PR7, issue #1451)")
	return svc
}

// retentionLink pins the CRD GENERATION a redelivery session is
// retention-bound to (ocr-gate round-15; CodeRabbit 5033786477,
// 5033846594): the name locates the CRD, the UID binds it to the exact
// generation — a replacement CRD reusing the name must NOT resurrect the
// expired redelivery's transcript. An empty UID (generation recorded
// before this process captured it) falls back to the name-only check.
type retentionLink struct {
	crdName string
	uid     types.UID
}

// Option configures optional dependencies on CRDSessionService.
type Option func(*CRDSessionService)

// WithLogger injects a logr.Logger for structured diagnostics.
func WithLogger(l logr.Logger) Option {
	return func(s *CRDSessionService) {
		if l.GetSink() != nil {
			s.logger = l
		}
	}
}

// WithAuditor injects an audit.Emitter for FedRAMP AU-2/AU-12 compliance.
func WithAuditor(e audit.Emitter) Option {
	return func(s *CRDSessionService) { s.auditor = e }
}

// WithSessionsActive injects the af_sessions_active gauge for observability.
func WithSessionsActive(g *prometheus.GaugeVec) Option {
	return func(s *CRDSessionService) { s.sessionsActive = g }
}

// WithAPIReader injects a cache-bypassing reader (DD-STATUS-001 pattern from
// kubernaut). When set, UpdatePhase uses it for the initial Get to avoid
// stale-cache reads that break optimistic locking.
func WithAPIReader(r client.Reader) Option {
	return func(s *CRDSessionService) { s.apiReader = r }
}

// getReader returns the cache-bypassing apiReader if available, falling back
// to the cached client. This mirrors kubernaut's DD-STATUS-001 pattern where
// all read-before-write operations use an uncached reader.
func (s *CRDSessionService) getReader() client.Reader {
	if s.apiReader != nil {
		return s.apiReader
	}
	return s.client
}

// Create delegates session creation to the in-memory service and stores the
// CRD creation config for later materialization. No K8s CRD is created until
// MaterializeCRD is called (typically after kubernaut_remediate produces a real RR).
// The CRD creation config is read from req.State[StateKeyCreateConfig].
func (s *CRDSessionService) Create(ctx context.Context, req *adksession.CreateRequest) (*adksession.CreateResponse, error) {
	var cfg *CreateConfig
	if req.State != nil {
		if v, ok := req.State[StateKeyCreateConfig]; ok {
			cfg, ok = v.(*CreateConfig)
			if !ok {
				return nil, fmt.Errorf("invalid create config type: %T", v)
			}
		}
	}

	crdName := req.SessionID
	if crdName == "" {
		crdName = fmt.Sprintf("isess-%d", time.Now().UnixNano())
	}
	if !validCRDName.MatchString(crdName) {
		return nil, fmt.Errorf("invalid session ID %q: must be a valid RFC 1123 subdomain", crdName)
	}

	// CRD creation is deferred until MaterializeCRD, which is called by the
	// kubernaut_remediate after-callback once a real RemediationRequest exists.
	// A2A sessions exist to remediate; no CRD is created for sessions that
	// never produce an RR (incomplete/error/misuse).
	resp, err := s.delegate.Create(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("delegate create: %w", err)
	}

	// #2947, BR-SESS-026: a session now exists — this is the fresh-start
	// ground truth, marked after delegate success so a failed Create never
	// overclaims (late failures past this point underclaim, never overclaim).
	FreshStartDecisionFromContext(ctx).MarkStarted()

	// Early-CRD linkage + per-CRD phase lock (OCR round-7 pass-4/5): see
	// linkedTaskCRDMode for the linkage contract. acquireLinkageLock
	// returns with mu HELD and the phase lock held; the s.mu.Unlock()
	// below releases mu, and unlockPhase is called at the same boundary
	// (not deferred to function end — the lock must not span the logging
	// and audit emissions that follow, or a slow audit sink blocks
	// transitions on the same CRD; OCR round-7 pass-6).
	effName, retentionTarget, unlockPhase := s.acquireLinkageLock(cfg, crdName)
	// Generation binding for EVERY session (CodeRabbit 5037493481): the
	// retentionLink pins the CRD generation the session is bound to —
	// claim mode binds the linked task CRD, retention mode the shared
	// CRD it does not own, and the deferred self-named mode binds its
	// own (not-yet-existing) name with an empty UID (name-only) until
	// MaterializeCRD refreshes the binding. verifyRetentionState then
	// rejects a REPLACEMENT generation reusing the name for every
	// materialized session, not only retention-mode redeliveries.
	bindName := effName
	if retentionTarget != "" {
		// RETENTION mode (r5027845921): a redelivery session over a
		// claimed CRD enforces the same retention boundary via
		// retentionLinks without claiming the name (single-driver).
		bindName = retentionTarget
	}
	s.retentionLinks[resp.Session.ID()] = retentionLink{
		crdName: bindName,
		uid:     s.crdUIDs[bindName],
	}
	s.crdIndex[resp.Session.ID()] = effName
	s.crdOwners[effName] = resp.Session.ID()
	if cfg != nil {
		s.pendingConfigs[resp.Session.ID()] = cfg
	}
	s.appNames[resp.Session.ID()] = req.AppName
	// Take-once on any stale entry for this crdName (a deleted session's
	// CRD name reused by a new session): the old label is decremented
	// before the new Active count lands, so the gauge can never double-
	// count one CRD name (OCR round-4). The materialized flag resets too:
	// the new session starts unmaterialized regardless of the prior
	// session's lifecycle state — unless the early-CRD linkage above
	// found a live task CRD, in which case this session IS materialized.
	delete(s.crdMaterialized, resp.Session.ID())
	if effName != crdName {
		s.crdMaterialized[resp.Session.ID()] = true
	}
	if stale, existed := s.sessionPhases[effName]; existed {
		s.decSessionGauge(string(stale))
	}
	s.sessionPhases[effName] = v1alpha1.SessionPhaseActive
	// The gauge increment runs INSIDE the critical section: a concurrent
	// Delete or retention wipe that takes the sessionPhases entry cannot
	// interleave between the entry write and the increment, so the
	// take-once design can never dec an uncounted session or leak an
	// increment (OCR round-4).
	s.incSessionGauge(string(v1alpha1.SessionPhaseActive))
	s.mu.Unlock()
	unlockPhase()

	s.logger.Info("session created (CRD deferred until kubernaut_remediate)",
		"session_id", resp.Session.ID(),
		"crd_name", effName,
		"user", req.UserID,
	)
	// session_id carries the CRD name
	// everywhere — the ADK session UUID is a different identity and left
	// reconstruction unable to join the trail to the CRD.
	auditDetail := map[string]string{
		"session_id": effName,
		"crd_name":   effName,
		"phase":      string(v1alpha1.SessionPhaseActive),
	}
	if cfg != nil {
		auditDetail["a2a_task_id"] = cfg.A2ATaskID
		auditDetail["join_mode"] = string(cfg.JoinMode)
		auditDetail["user_identity"] = cfg.UserIdentity.Username
	}
	s.emitAudit(ctx, audit.EventSessionCreated, req.UserID, auditDetail)
	return resp, nil
}

// Get delegates to the in-memory service. Sessions are invalidated on pod
// restart since the in-memory delegate is not hydrated from CRDs. CRD
// reconciliation will transition orphaned sessions to Disconnected via the
// TTL controller. Full session hydration is deferred to PR7.
func (s *CRDSessionService) Get(ctx context.Context, req *adksession.GetRequest) (*adksession.GetResponse, error) {
	return s.delegate.Get(ctx, req)
}

// TranscriptRequest is the filtered transcript read for the Console
// session-transcript as-of read (#2903, BR-INTERACTIVE-013). After is the
// inclusive timestamp floor; NumRecentEvents is the most-recent-N window
// applied AFTER the floor (floor-then-tail, composed client-side in
// GetTranscript so a cut floor-qualifying event is always visible).
// Cursor is the backward-paging bound: an opaque message_id
// previously served for this session; the window is composed over events
// strictly below the cursor's boundary event (floor, then cursor bound,
// then tail). Empty means no bound.
type TranscriptRequest struct {
	SessionID       string
	UserID          string
	After           time.Time
	NumRecentEvents int
	Cursor          string
}

// TranscriptResult is the outcome of a filtered transcript read: the stored
// events within the inclusive after floor and the tail window, whether the
// window cut floor-passing events, and per-tie-group sequence offsets.
type TranscriptResult struct {
	Events []adksession.Event
	// SeqOffsets maps each tie-group key cut by the tail window
	// (invocation_id + "\x1f" + UTC-nanoseconds, the same key the live
	// bridge and the projection use) to the number of parts its dropped
	// events consumed — the live bridge's group-base for that key at the
	// window start. Nil when nothing was cut.
	SeqOffsets map[string]int
	Truncated  bool
}

// ResolveOwner returns the owning username for a session (#2903,
// BR-INTERACTIVE-013 SC-1): pendingConfigs first (the deferred CreateConfig
// persists until Delete), then the CRD record via crdIndex. A missing
// session returns an error wrapping adksession.ErrNotFound — fail closed,
// never an empty owner that would widen the ownership check.
func (s *CRDSessionService) ResolveOwner(ctx context.Context, sessionID string) (string, error) {
	if sessionID == "" {
		return "", fmt.Errorf("resolve owner: %w", adksession.ErrNotFound)
	}
	s.mu.RLock()
	cfg, hasCfg := s.pendingConfigs[sessionID]
	crdName, hasCRD := s.crdIndex[sessionID]
	s.mu.RUnlock()
	if hasCfg && cfg.UserIdentity.Username != "" {
		return cfg.UserIdentity.Username, nil
	}
	reader := s.getReader()
	if !hasCRD || reader == nil {
		// No in-process record and no derivable CRD: the session is absent
		// from this process-bound store (unknown, or lost to a restart).
		return "", fmt.Errorf("resolve owner for session %q: %w", sessionID, adksession.ErrNotFound)
	}
	var existing v1alpha1.InvestigationSession
	if err := reader.Get(ctx, types.NamespacedName{Name: crdName, Namespace: s.namespace}, &existing); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Errorf("resolve owner for session %q: %w", sessionID, adksession.ErrNotFound)
		}
		return "", fmt.Errorf("resolve owner for session %q: %w", sessionID, err)
	}
	if existing.Spec.UserIdentity.Username != "" {
		return existing.Spec.UserIdentity.Username, nil
	}
	return "", fmt.Errorf("resolve owner for session %q: %w", sessionID, adksession.ErrNotFound)
}

// verifyRetentionState is the enforcement backstop for the transcript
// read (CodeRabbit round-5): if the session's CRD was materialized, verify
// it still exists via the UNCACHED reader (getReader: apiReader when
// wired, production always wires it via WithAPIReader). A transient sweep
// failure (the TTL reconciler's delete-then-sweep call) can leave the
// process-local entries intact after the CRD is gone; this uncached check
// closes that gap — the informer cache could still hold the deleted CRD
// (stale-cache miss), which is exactly the state the backstop exists to
// catch (CodeRabbit round-5 rejection of the cached variant).
func (s *CRDSessionService) verifyRetentionState(ctx context.Context, sessionID string) error {
	s.mu.RLock()
	_, isMaterialized := s.crdMaterialized[sessionID]
	crdName, hasCRDName := s.crdIndex[sessionID]
	var link retentionLink
	var hasRetention bool
	if l, ok := s.retentionLinks[sessionID]; ok {
		link, hasRetention = l, true
	}
	s.mu.RUnlock()
	// The retention-link path (r5027845921): a redelivery session bound
	// to a CRD claimed by another live session enforces the same
	// retention boundary — its link points at a DIFFERENT name than its
	// own deferred self-name, so the uncached check reads the bound CRD.
	// (CodeRabbit 5037493481: claim/self/takeover sessions bind their OWN
	// registered name — the name matches and the generation UID check
	// below applies; a genuinely unmaterialized deferred session still
	// returns early, its name-only binding carrying an empty UID.)
	if hasRetention && crdName != link.crdName {
		crdName, isMaterialized = link.crdName, true
	}
	if !isMaterialized || !hasCRDName {
		return nil
	}
	reader := s.getReader()
	if reader == nil {
		return nil
	}
	var crd v1alpha1.InvestigationSession
	if err := reader.Get(ctx, types.NamespacedName{Name: crdName, Namespace: s.namespace}, &crd); err != nil {
		if apierrors.IsNotFound(err) {
			// The CRD is gone: retention deletion (or manual deletion)
			// — fail closed not_found, matching the pinned spec.
			return fmt.Errorf("transcript read for session %q: %w", sessionID, adksession.ErrNotFound)
		}
		// Transient read error: fail closed unavailable (the transcript
		// must not serve when its retention state cannot be verified).
		return fmt.Errorf("transcript read for session %q: verify retention state: %w", sessionID, err)
	}
	// Generation check (ocr-gate round-15): the CRD exists under the
	// bound name, but if its UID differs from the generation the link
	// recorded, the bound generation was deleted and REPLACED — the
	// redelivery's retention boundary has passed, so the read fails
	// closed not_found exactly as if the CRD were gone. An empty
	// recorded UID (generation registered before capture) keeps the
	// name-only behavior.
	if hasRetention && link.uid != "" && crd.UID != link.uid {
		return fmt.Errorf("transcript read for session %q: %w", sessionID, adksession.ErrNotFound)
	}
	return nil
}

// TranscriptDefaultTail mirrors sessiontranscript.DefaultTailLimit for the
// exported GetTranscript seam (the sessiontranscript package cannot be
// imported here — import cycle via crdSessionSource). The two constants
// govern the same user-visible default tail, so their equality is pinned
// by a cross-package guard test in transcript_source_2903_test.go
// (ocr-gate round-16): tuning one without the other fails the suite
// instead of silently diverging.
const TranscriptDefaultTail = 200

// GetTranscript reads the owner's stored events and composes the window
// client-side (#2903, #2908 CodeRabbit round-3): the inclusive after floor
// applies FIRST (events with Timestamp >= after), then the most-recent-N
// tail window. A cut of floor-passing events is always visible via
// Truncated, and SeqOffsets carries the live bridge's group-base advance
// for the tie groups the cut dropped, so replayed message_id values are
// stable across tail sizes. The read fetches the full session history
// (two O(history) allocations, bounded by the 60m default session)
// because the pinned ADK store cannot compose the window correctly
// under out-of-order appends.
func (s *CRDSessionService) GetTranscript(ctx context.Context, req TranscriptRequest) (TranscriptResult, error) {
	s.mu.RLock()
	appName, hasApp := s.appNames[req.SessionID]
	s.mu.RUnlock()
	// The appNames guard is the designed fail-closed for the process-bound
	// store: a session absent from the registry is unknown, lost to a
	// restart, or deleted — never an empty stand-in (the pinned spec's
	// not_found). The Delete paths (normal and CRD-name-reuse) clean up
	// appNames atomically with the delegate delete, so a live session's
	// entry is never orphaned (OCR gate).
	if !hasApp || req.UserID == "" || req.SessionID == "" {
		return TranscriptResult{}, fmt.Errorf("transcript read for session %q: %w", req.SessionID, adksession.ErrNotFound)
	}

	// Retention-deletion enforcement backstop (CodeRabbit round-5): if the
	// session's CRD was materialized, verify it still exists before
	// serving.
	if err := s.verifyRetentionState(ctx, req.SessionID); err != nil {
		return TranscriptResult{}, err
	}

	getResp, err := s.delegate.Get(ctx, &adksession.GetRequest{
		AppName:   appName,
		UserID:    req.UserID,
		SessionID: req.SessionID,
	})
	if err != nil {
		return TranscriptResult{}, err
	}

	// Recheck read eligibility after the delegate read (CodeRabbit
	// r5027208763): a concurrent retention sweep or explicit Delete can
	// wipe the process-local entries between the appName capture above
	// and here. The delegate read already succeeded, so without this
	// recheck the response would serve events for a session whose read
	// eligibility was removed mid-read. A vanished entry fails closed
	// not_found; a wipe after this recheck is the ordinary
	// in-flight-read window (the single in-flight response is
	// unavoidable and bounded).
	s.mu.RLock()
	_, stillEligible := s.appNames[req.SessionID]
	s.mu.RUnlock()
	if !stillEligible {
		return TranscriptResult{}, fmt.Errorf("transcript read for session %q: %w", req.SessionID, adksession.ErrNotFound)
	}

	stored := getResp.Session.Events()
	all := make([]adksession.Event, 0, stored.Len())
	for evt := range stored.All() {
		if evt != nil {
			all = append(all, *evt)
		}
	}

	return composeTranscriptWindow(all, req)
}

// composeTranscriptWindow applies the filter chain over the append-ordered
// events: the inclusive after floor first (Timestamp >= after, matching the
// ADK store's !Before boundary); the backward-paging cursor bound
// positionally before the floor — only events strictly below the cursor's
// boundary event reach the window; then the tail window (most recent N).
// A cut of floor-passing events is always visible (truncated), never
// silent. Dropped head events advance the sequence base of their tie group
// so replayed message_id values match the live bridge's group-base
// numbering at every tail size.
//
// Non-projecting entries never strand the walk: state-only (nil-Content)
// events occupy no window slot (zero parts, zero numbering contribution —
// every servable event stays reachable); events whose parts are all nil
// consume sequence slots and stay in the window, so the cut instead
// collapses to the last projectable event — the stored window may then
// exceed tail entries while the wire serves only projectable events, and a
// passed set with nothing projectable collapses to an honest empty
// complete page.
func composeTranscriptWindow(all []adksession.Event, req TranscriptRequest) (TranscriptResult, error) {
	bound := len(all)
	if req.Cursor != "" {
		// Shape guard at the exported seam: production callers validate via
		// sessiontranscript.ValidateQuery, but GetTranscript is exported
		// through SessionStore — a malformed cursor fails closed here
		// before the O(history parts) resolution scan, classified by shape
		// and length, never echoing the raw unvalidated value. (The
		// O(history) store fetch GetTranscript already performs still
		// runs; this guard skips only the resolution hashing.)
		if !cursorIDShape.MatchString(req.Cursor) {
			return TranscriptResult{}, fmt.Errorf("transcript cursor (malformed shape, %d bytes): %w", len(req.Cursor), adksession.ErrNotFound)
		}
		var err error
		bound, err = resolveTranscriptCursor(all, req.Cursor)
		if err != nil {
			return TranscriptResult{}, err
		}
	}
	passed := make([]adksession.Event, 0, len(all))
	for i, evt := range all {
		if i >= bound {
			break
		}
		if evt.Content == nil {
			continue
		}
		if req.After.IsZero() || !evt.Timestamp.Before(req.After) {
			passed = append(passed, evt)
		}
	}

	// Guard the exported seam: production callers validate 1-MaxTailLimit
	// (sessiontranscript.ValidateQuery), but GetTranscript is exported via
	// the SessionStore interface — a non-positive tail must never reach the
	// window arithmetic (a negative value would make passed[cut:] panic).
	tail := req.NumRecentEvents
	if tail < 1 {
		// Mirrors sessiontranscript.DefaultTailLimit (the constant is
		// unimportable here: sessiontranscript imports this package).
		tail = TranscriptDefaultTail
	}

	cut := len(passed) - tail
	if cut < 0 {
		cut = 0
	}
	if last := lastProjectableIndex(passed); last < cut {
		cut = max(last, 0)
	}
	truncated := cut > 0
	window := passed
	var offsets map[string]int
	if truncated {
		window = passed[cut:]
		offsets = make(map[string]int)
		for _, evt := range passed[:cut] {
			offsets[tieGroupKey(evt)] += eventPartCount(evt)
		}
	}
	return TranscriptResult{Events: window, SeqOffsets: offsets, Truncated: truncated}, nil
}

// lastProjectableIndex returns the position of the last event in the
// window set that projects at least one wire event (a non-nil part), or
// -1 when none does. The window cut never sits above this position: a
// page ending on non-projecting entries alone has no continuation key and
// stalls the backward walk.
func lastProjectableIndex(events []adksession.Event) int {
	last := -1
	for i, evt := range events {
		if evt.Content == nil {
			continue
		}
		for _, part := range evt.Content.Parts {
			if part != nil {
				last = i
				break
			}
		}
	}
	return last
}

// tieGroupKey is the (invocation_id, nanosecond timestamp) tie-group key
// shared by the live bridge (event_bridge.go nextMessageID) and the
// transcript projection (sessiontranscript projectPage).
func tieGroupKey(evt adksession.Event) string {
	return evt.InvocationID + "\x1f" + strconv.FormatInt(evt.Timestamp.UTC().UnixNano(), 10)
}

// cursorFingerprintDomain and cursorMessageIDPrefix mirror the
// sessiontranscript composite's domain separator and wire prefix. The
// session package cannot import sessiontranscript (cycle via
// crdSessionSource), so the mirror is pinned to the production composite
// by a cross-package guard test (transcript_cursor_2950_test.go; same
// pattern as TranscriptDefaultTail).
const (
	cursorFingerprintDomain = "session-transcript:"
	cursorMessageIDPrefix   = "st-"
)

// CursorMessageID recomputes the wire message_id composite for one stored
// part: the exact value sessiontranscript.MessageID derives for the same
// (invocation_id, timestamp, sequence). Cursor resolution uses it to
// locate the boundary event a previously served cursor names.
func CursorMessageID(invocationID string, ts time.Time, sequence int) string {
	sum := sha256.Sum256([]byte(cursorFingerprintDomain + "\x1f" + invocationID +
		"\x1f" + strconv.FormatInt(ts.UTC().UnixNano(), 10) +
		"\x1f" + strconv.Itoa(sequence)))
	return cursorMessageIDPrefix + hex.EncodeToString(sum[:16])
}

// cursorIDShape mirrors sessiontranscript's cursorIDPattern (the import
// cycle guard documented above): the wire message_id shape, "st-" + 32
// lowercase hex. Behaviorally pinned by the cursor seam cells
// (transcript_cursor_2950_test.go): a well-formed id resolves, anything
// else fails closed not_found in O(1).
var cursorIDShape = regexp.MustCompile(`^st-[0-9a-f]{32}$`)

// CursorShapeValid reports whether a cursor carries the wire message_id
// shape. Exported for the cross-package equality pin (the mirror must
// accept and reject exactly what sessiontranscript's validator does).
func CursorShapeValid(cursor string) bool {
	return cursorIDShape.MatchString(cursor)
}

// resolveTranscriptCursor locates the boundary event for a backward-paging
// cursor: the stored event containing the part whose message_id
// equals the cursor. Numbering mirrors the projection exactly — the
// running sequence within each (invocation_id, nanosecond timestamp)
// tie-group in append order, nil part slots consuming a sequence — so the
// composite matches what the served page carried. Returns the event's
// index in the append-ordered slice. A cursor matching no stored part
// fails closed not_found (honest unavailable, never an empty-but-
// successful page); restart and retention loss already fail not_found via
// the appNames and retention guards above. Cost: O(history parts) hashes
// per cursor read — the same order as the full-history fetch GetTranscript
// already performs twice, bounded by the 60m default session.
func resolveTranscriptCursor(all []adksession.Event, cursor string) (int, error) {
	sequences := make(map[string]int)
	for i, evt := range all {
		if evt.Content == nil {
			continue
		}
		key := tieGroupKey(evt)
		for _, part := range evt.Content.Parts {
			seq := sequences[key]
			sequences[key]++
			if part == nil {
				continue
			}
			if CursorMessageID(evt.InvocationID, evt.Timestamp, seq) == cursor {
				return i, nil
			}
		}
	}
	return 0, fmt.Errorf("transcript cursor %q: %w", cursor, adksession.ErrNotFound)
}

// eventPartCount returns the number of parts the live bridge's groupBase
// counter advances for an event: len(Content.Parts) including nil parts
// (nil-Content events advance nothing).
func eventPartCount(evt adksession.Event) int {
	if evt.Content == nil {
		return 0
	}
	return len(evt.Content.Parts)
}

// List delegates to the in-memory service.
func (s *CRDSessionService) List(ctx context.Context, req *adksession.ListRequest) (*adksession.ListResponse, error) {
	return s.delegate.List(ctx, req)
}

// ResolveCRDNameForAudit resolves the InvestigationSession CRD name for a
// tool.executed audit event, whose schema defines session_id as the IS CRD
// name — not the A2A ContextID. The CRD-create path links the name under the
// A2A task ID (crdIndex[taskID]); the ADK Create path links it under the ADK
// session ID (crdIndex[adkSessionID]). taskID is checked first; on a taskID
// hit with a non-empty adkSessionID, the association is memoized under
// adkSessionID so later turns (fresh task IDs, stable ContextID) resolve
// without the original task link. Returns "" when unresolved — the caller
// keeps its fallback identity rather than emptying a real one.
func (s *CRDSessionService) ResolveCRDNameForAudit(taskID, adkSessionID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if taskID != "" {
		if crdName, ok := s.crdIndex[taskID]; ok {
			s.memoizeAuditContextLink(taskID, adkSessionID, crdName)
			return crdName
		}
	}
	if adkSessionID != "" {
		return s.crdIndex[adkSessionID]
	}
	return ""
}

// memoizeAuditContextLink records crdIndex[adkSessionID] = crdName when the
// ContextID has no mapping yet, so later turns with fresh task IDs resolve
// through the stable ContextID. The caller MUST HOLD mu.
func (s *CRDSessionService) memoizeAuditContextLink(taskID, adkSessionID, crdName string) {
	if adkSessionID == "" || adkSessionID == taskID {
		return
	}
	if _, exists := s.crdIndex[adkSessionID]; exists {
		return
	}
	s.crdIndex[adkSessionID] = crdName
}

// cleanupReusedSession removes OUR session's sessionID-keyed process-local
// entries when the CRD name has been re-registered for a DIFFERENT session
// (reuse guard, OCR round-4): the re-registered crdName-keyed entries
// (crdOwners, sessionPhases) belong to the new session and stay. The
// caller MUST HOLD mu.
func (s *CRDSessionService) cleanupReusedSession(sessionID string) {
	delete(s.crdIndex, sessionID)
	delete(s.pendingConfigs, sessionID)
	delete(s.appNames, sessionID)
	delete(s.crdMaterialized, sessionID)
	delete(s.retentionLinks, sessionID)
}

// emitSessionDeletedReusedAudit emits the reuse-path session.deleted audit.
// session_id carries the CRD name because it is the dying session's ONLY
// audit identity — its created event is keyed by the same name and its ADK
// UUID appears nowhere in its trail. reused=true marks the live new owner,
// and reason names the reuse in the persisted payload — without it the
// stored record is indistinguishable from an ordinary deletion.
func (s *CRDSessionService) emitSessionDeletedReusedAudit(ctx context.Context, userID, crdName string) {
	s.emitAudit(ctx, audit.EventSessionDeleted, userID, map[string]string{
		"session_id": crdName,
		"crd_name":   crdName,
		"reused":     "true",
		"reason":     "crd_reused_by_newer_session",
	})
}

// Delete removes the InvestigationSession CRD and delegates deletion to the
// in-memory service. CRD deletion is attempted even if the delegate has no
// state (orphan cleanup after restart).
func (s *CRDSessionService) Delete(ctx context.Context, req *adksession.DeleteRequest) error {
	s.mu.RLock()
	crdName, hasCRD := s.crdIndex[req.SessionID]
	s.mu.RUnlock()

	if !hasCRD {
		crdName = req.SessionID
	}

	// Destructive-window serialization (ocr-gate round-12): a claim-mode
	// Create registering THIS name holds the same per-CRD phase lock while
	// it writes crdOwners (acquireLinkageLock). Holding that lock from the
	// ownership check below through the API delete and the wipe closes the
	// race where the pre-check passed, a Create registered the name, and
	// the API delete then destroyed the NEW session's CRD — damage the
	// second re-check could only detect afterwards. Lock order matches
	// Create/UpdatePhase: phaseLock first, then mu.
	unlockPhase := s.lockSessionTransitions(crdName)
	defer unlockPhase()

	// Ownership check BEFORE the destructive API-server delete (OCR
	// round-4): if a concurrent Create/InitializeSessionByRR re-registered
	// this crdName for a DIFFERENT session between the RLock resolution
	// and here, the API delete would destroy the NEW session's CRD.
	s.mu.RLock()
	reused := false
	if owner, mapped := s.crdOwners[crdName]; mapped && owner != req.SessionID {
		reused = true
	}
	s.mu.RUnlock()
	if reused {
		// Clean up OUR session's process-local state (the re-registered
		// entry belongs to the new session and stays), emit the audit,
		// and delete the delegate's session — but do NOT delete the
		// re-registered CRD.
		s.mu.Lock()
		s.cleanupReusedSession(req.SessionID)
		s.mu.Unlock()
		s.emitSessionDeletedReusedAudit(ctx, req.UserID, crdName)
		return s.delegate.Delete(ctx, req)
	}

	crd := &v1alpha1.InvestigationSession{
		ObjectMeta: metav1.ObjectMeta{
			Name:      crdName,
			Namespace: s.namespace,
		},
	}
	if err := s.client.Delete(ctx, crd); err != nil {
		s.logger.V(0).Info("CRD delete failed",
			"session_id", req.SessionID,
			"crd_name", crdName,
			"error", security.RedactError(err),
		)
	}

	// Single critical section: take the gauge phase AND drop every map
	// entry atomically, so a concurrent UpdatePhase or forceSessionPhase
	// (whose gauge move is guarded by the sessionPhases entry itself,
	// under the same lock — see moveSessionGauge) can never interleave
	// between the take and the registry delete and recreate an orphaned
	// entry (OCR round-4 take-once design). The crdOwners re-check
	// guards the narrow RLock-to-Lock window the pre-delete check above
	// cannot cover.
	s.mu.Lock()
	if owner, mapped := s.crdOwners[crdName]; mapped && owner != req.SessionID {
		// CRD-name reuse registered BEFORE Delete took the per-CRD phase
		// lock (round-12 serialization closes the mid-Delete window): the
		// entries below belong to the NEW session — clean up OUR session's
		// sessionID-keyed entries only; the crdName-keyed entries
		// (crdOwners, sessionPhases) belong to the NEW session and its
		// gauge contribution is not ours to take (OCR gate).
		s.cleanupReusedSession(req.SessionID)
		s.mu.Unlock()
		s.emitSessionDeletedReusedAudit(ctx, req.UserID, crdName)
		return s.delegate.Delete(ctx, req)
	}
	gaugePhase, gaugeWon := s.sessionPhases[crdName]
	if gaugeWon {
		delete(s.sessionPhases, crdName)
	}
	s.cleanupReusedSession(req.SessionID)
	delete(s.crdOwners, crdName)
	// The wiped generation's UID goes with it (ocr-gate round-16): a
	// later registration of the same name records its own generation, and
	// a retention link created in between must not bind to the dead one
	// (crdUIDs is only read while populating a NEW link; existing links
	// carry their own recorded UID copy).
	delete(s.crdUIDs, crdName)
	// Retention-link cascade (ocr-gate round-14): an explicit Delete
	// destroys the CRD exactly like the retention sweep does, so the
	// RETENTION-mode redelivery sessions bound to it get the same wipe —
	// they can never be swept through their own entries (their self-named
	// CRD is never created, crdMaterialized is false). Without the
	// cascade their Active counts and entries leak for the process
	// lifetime.
	linkPhases := s.sweepRetentionLinksLocked(crdName)
	s.mu.Unlock()

	s.emitAudit(ctx, audit.EventSessionDeleted, req.UserID, map[string]string{
		"session_id": crdName,
		"crd_name":   crdName,
	})
	if gaugeWon {
		s.decSessionGauge(string(gaugePhase))
	} else {
		// No tracked gauge phase: either another caller already
		// decremented it, or the session never incremented the gauge.
		s.logger.V(1).Info("session delete found no tracked gauge phase",
			"session_id", req.SessionID)
	}
	// Gauge phases taken from wiped redelivery entries dec AFTER mu is
	// released, mirroring the retention sweep (gauge callbacks must not
	// run under mu).
	for _, phase := range linkPhases {
		s.decSessionGauge(string(phase))
	}
	return s.delegate.Delete(ctx, req)
}

// AppendEvent trims large FunctionResponse parts, then delegates to the
// in-memory service for event storage and temp: key stripping. After
// successful delegation, updates the CRD status timestamp.
func (s *CRDSessionService) AppendEvent(ctx context.Context, sess adksession.Session, event *adksession.Event) error {
	trimEventFunctionResponses(event)

	if err := s.delegate.AppendEvent(ctx, sess, event); err != nil {
		return err
	}

	// Best-effort CRD status update (event is stored even if this fails)
	s.mu.RLock()
	crdName, ok := s.crdIndex[sess.ID()]
	s.mu.RUnlock()

	if ok {
		reader := s.getReader()
		var crd v1alpha1.InvestigationSession
		if err := reader.Get(ctx, types.NamespacedName{Name: crdName, Namespace: s.namespace}, &crd); err == nil {
			_ = s.client.Status().Update(ctx, &crd)
		}
	}

	return nil
}

// GetSessionPhase returns the CRD phase for a session by reading the
// InvestigationSession CRD from the API server.
func (s *CRDSessionService) GetSessionPhase(ctx context.Context, sessionID string) (v1alpha1.SessionPhase, error) {
	s.mu.RLock()
	crdName, ok := s.crdIndex[sessionID]
	s.mu.RUnlock()

	if !ok {
		crdName = sessionID
	}

	reader := s.getReader()
	var crd v1alpha1.InvestigationSession
	if err := reader.Get(ctx, types.NamespacedName{Name: crdName, Namespace: s.namespace}, &crd); err != nil {
		return "", fmt.Errorf("get session phase: %w", err)
	}
	return crd.Status.Phase, nil
}

var _ adksession.Service = (*CRDSessionService)(nil)

func (s *CRDSessionService) emitAudit(ctx context.Context, eventType audit.EventType, userID string, detail map[string]string) {
	if s.auditor == nil {
		return
	}
	s.auditor.Emit(ctx, &audit.Event{
		Type:   eventType,
		UserID: userID,
		Detail: detail,
	})
}

func (s *CRDSessionService) incSessionGauge(phase string) {
	if s.sessionsActive != nil {
		s.sessionsActive.WithLabelValues(phase).Inc()
	}
}

func (s *CRDSessionService) decSessionGauge(phase string) {
	if s.sessionsActive != nil {
		s.sessionsActive.WithLabelValues(phase).Dec()
	}
}

// acquireLinkageLock resolves the early-CRD linkage while holding the
// per-CRD phase lock (OCR round-7 pass-5): peek the candidate without
// committing, take the lock, re-resolve under mu, and retry with the
// correct lock when the peek was stale (a concurrent registerTaskCRDLink
// installed the linkage in the window). The loop is wait-free in practice:
// the linkage only ever transitions unlinked→linked once per TaskID.
//
// Returns (effName, retentionLink, unlock): effName is the CLAIM-mode
// linked name (or the self name), retentionLink is the RETENTION-mode CRD
// name for redelivery sessions ("" otherwise; r5027845921), and unlock
// releases the phase lock. RETURNS WITH mu HELD — the caller MUST
// s.mu.Unlock() and invoke the returned unlock func.
func (s *CRDSessionService) acquireLinkageLock(cfg *CreateConfig, crdName string) (string, string, func()) {
	for {
		s.mu.RLock()
		peekLinked, peekMode := s.linkedTaskCRDMode(cfg)
		s.mu.RUnlock()
		lockName := crdName
		if peekMode == linkClaim {
			lockName = peekLinked
		}
		unlock := s.lockSessionTransitions(lockName)

		s.mu.Lock()
		effName := crdName
		retentionLink := ""
		linked, mode := s.linkedTaskCRDMode(cfg)
		switch mode {
		case linkClaim:
			effName = linked
		case linkRetention:
			retentionLink = linked
		}
		if effName == lockName {
			return effName, retentionLink, unlock
		}
		// Stale peek: retry with the correct lock.
		s.mu.Unlock()
		unlock()
	}
}

// Linkage modes for the early-CRD path (OCR round-7 pass-8).
const (
	linkNone      = iota // no live task CRD — deferred self-named lifecycle
	linkClaim            // TaskID owns the CRD — full name-keyed linkage
	linkRetention        // CRD claimed by a live session (A2A redelivery) — retention-only link
)

// linkedTaskCRDMode resolves the early-CRD linkage target and MODE for a
// Create call (OCR round-7): the live task CRD registered by
// CreateInvestigationSession under the config's A2A TaskID, when one
// exists. The caller MUST hold mu (read or write).
//
// claim: the TaskID itself is the registered owner — full name-keyed
// linkage (crdIndex, crdOwners, sessionPhases under the linked name).
//
// retention: the task CRD is materialized but claimed by a live ADK
// session (A2A redelivery got a new task ID and joined the existing IS —
// task-agnostic idempotency, #1332). The redelivery session must NOT
// claim the name (single-driver), but its transcript still enforces the
// same retention boundary: Create records a retentionLinks entry the
// read-time backstop checks (CodeRabbit r5027845921).
//
// RESIDUAL (documented): registry-scoped liveness, not an API existence
// check — the CIS→Create deletion window binds a CLAIM-mode session to a
// deleted CRD whose reads then fail CLOSED not_found (safe direction); a
// task retry heals it. The linkage also does not read the CRD's PHASE —
// a force-finalized CRD in the same window transiently mislabels the
// gauge Active until the next transition or sweep reconciles.
func (s *CRDSessionService) linkedTaskCRDMode(cfg *CreateConfig) (string, int) {
	if cfg == nil || cfg.A2ATaskID == "" {
		return "", linkNone
	}
	taskCRD, hasTask := s.crdIndex[cfg.A2ATaskID]
	if !hasTask || !s.crdMaterialized[cfg.A2ATaskID] {
		return "", linkNone
	}
	owner, live := s.crdOwners[taskCRD]
	if !live {
		// Stale task entry (session wiped / CRD generation replaced): the
		// registry never verifies the CRD still exists here — deferred
		// fallback, per the documented residual.
		return "", linkNone
	}
	if owner == cfg.A2ATaskID {
		return taskCRD, linkClaim
	}
	return taskCRD, linkRetention
}

// reconcileGaugePhase corrects a tracked phase that diverged from the
// CRD's committed phase (CodeRabbit r5027845941): an unresolved optimistic
// move can leave sessionPhases holding `to` while the status write never
// landed (CRD still at `from`). Without correction, a later transition to a
// DIFFERENT target finds entry≠from and silently skips the gauge move,
// stranding the count at the never-committed phase. When the tracked entry
// differs from the CRD's actual committed phase, dec the stale label, adopt
// the committed phase, and re-count it — the move that follows then applies
// from the true baseline. The caller MUST NOT hold mu.
func (s *CRDSessionService) reconcileGaugePhase(crdName string, committed v1alpha1.SessionPhase) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tracked, counted := s.sessionPhases[crdName]; counted && tracked != committed {
		s.logger.Info("reconciling diverged gauge phase to the CRD's committed phase",
			"crd_name", crdName,
			"tracked", string(tracked),
			"committed", string(committed),
		)
		s.decSessionGauge(string(tracked))
		s.incSessionGauge(string(committed))
		s.sessionPhases[crdName] = committed
	}
}

// lockSessionTransitions serializes each session's commit + gauge effects
// (CodeRabbit r5027208770). Two transitions on one session can commit in
// order but run their gauge callbacks in reverse; the value-checked
// moveSessionGauge would then discard the second (fresher) move and apply
// the first (staler) one, leaving the gauge at an intermediate phase while
// the CRD holds the final one. Holding this per-CRD lock across the whole
// UpdatePhase/forceSessionPhase body makes the callback order follow the
// lock order, which follows the commit order. K8s resourceVersion already
// serializes the commits; this closes the in-process gap after them.
func (s *CRDSessionService) lockSessionTransitions(crdName string) func() {
	v, _ := s.phaseLocks.LoadOrStore(crdName, &sync.Mutex{})
	m, ok := v.(*sync.Mutex)
	if !ok {
		// Unreachable: LoadOrStore only ever stores *sync.Mutex values
		// here; fail loudly rather than nil-deref if that invariant
		// ever breaks.
		panic("session.lockSessionTransitions: invalid lock type")
	}
	m.Lock()
	return m.Unlock
}

// SetPhaseCommitHookForTest installs a seam fired between a transition's
// successful commit and its gauge move (OWNER-015). It lets the
// interleaving test pause the first transition exactly where the
// out-of-order-callback bug lives, deterministically. Pass nil to clear.
// Guarded by mu (OCR round-7): safe to install/clear while transitions are
// in flight. CONSTRAINT: the hook runs while the per-CRD phase lock is
// held — it must not wait on the same session's next transition (that
// would deadlock); wait on test channels instead.
func (s *CRDSessionService) SetPhaseCommitHookForTest(hook func()) {
	s.mu.Lock()
	s.phaseCommitHook = hook
	s.mu.Unlock()
}

// MoveSessionGaugeForTest exposes moveSessionGauge for the scenario-B
// proof test (OWNER-010): the test drives the gauge move directly to
// prove the value-check invariant without needing to simulate a
// transport-level ambiguous failure.
func (s *CRDSessionService) MoveSessionGaugeForTest(crdName string, from, to v1alpha1.SessionPhase) {
	s.moveSessionGauge(crdName, from, to)
}

// RegisterTaskCRDLinkClaimForTest exposes registerTaskCRDLinkClaim for the
// generation-binding probes (CodeRabbit 5037493492): the stale-observation
// race spans reconcileExistingIS's unlocked read and the locked
// registration, which the public API cannot pause between — the probe
// drives the locked body directly with a stale UID.
func (s *CRDSessionService) RegisterTaskCRDLinkClaimForTest(crdName, taskID string, force bool, uid types.UID) {
	s.registerTaskCRDLinkClaim(crdName, taskID, force, uid)
}

// SeedGenerationUIDForTest records a CRD generation UID in the registry
// (CodeRabbit 5037493481 probes): the fake client does not assign UIDs on
// create, so the probe stands in for the API-server-assigned UID the
// lock-fresh force-claim record captures in production.
func (s *CRDSessionService) SeedGenerationUIDForTest(crdName string, uid types.UID) {
	s.mu.Lock()
	s.crdUIDs[crdName] = uid
	s.mu.Unlock()
}

// GenerationUIDForTest returns the recorded generation UID for a CRD name.
func (s *CRDSessionService) GenerationUIDForTest(crdName string) types.UID {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.crdUIDs[crdName]
}

// RetentionLinkForTest returns a session's generation binding.
func (s *CRDSessionService) RetentionLinkForTest(sessionID string) (crdName string, uid types.UID, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	link, ok := s.retentionLinks[sessionID]
	return link.crdName, link.uid, ok
}

// moveSessionGauge performs the take-once gauge move for a phase
// transition, atomically under the registry lock. The guard is the
// sessionPhases ENTRY itself (not crdOwners): only a session this
// process counted (Create/takeover set the entry inside their critical
// sections) participates, so a CreateInvestigationSession session —
// registered in crdOwners but never gauge-counted here — can never
// receive an unmatched dec, and orphaned CRDs are excluded. A concurrent
// Delete or retention wipe that already took the entry makes this a
// no-op. The entry write is last-lock-writer-wins; concurrent
// transitions on one session are serialized by the K8s resourceVersion
// at commit time, and the aggregate dec/inc nets out.
//
// from-label note (OCR round-4): the dec uses the CALLER-SUPPLIED from
// (the commit-time CRD phase in UpdatePhase/forceSessionPhase). If the
// stored entry diverged from the CRD's committed phase (an out-of-band
// status write bypassing this service), the dec can hit a label that was
// never incremented for this session. Out-of-band writes are outside
// this service's contract (every phase change flows through UpdatePhase
// or forceSessionPhase); the residual is a mislabeled decrement that
// nets to zero in the aggregate, accepted here.
func (s *CRDSessionService) moveSessionGauge(crdName string, from, to v1alpha1.SessionPhase) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if phase, counted := s.sessionPhases[crdName]; counted && phase == from {
		// The entry holds the EXPECTED from-phase: the move is a genuine
		// transition this process counted. Checking the VALUE (not just
		// existence) prevents double-counting when a prior unresolved
		// recovery or a concurrent transition already moved the entry to
		// a different phase (CodeRabbit OCR gate).
		s.sessionPhases[crdName] = to
		s.decSessionGauge(string(from))
		s.incSessionGauge(string(to))
	}
}

// PruneTerminalEntries wipes the process-local state (crdIndex,
// crdOwners, crdMaterialized, pendingConfigs, appNames, sessionPhases)
// of sessions whose CRD has been deleted — the retention-deletion event,
// reached via the TTL reconciler's delete-then-sweep call order — so the
// transcript read fails closed not_found. Terminal-phase entries are
// deliberately kept as deletion watchers (see sweepSessionEntry). Call
// periodically (e.g. from the TTL reconciler).
func (s *CRDSessionService) PruneTerminalEntries(ctx context.Context) int {
	s.mu.RLock()
	snapshot := make(map[string]string, len(s.crdIndex))
	for k, v := range s.crdIndex {
		snapshot[k] = v
	}
	s.mu.RUnlock()

	var pruned int
	for sessionID, crdName := range snapshot {
		if s.sweepSessionEntry(ctx, sessionID, crdName) {
			pruned++
		}
	}
	if pruned > 0 {
		s.logger.Info("pruned retention-deleted session entries", "count", pruned)
	}
	return pruned
}

// sweepSessionEntry handles one crdIndex entry in the prune sweep and
// reports whether the entry was wiped (retention deletion). Terminal-phase
// entries are deliberately KEPT: the crdIndex entry is the deletion
// watcher that keeps the wipe reachable until the TTL reconciler deletes
// the CRD; growth is bounded by the retention window.
//
// Cost note (OCR round-4): the sweep performs one UNCACHED API-server read
// per tracked session, and the TTL reconciler invokes it after every
// retention deletion — O(active sessions) round trips per deletion event.
// Deletion events are rare (once per session lifetime at the ≥30-day
// retention bound), so the uncached-per-deletion cost is accepted for the
// correctness guarantee (a stale informer-cache miss must never wipe a
// live session). If retention-deletion frequency ever grows, batch the
// sweep to a periodic reconciler pass instead of per-deletion.
func (s *CRDSessionService) sweepSessionEntry(ctx context.Context, sessionID, crdName string) bool {
	// Capture the materialized flag AND the ownership BEFORE the uncached
	// read: a concurrent MaterializeCRD/InitializeSessionByRR creating the
	// CRD mid-sweep must not flip an unmaterialized session into the
	// destructive wipe path (TOCTOU, OCR round-4). The decision uses
	// the snapshot-time state only.
	//
	// The early ownership check (OCR round-7 pass-7) also saves the
	// uncached API read for entries that are not ours to wipe: task
	// -ID-keyed linkage entries (crdIndex[TaskID]) whose CRD is claimed
	// by a live ADK session, or whose session was already wiped — the
	// stale task entries are never cleaned up (documented in
	// linkedTaskCRD), so without this check they would impose an
	// unbounded per-sweep API cost as they accumulate.
	s.mu.RLock()
	materialized := s.crdMaterialized[sessionID]
	if owner, mapped := s.crdOwners[crdName]; !mapped || owner != sessionID {
		s.mu.RUnlock()
		// Not ours to wipe (task-keyed linkage entry, reused name, or
		// already-removed owner): skip without the uncached read.
		return false
	}
	s.mu.RUnlock()

	// The destructive retention wipe structurally requires the uncached
	// apiReader: with only the cached client, a NotFound could be a stale
	// informer-cache miss for a just-created CRD, so the wipe must not
	// fire (graceful degradation: enforcement is skipped, logged; the
	// entry survives until an explicit Delete or a reader-equipped
	// process). Production wires WithAPIReader (session_infra.go).
	reader := s.getReader()
	if s.apiReader == nil {
		if materialized {
			s.logger.V(1).Info("retention wipe skipped: no uncached API reader wired",
				"session_id", sessionID)
		}
		return false
	}

	var crd v1alpha1.InvestigationSession
	if err := reader.Get(ctx, types.NamespacedName{Name: crdName, Namespace: s.namespace}, &crd); err != nil {
		if !apierrors.IsNotFound(err) || !materialized {
			// A transient error, or the deferred-CRD state of a live
			// unmaterialized session (Create populates crdIndex while CRD
			// creation waits for an RR): not-found here cannot be safely
			// read as a deletion. Keep the whole process-local entry.
			return false
		}
		// Retention-deletion enforcement (#2908 CodeRabbit r5018750457,
		// owner-ruled): the TTL reconciler deletes the CRD and then calls
		// this sweep (ttl.go), so the not-found branch IS the
		// retention-deletion event for a materialized session. Drop the
		// process-local read-eligibility state so ResolveOwner and the
		// transcript read fail closed not_found, matching the pinned
		// spec's "deleted by terminal retention ⇒ not_found".
		// Terminal-but-retained sessions never reach this branch (their
		// CRD still exists) — DD-AF-024 ruling 2's
		// readable-while-retained is preserved.
		// Single critical section (take-once gauge semantics, OCR
		// round-4): take the gauge phase AND drop every map entry
		// atomically; a concurrent Delete cannot interleave. The
		// crdOwners re-check guards against CRD-name reuse mid-sweep:
		// if a concurrent Create/InitializeSessionByRR already
		// re-registered this crdName for a NEW session, the entry
		// belongs to that session and must not be wiped (OCR round-4).
		s.mu.Lock()
		if owner, mapped := s.crdOwners[crdName]; !mapped || owner != sessionID {
			// The entry was re-registered (or already removed) between
			// the snapshot and this critical section: not ours to wipe.
			s.mu.Unlock()
			return false
		}
		gaugePhase, gaugeWon := s.sessionPhases[crdName]
		if gaugeWon {
			delete(s.sessionPhases, crdName)
		}
		delete(s.crdIndex, sessionID)
		delete(s.crdOwners, crdName)
		delete(s.crdUIDs, crdName)
		delete(s.crdMaterialized, sessionID)
		delete(s.pendingConfigs, sessionID)
		delete(s.appNames, sessionID)
		delete(s.retentionLinks, sessionID)
		linkPhases := s.sweepRetentionLinksLocked(crdName)
		s.mu.Unlock()
		if gaugeWon {
			s.decSessionGauge(string(gaugePhase))
		}
		// Gauge phases taken from wiped redelivery entries dec AFTER mu
		// is released, mirroring Delete (gauge callbacks must not run
		// under mu). Without this the redelivery sessions' Active counts
		// leak forever — their own sweep path returns early and
		// PruneTerminalEntries can never reach them again (ocr-gate
		// round-11).
		for _, phase := range linkPhases {
			s.decSessionGauge(string(phase))
		}
		return true
	}
	return false
}

// sweepRetentionLinksLocked cascades a claiming session's retention wipe
// to the RETENTION-mode redelivery sessions bound to the wiped CRD
// (ocr-gate round-9; gauge take-once added round-11). Those sessions can
// never be swept through their own entries — their self-named crdIndex
// CRD is never created and crdMaterialized is deliberately false, so
// sweepSessionEntry's not-found branch returns early for them. The
// CLAIMING session's wipe is the one event that knows the shared CRD is
// gone: clear their links so the entries do not linger for the process
// lifetime (the read backstop already fails them closed via the same
// CRD's NotFound; this is memory reclamation, not enforcement).
//
// Each wiped redelivery's own-name crdOwners/sessionPhases entries are
// taken exactly like Delete does: the tracked phase is REMOVED under mu
// and returned so the caller decrements the gauge after releasing it —
// otherwise the session's Active count leaks for the process lifetime
// (ocr-gate round-11). A re-registered name (crdOwners[effName] no
// longer mapping to this session) keeps its entries, matching
// cleanupReusedSession's reuse guard; the registering Create's take-once
// owns the stale phase then.
//
// The population is redeliveries only — the scan is O(redeliveries) per
// wipe. Callers must hold s.mu.
func (s *CRDSessionService) sweepRetentionLinksLocked(wipedCRDName string) []v1alpha1.SessionPhase {
	taken := make([]v1alpha1.SessionPhase, 0, 1)
	for sid, linked := range s.retentionLinks {
		if linked.crdName != wipedCRDName {
			continue
		}
		effName := s.crdIndex[sid]
		if owner, mapped := s.crdOwners[effName]; mapped && owner == sid {
			if phase, counted := s.sessionPhases[effName]; counted {
				taken = append(taken, phase)
				delete(s.sessionPhases, effName)
			}
			delete(s.crdOwners, effName)
		}
		delete(s.retentionLinks, sid)
		delete(s.appNames, sid)
		delete(s.crdIndex, sid)
		delete(s.crdMaterialized, sid)
		delete(s.pendingConfigs, sid)
	}
	return taken
}

// bindSessionGeneration records the CRD generation a session is bound to
// (CodeRabbit 5037493481): crdUIDs under the CRD name plus the session's
// own retentionLink carrying a copy. Only a session still registered is
// bound (a stale link for a deleted session must not be recreated);
// uid empty leaves any existing binding's UID untouched (name-only).
// Callers need not hold mu.
func (s *CRDSessionService) bindSessionGeneration(sessionID, crdName string, uid types.UID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, registered := s.crdIndex[sessionID]; !registered {
		return
	}
	if uid != "" {
		s.crdUIDs[crdName] = uid
	}
	if link, ok := s.retentionLinks[sessionID]; ok {
		if uid != "" {
			link.uid = uid
		}
		if link.crdName == "" {
			link.crdName = crdName
		}
		s.retentionLinks[sessionID] = link
		return
	}
	s.retentionLinks[sessionID] = retentionLink{crdName: crdName, uid: uid}
}

// markCRDMaterialized records that the session's CRD actually exists, so
// the prune sweep can distinguish a retention deletion from the
// deferred-CRD state of a live session that never produced an RR. The
// marker is only set while the session is still registered: a concurrent
// Delete clears the registry first, and a stale marker for a deleted
// session must not leak.
func (s *CRDSessionService) markCRDMaterialized(sessionID string) {
	s.mu.Lock()
	if _, ok := s.crdIndex[sessionID]; ok {
		s.crdMaterialized[sessionID] = true
	}
	s.mu.Unlock()
}

// Deprecated: MaterializeCRD is the legacy IS CRD creation path. Since #1332,
// IS CRD creation is handled by CreateInvestigationSession (early CRD-driven
// model). This method is retained for backward compatibility but is not
// invoked in the current production flow.
//
// MaterializeCRD creates the K8s InvestigationSession CRD for a previously
// deferred session. Idempotent: returns nil if the CRD was already materialized.
func (s *CRDSessionService) MaterializeCRD(ctx context.Context, sessionID string, rrRef v1alpha1.ObjectRef) error {
	s.mu.Lock()
	cfg, isPending := s.pendingConfigs[sessionID]
	crdName, hasCRD := s.crdIndex[sessionID]
	if !isPending {
		s.mu.Unlock()
		if hasCRD {
			return nil // already materialized (idempotent)
		}
		return fmt.Errorf("session %q not found in pending configs", sessionID)
	}
	delete(s.pendingConfigs, sessionID)
	s.mu.Unlock()

	crd := &v1alpha1.InvestigationSession{
		ObjectMeta: metav1.ObjectMeta{
			Name:      crdName,
			Namespace: s.namespace,
			Labels: map[string]string{
				LabelManagedBy: "kubernaut-apifrontend",
			},
		},
	}

	if cfg != nil {
		if cfg.OwnerRef.Name != "" {
			crd.OwnerReferences = []metav1.OwnerReference{cfg.OwnerRef}
		}
		crd.Labels[LabelUser] = sanitizeLabelValue(cfg.UserIdentity.Username)
		cfg.RemediationRef = rrRef
		crd.Labels[LabelRRName] = sanitizeLabelValue(rrRef.Name)
		crd.Spec = v1alpha1.InvestigationSessionSpec{
			RemediationRequestRef: rrRef,
			A2ATaskID:             cfg.A2ATaskID,
			UserIdentity:          cfg.UserIdentity,
			JoinMode:              cfg.JoinMode,
		}
	}

	// BR-INTERACTIVE-004: reject creation when an active IS CRD for the same
	// RR already exists with a different user (single-driver enforcement).
	// The Lease is authoritative; this is a best-effort guard (TOCTOU acceptable).
	// Same-user re-creation is allowed for reconnection scenarios.
	if rrRef.Name != "" && cfg != nil {
		var existingList v1alpha1.InvestigationSessionList
		if listErr := s.client.List(ctx, &existingList,
			client.InNamespace(s.namespace),
			client.MatchingFields{FieldIndexRRName: rrRef.Name},
		); listErr == nil {
			for i := range existingList.Items {
				existing := &existingList.Items[i]
				if !IsTerminal(existing.Status.Phase) &&
					existing.Name != crdName &&
					existing.Spec.UserIdentity.Username != cfg.UserIdentity.Username {
					s.mu.Lock()
					s.pendingConfigs[sessionID] = cfg
					s.mu.Unlock()
					return fmt.Errorf("session_active: an active investigation session already exists for RR %s/%s (held by %s)",
						rrRef.Namespace, rrRef.Name, existing.Spec.UserIdentity.Username)
				}
			}
		}
	}

	if err := s.client.Create(ctx, crd); err != nil {
		s.mu.Lock()
		s.pendingConfigs[sessionID] = cfg
		s.mu.Unlock()
		return fmt.Errorf("create InvestigationSession CRD: %w", err)
	}
	// The CRD now exists: mark the session materialized so the prune
	// sweep's not-found branch reads as a retention deletion (not the
	// deferred-CRD state of a live session that never produced an RR).
	s.markCRDMaterialized(sessionID)
	// Generation binding refresh (CodeRabbit 5037493481): record the
	// created generation's UID and refresh the session's binding so the
	// deferred self-named session's read verifies the generation from
	// its first materialization — a later replacement reusing the name
	// fails closed instead of serving the old transcript.
	s.bindSessionGeneration(sessionID, crdName, crd.UID)

	crd.Status.Phase = v1alpha1.SessionPhaseActive
	crd.Status.Message = "session materialized"
	if err := s.client.Status().Update(ctx, crd); err != nil {
		s.logger.Error(err, "failed to set initial phase to Active after CRD creation",
			"session_id", sessionID, "crd_name", crdName)
	}

	s.logger.Info("CRD materialized",
		"session_id", sessionID,
		"crd_name", crdName,
		"rr_ref", rrRef.Name,
	)
	return nil
}

// FinalizeSessionByRR looks up the active InvestigationSession for a given RR
// and transitions it to the specified terminal phase. Best-effort: returns nil
// if no active session exists. Enables MCP complete/cancel tools to update the
// IS CRD (BR-INTERACTIVE-010 SC-1).
func (s *CRDSessionService) FinalizeSessionByRR(ctx context.Context, rrNamespace, rrName string, phase v1alpha1.SessionPhase) error {
	var list v1alpha1.InvestigationSessionList
	if err := s.client.List(ctx, &list,
		client.InNamespace(s.namespace),
		client.MatchingFields{FieldIndexRRName: rrName},
	); err != nil {
		return fmt.Errorf("list sessions for RR %s/%s: %w", rrNamespace, rrName, err)
	}

	for i := range list.Items {
		is := &list.Items[i]
		if !IsTerminal(is.Status.Phase) {
			msg := fmt.Sprintf("user action: %s", string(phase))
			userID := is.Spec.UserIdentity.Username
			return s.UpdatePhase(ctx, is.Name, phase, msg, userID)
		}
	}
	return nil
}

// ForceFinalizeSessionsByRR transitions EVERY InvestigationSession for the
// given RR whose phase differs from the requested one — including
// already-terminal phases — to the requested phase (#2370 CodeRabbit F4).
//
// Unlike FinalizeSessionByRR (first non-terminal match only, skip-terminal),
// this is the browser-safe cancel path's authoritative record: a successful
// user cancellation must record Cancelled even when a reconciler raced a
// Completed write, and duplicate sibling sessions for one RR (#1654
// precedent) must not leave one behind in the wrong phase.
//
// Mechanics deliberately bypass UpdatePhase's ValidateTransition (terminal
// phases have no legal outgoing transitions by design): direct status
// write with RetryOnConflict, phase-label update, explicit gauge move, and
// its own EventSessionPhaseChanged audit emission (a bypassing write must
// not silently drop the AU-2 trail). An existing non-zero CompletedAt is
// preserved — the original terminal timestamp stays; only phase/message
// change. crdIndex entries for non-terminal matches are left for
// PruneTerminalEntries to sweep (the RR-listed path has no reverse
// name→sessionID mapping); accepted and bounded. The gauge move shares
// Delete()'s pre-existing restart caveat: a fresh process may decrement a
// label it never incremented.
func (s *CRDSessionService) ForceFinalizeSessionsByRR(ctx context.Context, rrNamespace, rrName string, phase v1alpha1.SessionPhase) error {
	var list v1alpha1.InvestigationSessionList
	if err := s.client.List(ctx, &list,
		client.InNamespace(s.namespace),
		client.MatchingFields{FieldIndexRRName: rrName},
	); err != nil {
		return fmt.Errorf("list sessions for RR %s/%s: %w", rrNamespace, rrName, err)
	}

	for i := range list.Items {
		is := &list.Items[i]
		if is.Status.Phase == phase {
			continue
		}
		// The listed UID travels with the write (#2370 CodeRabbit round 2,
		// AT09Q): if the listed IS was deleted and a replacement for the
		// same RR/name was created between the List and the closure's Get,
		// the replacement belongs to a different investigation and must
		// not be force-cancelled.
		if err := s.forceSessionPhase(ctx, is.Name, is.UID, is.Spec.UserIdentity.Username, phase); err != nil {
			return fmt.Errorf("force phase update for session %s: %w", is.Name, err)
		}
	}
	return nil
}

// forceSessionPhase performs one session's forced transition. Semantics
// (#2370 CodeRabbit round 2, AT09O/AT09Q/AT09Y):
//   - the status write runs under RetryOnConflict and reports `changed`:
//     a racer that already wrote the target phase makes this a no-op for
//     audit/gauge purposes (no double-count), and a UID mismatch (the
//     listed object was replaced) skips the record entirely;
//   - the phase-change audit and gauge move are recorded as soon as THIS
//     call's status write committed — a subsequent label failure must not
//     lose them (AT09Y);
//   - the phase label is (re)paired on EVERY call, including no-op calls:
//     a status write that succeeded while its label update failed must be
//     repairable by a retry, which observes the target status and would
//     otherwise return without touching the stale label (AT09O).
func (s *CRDSessionService) forceSessionPhase(ctx context.Context, name string, uid types.UID, userID string, phase v1alpha1.SessionPhase) error {
	// Serialize this session's commit + gauge effects with UpdatePhase
	// (CodeRabbit r5027208770): a forced transition racing a normal one on
	// the same session has the identical out-of-order-callback exposure.
	unlockTransitions := s.lockSessionTransitions(name)
	defer unlockTransitions()

	nn := types.NamespacedName{Name: name, Namespace: s.namespace}
	message := fmt.Sprintf("user action: %s (forced)", string(phase))
	if len(message) > maxPhaseMessageLen {
		message = message[:maxPhaseMessageLen]
	}
	reader := s.getReader()

	var from v1alpha1.SessionPhase
	changed := false
	replaced := false
	err := k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		var crd v1alpha1.InvestigationSession
		if err := reader.Get(ctx, nn, &crd); err != nil {
			return fmt.Errorf("get session for forced phase update: %w", err)
		}
		if uid != "" && crd.UID != uid {
			replaced = true
			return nil // the listed session was replaced; not ours to write
		}
		if crd.Status.Phase == phase {
			return nil // raced to the target phase; nothing to write
		}
		from = crd.Status.Phase
		// Preserve the original terminal timestamp when present.
		if crd.Status.CompletedAt == nil {
			now := metav1.Now()
			crd.Status.CompletedAt = &now
		}
		crd.Status.Phase = phase
		crd.Status.Message = message
		if err := s.client.Status().Update(ctx, &crd); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return err
	}
	if replaced {
		s.logger.Info("session replaced before forced phase update; skipping",
			"session_id", name, "expected_uid", string(uid))
		return nil
	}

	// Record the committed transition before any label work so a label
	// failure cannot drop the audit trail or the gauge move (AT09Y).
	if changed {
		s.logger.Info("session phase force-updated",
			"session_id", name,
			"from", from,
			"to", phase,
		)
		s.emitAudit(ctx, audit.EventSessionPhaseChanged, userID, map[string]string{
			"session_id": name,
			"from_phase": string(from),
			"to_phase":   string(phase),
			"forced":     "true",
		})
		// Test-only seam (OWNER-015; OCR round-7 pass-3): fired here too so
		// the documented "between commit and gauge move" contract holds on
		// the forced path as well. Read under mu; runs inside the per-CRD
		// phase lock this function holds.
		s.mu.RLock()
		commitHook := s.phaseCommitHook
		s.mu.RUnlock()
		if commitHook != nil {
			commitHook()
		}
		// Reconcile a diverged tracked phase before the move (r5027845941).
		s.reconcileGaugePhase(name, from)
		// Gauge move + phase tracking via the take-once helper (guarded by
		// the sessionPhases entry; see moveSessionGauge) — a concurrent
		// Delete or retention wipe that already took the entry makes this
		// a no-op, and never-counted sessions skip the gauge entirely.
		s.moveSessionGauge(name, from, phase)
	}

	// Label repair on every call (idempotent), conflict-retried on its
	// own: a status write that committed while its label update failed
	// must be repairable by a retry (AT09O), and the label must not sit
	// inside the status closure where a post-write conflict would be
	// swallowed by the phase-equality early return.
	return k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		return s.updatePhaseLabel(ctx, reader, nn)
	})
}

// InitializeSessionByRR creates an InvestigationSession CRD for a takeover
// action. Unlike MaterializeCRD (which uses deferred A2A state), this builds
// the CRD directly from MCP bridge context. Idempotent: returns nil if an
// active IS CRD for this RR already exists for the same user.
//
// BR-INTERACTIVE-010 SC-1.3: enables dynamic takeover signal via IS CRD.
// BR-INTERACTIVE-004: single-driver guard rejects a different user's takeover.
//
// Concurrency: the List→Create sequence has a TOCTOU window. This is accepted
// because the Lease is authoritative for single-driver enforcement (same
// trade-off as MaterializeCRD). AlreadyExists on Create provides idempotency
// at the K8s layer for concurrent calls with the same CRD name.
func (s *CRDSessionService) InitializeSessionByRR(ctx context.Context, rrNamespace, rrName, kaSessionID, username string, groups []string) error {
	if kaSessionID == "" {
		return fmt.Errorf("kaSessionID is required for IS CRD initialization")
	}

	alreadyOwned, err := s.rejectIfActiveForOtherUser(ctx, rrNamespace, rrName, username)
	if err != nil {
		return err
	}
	if alreadyOwned {
		return nil
	}

	crdName := kaSessionID
	if !validCRDName.MatchString(crdName) {
		crdName = fmt.Sprintf("isess-%d", time.Now().UnixNano())
	}
	crd := buildTakeoverCRD(s.namespace, crdName, rrNamespace, rrName, kaSessionID, username, groups)

	if rrNamespace == s.namespace {
		setRROwnerReference(ctx, s.client, s.logger, crd, rrNamespace, rrName)
	}

	// Destructive-window serialization (ocr-gate round-14): Delete holds
	// this same per-CRD lock across its ownership check + API delete, so a
	// takeover registration (crdOwners write below) cannot interleave
	// inside that window. Lock order phase→mu matches Delete and
	// acquireLinkageLock. Held across the API calls like UpdatePhase.
	unlockPhase := s.lockSessionTransitions(crdName)
	defer unlockPhase()

	if err := s.client.Create(ctx, crd); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("create IS CRD for takeover: %w", err)
	}

	crd.Status.Phase = v1alpha1.SessionPhaseActive
	crd.Status.Message = "session materialized"
	if err := s.client.Status().Update(ctx, crd); err != nil {
		s.logger.Error(err, "failed to set initial phase to Active after IS CRD creation",
			"session_id", kaSessionID, "crd_name", crdName)
	}

	s.mu.Lock()
	s.crdIndex[kaSessionID] = crdName
	s.crdOwners[crdName] = kaSessionID
	s.crdUIDs[crdName] = crd.UID
	// Generation binding (CodeRabbit 5037493481): the takeover session is
	// materialized from its first registration — bind it to this exact
	// generation so a later replacement reusing the name fails closed.
	s.retentionLinks[kaSessionID] = retentionLink{crdName: crdName, uid: crd.UID}
	// Take-once on any stale entry for this crdName (see Create's comment).
	if stale, existed := s.sessionPhases[crdName]; existed {
		s.decSessionGauge(string(stale))
	}
	s.sessionPhases[crdName] = v1alpha1.SessionPhaseActive
	// Gauge increment inside the critical section (take-once design; see
	// Create's comment).
	s.incSessionGauge(string(v1alpha1.SessionPhaseActive))
	s.mu.Unlock()
	s.markCRDMaterialized(kaSessionID)

	s.emitSessionCreatedAudit(ctx, username, map[string]string{
		// session_id is the CRD name everywhere (DD owner decision
		// #2); kaSessionID equals it only when the name is already valid.
		"session_id":    crdName,
		"join_mode":     string(v1alpha1.SessionJoinModeTakeover),
		"user_identity": username,
		"rr_ref":        rrNamespace + "/" + rrName,
	})

	s.logger.Info("IS CRD initialized for takeover",
		"crd_name", crdName,
		"rr_ref", rrName,
		"user", username,
	)
	return nil
}

// rejectIfActiveForOtherUser lists existing InvestigationSessions for rrName.
// Returns (true, nil) if a non-terminal one already belongs to username
// (idempotent takeover — caller should stop and return success), (false,
// err) if a non-terminal one belongs to a different user, and (false, nil)
// if none exist or all are terminal (caller should proceed to create one).
func (s *CRDSessionService) rejectIfActiveForOtherUser(ctx context.Context, rrNamespace, rrName, username string) (bool, error) {
	var existingList v1alpha1.InvestigationSessionList
	if err := s.client.List(ctx, &existingList,
		client.InNamespace(s.namespace),
		client.MatchingFields{FieldIndexRRName: rrName},
	); err != nil {
		return false, fmt.Errorf("list sessions for RR %s/%s: %w", rrNamespace, rrName, err)
	}
	for i := range existingList.Items {
		existing := &existingList.Items[i]
		if IsTerminal(existing.Status.Phase) {
			continue
		}
		if existing.Spec.UserIdentity.Username == username {
			return true, nil
		}
		return false, fmt.Errorf("session_active: an active investigation session already exists for RR %s/%s",
			rrNamespace, rrName)
	}
	return false, nil
}

// buildTakeoverCRD constructs the InvestigationSession CRD used for a
// dynamic takeover (JoinMode=Takeover), keyed by the KA session ID.
func buildTakeoverCRD(namespace, crdName, rrNamespace, rrName, kaSessionID, username string, groups []string) *v1alpha1.InvestigationSession {
	return &v1alpha1.InvestigationSession{
		ObjectMeta: metav1.ObjectMeta{
			Name:      crdName,
			Namespace: namespace,
			Labels: map[string]string{
				LabelManagedBy: "kubernaut-apifrontend",
				LabelUser:      sanitizeLabelValue(username),
				LabelRRName:    sanitizeLabelValue(rrName),
			},
		},
		Spec: v1alpha1.InvestigationSessionSpec{
			RemediationRequestRef: v1alpha1.ObjectRef{Namespace: rrNamespace, Name: rrName},
			A2ATaskID:             kaSessionID,
			UserIdentity: v1alpha1.SessionUser{
				Username: username,
				Groups:   groups,
			},
			JoinMode: v1alpha1.SessionJoinModeTakeover,
		},
	}
}

// emitSessionCreatedAudit emits an EventSessionCreated audit event when an
// auditor is configured. No-op otherwise.
func (s *CRDSessionService) emitSessionCreatedAudit(ctx context.Context, username string, detail map[string]string) {
	if s.auditor == nil {
		return
	}
	s.auditor.Emit(ctx, &audit.Event{
		Type:   audit.EventSessionCreated,
		UserID: username,
		Detail: detail,
	})
}

// IsMaterialized returns true if the session's CRD has been created in K8s.
func (s *CRDSessionService) IsMaterialized(sessionID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, hasCRD := s.crdIndex[sessionID]
	_, isPending := s.pendingConfigs[sessionID]
	return hasCRD && !isPending
}

// CreateISConfig holds parameters for creating an InvestigationSession CRD
// without requiring a KA session ID. This supports the pure CRD-driven
// coordination model where IS existence signals interactive intent to AA.
type CreateISConfig struct {
	RRNamespace string
	RRName      string
	TaskID      string // A2A task ID (semantically correct for spec.a2aTaskID)
	Username    string
	Groups      []string
	JoinMode    v1alpha1.SessionJoinMode
}

// linkConcurrentIS handles the AlreadyExists race in
// CreateInvestigationSession (OCR round-7 pass-3): a concurrent writer
// created the CRD in the window after reconcileExistingIS verified
// NotFound, so the foreign-owner check ran on stale state. Re-verify —
// reconcile now sees the existing object and applies the same same-user /
// single-driver checks — and register the TaskID linkage only when the
// existing CRD is verifiably ours. If the race persists (!done), fail
// closed and let the caller retry rather than binding the TaskID to a
// potentially foreign CRD.
func (s *CRDSessionService) linkConcurrentIS(ctx context.Context, crdName string, cfg CreateISConfig, cause error) (string, error) {
	done, result, uid, verifyErr := s.reconcileExistingIS(ctx, crdName, cfg)
	if done {
		if verifyErr == nil {
			s.registerTaskCRDLink(crdName, cfg.TaskID, uid)
		}
		return result, verifyErr
	}
	return "", fmt.Errorf("create IS CRD: concurrently created, retry: %w", cause)
}

// registerTaskCRDLink records the TaskID → CRD-name linkage that Create()'s
// early-CRD path reads (OCR round-7): crdIndex[TaskID], the crdOwners owner
// claim, and the materialized marker — all in ONE critical section (pass-4:
// markCRDMaterialized re-acquires mu and left a window where a concurrent
// Create saw crdIndex set but crdMaterialized unset). Called from every
// CreateInvestigationSession exit path that leaves a live IS CRD behind
// (fresh create, reconcile-done idempotent re-entry, AlreadyExists).
//
// The owner claim is guarded (pass-4): a live ADK session may already have
// claimed this CRD (crdOwners[crdName] == that session's ID). Overwriting
// the claim back to the TaskID would re-enable double-binding one CRD to
// two sessions; claim only when unmapped or already the task's own.
func (s *CRDSessionService) registerTaskCRDLink(crdName, taskID string, uid types.UID) {
	s.registerTaskCRDLinkClaim(crdName, taskID, false, uid)
}

// registerTaskCRDLinkClaim is registerTaskCRDLink with a forced-claim
// variant for the REPLACEMENT path (CodeRabbit r5027845931): when
// CreateInvestigationSession deleted a terminal predecessor and created a
// fresh CRD under the same name, the old generation's owner claim is
// STALE — a live session from the previous generation must not keep
// crdOwners pointing at a CRD it no longer owns (its Delete would destroy
// the replacement). force=true claims unconditionally; the guard remains
// for idempotent re-entry over the SAME CRD generation. uid records the
// generation's UID for the retention-link generation check (ocr-gate
// round-15); empty leaves any prior record untouched.
func (s *CRDSessionService) registerTaskCRDLinkClaim(crdName, taskID string, force bool, uid types.UID) {
	// Destructive-window serialization (ocr-gate round-14): Delete holds
	// this same per-CRD lock across its ownership check + API delete, so a
	// task claim cannot register the name inside that window. Lock order
	// phase→mu matches Delete and acquireLinkageLock.
	unlockPhase := s.lockSessionTransitions(crdName)
	defer unlockPhase()

	s.registerTaskCRDLinkClaimLocked(crdName, taskID, force, uid)
}

// registerTaskCRDLinkClaimLocked is registerTaskCRDLinkClaim's
// mu-guarded body for callers that already hold the per-CRD phase lock
// (CreateInvestigationSession's replacement path holds it across the
// create + force-claim so no concurrent Delete can observe the stale
// owner in between; ocr-gate round-15, CodeRabbit 5033836718,
// 5033786490, 5033786501).
func (s *CRDSessionService) registerTaskCRDLinkClaimLocked(crdName, taskID string, force bool, uid types.UID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.crdIndex[taskID] = crdName
	claimed := force
	if !force {
		if owner, mapped := s.crdOwners[crdName]; !mapped || owner == taskID {
			claimed = true
		}
	}
	if claimed {
		s.crdOwners[crdName] = taskID
		// Gauge take-once (ocr-gate round-14): a task-claimed CRD is
		// never gauge-counted by this process (CreateInvestigationSession
		// sessions have no ADK session), so any tracked phase under this
		// name is an ORPHANED count — the previous owner's Delete skipped
		// the take because its reuse branch saw the name already
		// re-registered (crdOwners != its session). Take and dec it here,
		// mirroring Create's stale-entry take-once, so the count cannot
		// leak for the process lifetime.
		if stale, existed := s.sessionPhases[crdName]; existed {
			s.decSessionGauge(string(stale))
			delete(s.sessionPhases, crdName)
		}
	}
	s.crdMaterialized[taskID] = true
	if uid != "" {
		// Stale-observation guard (CodeRabbit 5037493492): the guarded
		// idempotent path reads the UID BEFORE acquiring the per-CRD
		// phase lock (reconcileExistingIS runs outside it), so a caller
		// paused across a generation replacement would otherwise
		// overwrite the replacement's UID — recorded under the lock by
		// the fresh-create path — with the OLD generation's UID,
		// poisoning every retention link created afterwards. The
		// guarded path therefore only records a UID when none is known;
		// an existing entry was recorded either under the lock
		// (fresh-create force path) or by an earlier guarded
		// registration of the same live generation, and wins. The force
		// path (claimed==true, create+claim under the lock) always
		// refreshes — its UID is lock-fresh by construction.
		if _, known := s.crdUIDs[crdName]; !known || force {
			s.crdUIDs[crdName] = uid
		}
	}
}

// CreateInvestigationSession creates an InvestigationSession CRD using the
// deterministic naming convention is-{rr.Name} (aligned with RO child CRDs:
// sp-{rr.Name}, ai-{rr.Name}, etc. per DD-AUDIT-CORRELATION-002).
//
// The CRD is created WITHOUT status.phase set — AA detects the IS via its watch
// and sets phase=Active after acknowledging the interactive session
// (BR-INTERACTIVE-010 SC-1). This enables Model A (pure CRD-driven) takeover.
//
// Idempotent:
//   - If a non-terminal IS exists for the same user, returns existing CRD name.
//   - If a terminal IS exists, deletes and recreates.
//   - If a non-terminal IS exists for a DIFFERENT user, returns single-driver error.
func (s *CRDSessionService) CreateInvestigationSession(ctx context.Context, cfg CreateISConfig) (string, error) {
	if cfg.RRName == "" {
		return "", fmt.Errorf("rrName is required for IS CRD creation")
	}
	if cfg.TaskID == "" {
		return "", fmt.Errorf("taskID is required for spec.a2aTaskID (minLength=1)")
	}
	if cfg.Username == "" {
		return "", fmt.Errorf("username is required for IS CRD creation")
	}

	crdName := fmt.Sprintf("is-%s", cfg.RRName)

	done, result, uid, err := s.reconcileExistingIS(ctx, crdName, cfg)
	if done {
		// Idempotent re-entry (existing non-terminal IS for the same
		// user): the registry linkage below is what Create()'s early-CRD
		// linkage reads, so the early return must register it too —
		// otherwise a retried CreateInvestigationSession leaves
		// crdIndex[TaskID] unset and the ADK session's retention
		// backstop silently misses (OCR round-7). The existing CRD's UID
		// records the generation for the retention-link check (round-15).
		if err == nil {
			s.registerTaskCRDLink(crdName, cfg.TaskID, uid)
		}
		return result, err
	}

	// Destructive-window serialization across the replacement create
	// (ocr-gate round-15; CodeRabbit 5033836718, 5033786490, 5033786501):
	// between client.Create below and the force-claim, crdOwners still
	// names the previous generation's owner — a concurrent Delete could
	// observe the STALE owner in that gap and destroy the replacement
	// (5033836718), and a concurrent same-user claim could register a
	// live claim the unconditional force would overwrite (5033786501).
	// Holding the per-CRD phase lock (the same lock Delete and
	// acquireLinkageLock take) across the create + claim closes both
	// windows: no Delete or claim-mode Create can interleave. This is the
	// serialization alternative to the suggested UID delete precondition:
	// one lock covers all three registration paths and Delete's whole
	// destructive sequence, where a UID precondition would still require
	// recording the UID at claim time and leaves the force-overwrite
	// race open.
	unlockPhase := s.lockSessionTransitions(crdName)
	crd := buildInvestigationSessionCRD(s.namespace, crdName, cfg)
	if cfg.RRNamespace == s.namespace {
		setRROwnerReference(ctx, s.client, s.logger, crd, cfg.RRNamespace, cfg.RRName)
	}

	createErr := s.client.Create(ctx, crd)
	if createErr == nil {
		// Fresh create (the reconcile path either saw NotFound or deleted
		// a terminal predecessor): a deleted terminal means this is a
		// REPLACEMENT generation — force the owner claim so the previous
		// generation's stale claim cannot let its session's Delete destroy
		// the replacement (CodeRabbit r5027845931). The locked variant
		// because the phase lock above is already held. crd.UID records
		// the new generation (round-15).
		s.registerTaskCRDLinkClaimLocked(crdName, cfg.TaskID, true, crd.UID)
	}
	unlockPhase()

	if createErr != nil {
		if apierrors.IsAlreadyExists(createErr) {
			return s.linkConcurrentIS(ctx, crdName, cfg, createErr)
		}
		return "", fmt.Errorf("create IS CRD: %w", createErr)
	}

	// session_id is the CRD name per the schema description and
	// buildSessionCreatedPayload reads a2a_task_id/user_identity; the old
	// task_id key left both REQUIRED fields persisting empty.
	s.emitSessionCreatedAudit(ctx, cfg.Username, map[string]string{
		"session_id":    crdName,
		"crd_name":      crdName,
		"a2a_task_id":   cfg.TaskID,
		"join_mode":     string(cfg.JoinMode),
		"rr_ref":        cfg.RRNamespace + "/" + cfg.RRName,
		"user_identity": cfg.Username,
	})

	s.logger.Info("IS CRD created",
		"crd_name", crdName,
		"rr_ref", cfg.RRName,
		"join_mode", string(cfg.JoinMode),
		"user", cfg.Username,
	)
	return crdName, nil
}

// reconcileExistingIS looks up an existing IS CRD named crdName. If found and
// still active for cfg.Username, or found and belonging to a different
// active user, it returns done=true with the appropriate (result, err) for
// the caller to return immediately. If found but terminal, it deletes it and
// returns done=false so the caller proceeds to create a fresh one. If not
// found, also returns done=false. The returned uid is the EXISTING CRD's
// generation UID (empty when no existing object was read), recorded by the
// caller for the retention-link generation check (ocr-gate round-15).
func (s *CRDSessionService) reconcileExistingIS(ctx context.Context, crdName string, cfg CreateISConfig) (done bool, result string, uid types.UID, err error) {
	var existing v1alpha1.InvestigationSession
	getErr := s.getReader().Get(ctx, types.NamespacedName{Namespace: s.namespace, Name: crdName}, &existing)
	if apierrors.IsNotFound(getErr) {
		return false, "", "", nil
	}
	if getErr != nil {
		return true, "", "", fmt.Errorf("get IS %s: %w", crdName, getErr)
	}

	if !IsTerminal(existing.Status.Phase) {
		if existing.Spec.UserIdentity.Username == cfg.Username {
			// Task-AGNOSTIC idempotency (pinned by UT-AF-1332-052): same
			// RR + same active user returns the existing CRD regardless of
			// the caller's TaskID — an A2A redelivery gets a NEW task ID
			// and must join the existing IS, not be rejected. The
			// registerTaskCRDLink call in the done path then binds the new
			// TaskID to the existing CRD; the crdOwners guard prevents a
			// rebind while a live ADK session has claimed it
			// (single-driver, OCR round-7 pass-4).
			return true, crdName, existing.UID, nil
		}
		return true, "", existing.UID, fmt.Errorf("session_active: an active investigation session already exists for RR %s/%s",
			cfg.RRNamespace, cfg.RRName)
	}
	if delErr := s.client.Delete(ctx, &existing); delErr != nil && !apierrors.IsNotFound(delErr) {
		return true, "", existing.UID, fmt.Errorf("delete terminal IS %s: %w", crdName, delErr)
	}
	return false, "", existing.UID, nil
}

// buildInvestigationSessionCRD constructs the InvestigationSession CRD for
// the pure CRD-driven coordination model (spec.status.phase left unset).
func buildInvestigationSessionCRD(namespace, crdName string, cfg CreateISConfig) *v1alpha1.InvestigationSession {
	return &v1alpha1.InvestigationSession{
		ObjectMeta: metav1.ObjectMeta{
			Name:      crdName,
			Namespace: namespace,
			Labels: map[string]string{
				LabelManagedBy: "kubernaut-apifrontend",
				LabelUser:      sanitizeLabelValue(cfg.Username),
				LabelRRName:    sanitizeLabelValue(cfg.RRName),
			},
		},
		Spec: v1alpha1.InvestigationSessionSpec{
			RemediationRequestRef: v1alpha1.ObjectRef{Namespace: cfg.RRNamespace, Name: cfg.RRName},
			A2ATaskID:             cfg.TaskID,
			UserIdentity: v1alpha1.SessionUser{
				Username: cfg.Username,
				Groups:   cfg.Groups,
			},
			JoinMode: cfg.JoinMode,
		},
	}
}

// UpdateISCorrelation writes the KA session ID to status.kaCorrelationID
// after a successful MCP connection. Best-effort: errors are logged but
// do not fail the investigation flow.
func (s *CRDSessionService) UpdateISCorrelation(ctx context.Context, crdName, kaSessionID string) error {
	if crdName == "" || kaSessionID == "" {
		return nil
	}

	var is v1alpha1.InvestigationSession
	if err := s.getReader().Get(ctx, types.NamespacedName{Namespace: s.namespace, Name: crdName}, &is); err != nil {
		return fmt.Errorf("get IS %s for correlation update: %w", crdName, err)
	}

	is.Status.KACorrelationID = kaSessionID
	if err := s.client.Status().Update(ctx, &is); err != nil {
		return fmt.Errorf("update IS %s correlation: %w", crdName, err)
	}
	return nil
}

// BackfillOwnerReference sets rrNamespace/rrName/rrUID as the OwnerReference
// on the IS CRD for this RR (named deterministically as is-<rrName>, per
// CreateInvestigationSession), enabling cascade-GC (#1300). This exists
// because #2265 deliberately creates the IS *before* its target RR (closing
// a TOCTOU race in KA's dispatch-time interactivity check) -- so
// CreateInvestigationSession's own best-effort setRROwnerReference lookup,
// which runs inline at IS-create time, necessarily misses an RR that
// doesn't exist yet. This is the deferred completion of that same
// best-effort contract, called once the RR is actually persisted.
// Best-effort: failures are logged, not returned -- the RR is already
// committed, so a backfill failure only delays cascade-GC, it doesn't lose
// functionality. A no-op if the OwnerReference is already set (idempotent).
func (s *CRDSessionService) BackfillOwnerReference(ctx context.Context, rrNamespace, rrName string, rrUID types.UID) {
	crdName := fmt.Sprintf("is-%s", rrName)

	var is v1alpha1.InvestigationSession
	if err := s.getReader().Get(ctx, types.NamespacedName{Namespace: s.namespace, Name: crdName}, &is); err != nil {
		s.logger.Error(err, "backfill OwnerReference: get IS CRD failed", "is_name", crdName, "rr_ref", rrNamespace+"/"+rrName)
		return
	}
	if len(is.OwnerReferences) > 0 {
		return
	}

	patch := client.MergeFrom(is.DeepCopy())
	is.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion: "kubernaut.ai/v1alpha1",
			Kind:       "RemediationRequest",
			Name:       rrName,
			UID:        rrUID,
		},
	}
	if err := s.client.Patch(ctx, &is, patch); err != nil {
		s.logger.Error(err, "backfill OwnerReference: patch IS CRD failed", "is_name", crdName, "rr_ref", rrNamespace+"/"+rrName)
		return
	}
	s.logger.Info("IS CRD OwnerReference backfilled", "is_name", crdName, "rr_ref", rrNamespace+"/"+rrName)
}

var rrGVK = schema.GroupVersionKind{Group: "kubernaut.ai", Version: "v1alpha1", Kind: "RemediationRequest"}

// setRROwnerReference looks up the RemediationRequest and, if found, sets an
// OwnerReference on the IS CRD so Kubernetes garbage-collects the IS when the
// RR is deleted (#1300). Best-effort: a lookup failure is logged and the IS is
// still created without an owner reference.
func setRROwnerReference(ctx context.Context, c client.Client, logger logr.Logger, crd *v1alpha1.InvestigationSession, rrNamespace, rrName string) {
	rr := &unstructured.Unstructured{}
	rr.SetGroupVersionKind(rrGVK)
	if err := c.Get(ctx, types.NamespacedName{Namespace: rrNamespace, Name: rrName}, rr); err != nil {
		logger.V(1).Info("RR lookup for owner reference failed (IS will be created without cascade GC)",
			"rr_namespace", rrNamespace, "rr_name", rrName, "error", err.Error())
		return
	}

	crd.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion: "kubernaut.ai/v1alpha1",
			Kind:       "RemediationRequest",
			Name:       rr.GetName(),
			UID:        rr.GetUID(),
		},
	}
}

var invalidLabelChars = regexp.MustCompile(`[^a-zA-Z0-9._-]`)

// sanitizeLabelValue truncates and cleans a string for use as a K8s label
// value (max 63 chars, must match [a-zA-Z0-9._-], must start and end with
// an alphanumeric character per the K8s label value specification).
func sanitizeLabelValue(v string) string {
	v = invalidLabelChars.ReplaceAllString(v, "_")
	if len(v) > 63 {
		v = v[:63]
	}
	v = strings.TrimLeft(v, "._-")
	v = strings.TrimRight(v, "._-")
	if v == "" {
		v = "unknown"
	}
	return v
}
