# Issue #2757 — Implementation Plan (ephemeral)

Console investigations reads: typed RR case lifecycle read, RR-list provenance/paging, verified workspace relationship.

Branch: `issue-2757-triage` from `origin/main` 37c5b9c7d. Baseline `go build ./...` green.

## Business requirements

- **BR-API-021** (console read provenance/capability/fail-closed model — extended to remediation cases)
- **BR-AUDIT-005** (correlation-based reconstruction; attribution from recorded audit sources)
- **BR-CRD-001** (remediation request reads)
- **BR-AUTH-001** (operator attribution, `Status.OperatorAudit`)

## Spike decisions (evidence-based)

| # | Unknown | Decision | Evidence |
|---|---------|----------|----------|
| 1 | Alert-scope source | RR **spec** fields (`SignalName`, `SignalFingerprint`, `Severity`, `SignalType`, `SignalSource`, `SignalLabels`, `ClusterID`, `FiringTime`, `ReceivedTime`), provenance `source: "remediation_request"`. No live Prometheus join — this is a recorded read. | Console coordination (PR #223): "the RR spec carries alert origin the current projection drops". `api/remediation/v1alpha1/remediationrequest_types.go:319-389`. |
| 2 | Envelope casing | **snake_case** (`observed_at`, `next_cursor`), `ConsoleReadState` vocabulary. | Clusters (#2750) and audit-lifecycle (#2749) precedent; console named #2753 clusters as preferred. Workflow catalog's camelCase is the outlier, not followed. |
| 3 | Capability naming | **New** capabilities `kubernaut_list_remediation_cases`, `kubernaut_get_remediation_case` (workspace relationship is a subresource under the get capability). Documented in the hand-written console-roles section of `docs/user/ROLES_AND_CAPABILITIES.md` (console SAR capabilities are not MCP tools — see Wiring Manifest note); no investigative/chat capability required. | Every prior console read introduced its own capability (clusterread, workflowread, auditlifecycle); roles_matrix.go:50-61 enumerates MCP tools only. |
| 4 | Paging semantics | Opaque offset cursor (`next_cursor`), `limit`, `has_more`, `completeness`; **no fabricated `total`**. | CRD List has no honest total; auditlifecycle `validateCursor` + workflowread `nextCursor` precedents. |
| 5 | Workspace exposure | Expose session `name`, `phase`, `created_at`, verification outcome only. Never `Spec.UserIdentity` (JWT sub/groups), never lease holder. | ADR-017 PII rules; `docs/services/apifrontend/security/SERVICE_BOUNDARY.md`. |
| 6 | IS→RR verification predicate | **IS-specific predicate** — ownerRef GVK+Kind+Name+UID match against `spec.remediationRequestRef`, **without** requiring `Controller=true`. Deliberate divergence from `approvalRequestOwner` (crd_tools.go:628-640): the IS creators (`setRROwnerReference`, `BackfillOwnerReference`, session/service.go:809-846) set non-controller ownerRefs, so a Controller-based predicate would return `missing` for every real session. Sessions with **no ownerRef fail closed to `unverified`**: `ObjectRef` carries only Name+Namespace (investigationsession_types.go:87-96, no UID), so name-only matching cannot prove object identity against a same-named recreated RR (retention deletes RRs after 24h) — fail-closed is the only honest outcome (issue AC: "absent/ambiguous/denied means no affordance"). | session/service.go:839-846; investigationsession_types.go:87-96; remediationrequest_types.go:548-549. |
| 7 | K8s read paths (**two seams**) | **RR reads** (list/case) via the **bounded policy-read client** `deps.k8sPolicyClient` (built with `policyread.WithResponseBodyLimit`, backend_deps.go:544-553 — the client workflowread is wired to, :292; scheme includes `remediationv1`, :546/:559): paged continue-token traversal with response budget and budget-halving on `ErrResponseBodyLimitExceeded` (workflowread/kubernetes.go:14-29). Nil-client degradation: bounded-client creation failure → nil source → reads fail closed `unavailable` (backend_deps.go:547-550). The MCP tools' `cfg.TypedClient` (agent/root.go:144-145) is cited only as evidence the scheme reads RRs — it is a plain `NewWithWatch` client with no budget and is NOT used. **IS reads** (workspace) via the session-controller manager's cached client + `FieldIndexRRName` (registered unconditionally: cmd/apifrontend/main.go:93 → session_infra.go:156). That client is currently private to `buildSessionInfra` — the plan adds an explicit wiring step: extend `sessionInfra` to expose the manager's client as a `client.Reader` (new seam), with a readiness gate: `Healthy=false` **or** a bounded fresh `WaitForCacheSync` attempt (short per-read timeout → `unavailable`) — the fresh attempt makes a slow-start deployment recover instead of permanently disabling the workspace read, since `Healthy` is set by a one-shot 60s sync that never retries (session_infra.go:226-235; clusterread `Ready()` pattern, clusterread.go:262-269; CacheSyncTimeout 5 min, session_infra.go:132-151). Namespace reconciliation: `cfg.Namespace` resolves to `cfg.Session.Namespace` (main.go:422, mcp_a2a_handlers.go:144), so the RR read namespace, session-cache namespace and the IS-spec "same namespace as the RR" coincide for all RRs the service can see. Fake-client UTs use `WithIndex(...FieldIndexRRName...)`. No direct apiserver field-selector dependency (avoids CustomResourceFieldSelectors/k8s≥1.31 constraint). | backend_deps.go:533-553, :288-292; workflowread/kubernetes.go:14-29; session_infra.go:36-42, :88-156; clusterread.go:262-269. |
| 8 | List ordering & drift | Deterministic sort key `namespace/name` (client-side, clusterread.go:179 pattern), documented as the pagination contract. Offset cursor is **best-effort over a re-listed snapshot**: concurrent inserts/deletes (retention deletes completed RRs after 24h) may skip or duplicate across pages; `has_more` never claims completeness. These reads **never emit `stale`** (direct K8s reads are observed-now; no registry-sync freshness source). | remediationrequest_types.go:548-549; clusterread.go:179. |

## Design

New projection service `pkg/apifrontend/remediationcase/` (pattern: `pkg/apifrontend/clusterread/clusterread.go`), three REST console reads behind the existing `consoleReadChain` (PreAuth → Auth → PostAuth → maxBody → writeDeadline):

1. `GET /api/v1/console/remediation-cases` — list envelope:
   `{state, request_id, message, source, observed_at, completeness, cases[], paging{limit, next_cursor, has_more}}`
   Rows: `{id, namespace, name, phase, kind, target, alert{signal_name, severity, signal_type}, started_at, completed_at}`. Filters: `phase`, `kind`, `name` (bounded, SI-10 validated server-side; unknown params rejected like clusterread query-rejection).
2. `GET /api/v1/console/remediation-cases/{rr_id}` — typed case read:
   `{state, request_id, source, observed_at, freshness, case{id, namespace, name, spec{kind, target, cluster_id, alert{...spec-sourced scope...}, firing_time, received_time}, lifecycle{overall_phase, phase_progress, conditions[], started_at, completed_at, completion_status}, attribution{operator_audit{last_modified_by, last_modified_at} \| "not recorded"}}`
   Field groups carry explicit provenance; missing (RR not found) vs unavailable (K8s/DS error) vs empty (no conditions recorded) are distinct `ConsoleReadState` values (`not_found`, `unavailable`, `success`/`partial`). Attribution enrichment from DS `QueryCorrelationAuditEvents` (correlation_id = RR name) is **degraded-optional and bounded**: a single correlation query capped at 200 events (auditlifecycle bound precedent); on success it adds `attribution.audit_recorded{initiator, acting_users[], truncated}` derived from `Attribution.Initiator` and distinct `ActingUser` values; when the DS page reports `HasMore`, `truncated=true` and `state=partial` (never presented as the complete recorded set); DS failure → `partial` with RR-recorded data only, and `completeness=partial` appears only together with `state=partial` (never on a success state). **Nil-DS deployment** (handler-construction time): route stays registered, enrichment omitted, `state=success` with the not-recorded attribution marker — the primary K8s source fully served the read (workflowread nil-source pattern, not the auditlifecycle route-drop pattern). Enrichment output passes the same field-level exposure boundary as the rest of the envelope. `freshness` for these reads is observed-at only (direct K8s Get; no registry-sync source) — `state: stale` is never emitted. List and case reads are namespace-scoped to the controller namespace (ADR-057 injection, matching the MCP tools); the workspace lookup runs in the session cache's namespace, which equals it (spike #7).
   Consumer-reviewed constraints (console PR #223 author):
   - **Exact-identity binding**: `case.id` MUST equal the requested rr_id; any mismatch fails closed as not_found, never another record. The workspace envelope MUST echo the rr_id it resolved (same fail-closed rule).
   - `attribution.operator_audit` is **mutation attribution only** (last modifier); it does not claim to close recorded decision/attribution history broadly.
   - `related.approval_request` (independent review link) is **cut from this slice** — no read path exists (RAR has no cache index; field-selector would reintroduce the apiserver-version dependency) and the issue's out-of-scope list tracks RAR surfaces via #2565/#2589 follow-ups. The console keeps its "not supplied by this read" marker for related records until that follow-up lands.
3. `GET /api/v1/console/remediation-cases/{rr_id}/workspace` — verified relationship:
   `{state, request_id, workspace{session_name, phase, created_at, verification{outcome: verified\|unverified\|missing, method}}}`
   Resolution: cached-client list via `FieldIndexRRName` (spike #7), verify with the **IS-specific predicate** (spike #6): ownerRef GVK+Name+UID match against `spec.remediationRequestRef`, no `Controller` requirement — a deliberate divergence from `approvalRequestOwner` because real IS ownerRefs are non-controller. Sessions with **no ownerRef fail closed to `unverified`** (ObjectRef has no UID; name-only cannot prove identity). **Disambiguation**: unique verified candidate wins; multiple candidates → unique **non-terminal** (Active/Disconnected) session wins; otherwise `unverified` with no session data. Denied/missing → state-only envelope, no data or counts (FedRAMP AC-6). The envelope **echoes the requested rr_id** (exact-identity binding, consumer requirement).

Authorization: named-capability SAR (`kubernaut.ai` / `tools` / `use` / resourceName), reject service accounts and nil users, deny-by-default on authorizer failure (clusterread `authorize()` pattern). Read audits emitted per `EmitReadAudit` (AU-2/AU-3), state-only on forbidden/not_found.

Existing MCP tools (`kubernaut_list_remediations`, `kubernaut_get_remediation`) remain unchanged for agent use; the console drops the MCP seam for these screens (per consumer coordination).

## Wiring Manifest

| Component | Production Entry Point | Wiring Code Location | IT Test ID |
|---|---|---|---|
| `remediationcase.Service` (list) | `cmd/apifrontend/main.go` handler construction | `cmd/apifrontend/main.go` (mirror clusterread block :928-954) | IT-AF-2757-WIRING-LIST |
| `remediationcase.Service` (case get) | same | same | IT-AF-2757-WIRING-CASE |
| `remediationcase.Service` (workspace) | same | same | IT-AF-2757-WIRING-WS |
| `ConsoleRemediationCaseHandler` | `pkg/apifrontend/handler/router.go` `registerConsoleRemediationCaseRoutes` | router.go + RouterConfig field | IT-AF-2757-ROUTER |
| OpenAPI contract | `api/apifrontend/openapi/apifrontend-v1.yaml` | new schemas (snake_case) | IT-AF-2757-OPENAPI (schema-conformance) |
| Read-audit events (full #2750 chain — all four artifacts + regen) | `pkg/apifrontend/audit/audit.go` event type (:104 area) | (1) event type in audit.go; (2) payload builder + **store-adapter map registration** in `pkg/apifrontend/audit/store_adapter.go` (:345 area) using ogen-generated payload types; (3) discriminator + payload schema in `api/openapi/data-storage-v1.yaml`; (4) same schemas mirrored in `pkg/audit/openapi_spec_data.yaml`; plus ogen-client regeneration | IT-AF-2757-AUDIT + IT-AF-2757-AUDIT-ADAPTER (store-adapter schema conformance, pattern store_adapter_2750_test.go) |
| Roles documentation | `docs/user/ROLES_AND_CAPABILITIES.md` **console-roles section** (hand-written, :156-169 area) | Console SAR capabilities are NOT MCP tools: do **not** add them to `rbacdocs.FocusAreaCatalog` (would break UT-INFRA-RBAC-003 parity with `ProductionAuthorizableTools`) and `make docs-roles-matrix` does not cover them. Hand-update the console-roles section only. | E2E-AF-2757-RBAC |
| IS cached-client seam | `sessionInfra` exposes the manager's client as `client.Reader` (currently private to `buildSessionInfra`) + readiness gate `Healthy`/pre-sync → `unavailable` | `cmd/apifrontend/session_infra.go` (extend `sessionInfra` struct, :36-42) + handler construction gating | IT-AF-2757-WIRING-WS (seam non-nil, indexed, gated) |
| Console RBAC E2E infra | `test/infrastructure/` (console_cluster_rbac.go pattern) | new remediation-case persona bindings | E2E-AF-2757-RBAC |

Cross-repo follow-ups (tracked, not blocking this PR): kubernaut-operator `kubernaut-console-reader` ClusterRole update for the two new capabilities; kubernaut-console #171/PR #223 wire-validation update (consumer already aligned).

## TDD sequence

- **RED**: UT (service state machine, cursor validation, envelope shapes, redaction/exposure boundary) + IT (router dispatch, auth chain, OpenAPI conformance, cmd wiring, roles documentation) — all Ginkgo/Gomega, scenario IDs in TEST_PLAN.md.
- **GREEN**: minimal service + handler + router + cmd wiring (both K8s seams) + OpenAPI schemas + console-roles documentation; CHECKPOINT W.
- **REFACTOR**: dedupe envelope-writing/query-validation against clusterread/auditlifecycle helpers where shapes coincide; error wrapping; anti-pattern checklist.

## Risks

- DS attribution enrichment adds a second backend → partial-state handling must be exhaustively tested (both backends independently failing, plus the positive-path projection and its exposure boundary).
- Takeover history creates multiple InvestigationSessions per RR (takeover CRD alongside the deterministic `is-{rrName}` session) → disambiguation rule (unique non-terminal wins) must be tested explicitly; blanket ambiguity would hide the affordance for exactly the RRs with active workspaces.
- No-ownerRef sessions (best-effort backfill gaps) fail closed to `unverified` — the affordance is withheld for those RRs until backfill succeeds; acceptable per the issue's absent ⇒ no-affordance rule, and testable.

## Confidence: 94%

Justification: all three reads follow a proven in-repo pattern (clusterread #2750) with named-capability SAR, envelope states, read-audit, OpenAPI conformance and wiring-IT precedents; data sources verified at file level; the full audit-event wiring chain, roles-documentation mechanism, IS read path and paging drift semantics were corrected against code evidence in adversarial review round 1 (9 findings addressed). Residual risk: exact DS attribution join semantics (whether recorded actor data is rich enough for the console's attribution markers) — mitigated by degraded-optional design (RR-recorded attribution stands alone) and a positive-path UT; operator ClusterRole cross-repo timing. Validation: UT ≥ 90% scenario coverage of the defined matrix, 100% of wiring points and critical security scenarios (AC-6, forged-reference, ambiguity, page drift).
