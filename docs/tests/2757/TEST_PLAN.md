# Issue #2757 — Test Plan (IEEE 829-2008 hybrid)

Branch `issue-2757-triage`. BRs: BR-API-021, BR-AUDIT-005, BR-CRD-001, BR-AUTH-001.
Framework: Ginkgo/Gomega. No native fuzz/benchmark exceptions applicable (no untrusted-input parsers beyond bounded query params, which get scenario UTs).

## Control objectives

| Objective | Tests proving it |
|---|---|
| FedRAMP AC-6 (least privilege, denied/missing withhold data+counts) | UT-AF-2757-AUTH-*, IT-AF-2757-ROUTER-*, E2E-AF-2757-RBAC |
| FedRAMP AU-2/AU-3 (read audit events, structured payloads) | IT-AF-2757-AUDIT |
| FedRAMP SI-10 (input validation, query rejection) | UT-AF-2757-QUERY-*, IT-AF-2757-OPENAPI |
| SOC2 CC6.1 (authz enforcement), CC7.2 (observable reads) | IT-AF-2757-ROUTER-*, IT-AF-2757-AUDIT |
| OWASP ASVS V4.3 (forced authz per request), V5.2 (server-side validation), V8.2 (logging) | UT/IT negative scenarios below |

## Unit tests (`pkg/apifrontend/remediationcase/`)

List service:
- UT-AF-2757-LIST-001 success — rows projected from RR list, envelope state success, snake_case keys
- UT-AF-2757-LIST-002 filters — phase/kind/name server-side filtering
- UT-AF-2757-LIST-003 paging — limit/next_cursor/has_more correctness across page boundary; last page has no cursor
- UT-AF-2757-LIST-004 no fabricated total — envelope never emits `total`
- UT-AF-2757-LIST-004b has_more is conservative — true whenever the page is full and further-row existence is unknown; empty page with has_more=false is the only successful-empty
- UT-AF-2757-LIST-008 page drift — insert/delete between pages (mutating list, retention deletes) yields best-effort pages with no fabricated totals, no access expansion, deterministic namespace/name ordering; stale never emitted
- UT-AF-2757-LIST-005a first-page empty — zero RRs exist → state empty, has_more=false
- UT-AF-2757-LIST-005b exhausted-cursor empty — final page after last full page returns state success with empty cases[] and has_more=false (distinct from first-page empty)
- UT-AF-2757-LIST-006 unavailable — K8s client error → state unavailable, no partial rows
- UT-AF-2757-LIST-007 provenance — source + observed_at always present on non-error states
- UT-AF-2757-QUERY-001 invalid cursor → rejected, no data
- UT-AF-2757-QUERY-002 known parameter with an INVALID value (e.g. phase=Everything) and unknown parameter NAMES are each rejected with 400 (two distinct malformed shapes; clusterread query-rejection pattern)
- UT-AF-2757-QUERY-003 oversized/unbounded limit → REJECTED with 400 (an explicitly out-of-bounds limit is a malformed request, never clamped; the service clamps only defensively for in-process callers)
- UT-AF-2757-QUERY-004 malformed rr_id path param (case + workspace reads) → rejected before authz and backend call, state-only response
- UT-AF-2757-INDEX-001 cache-index wiring — service lists IS via FieldIndexRRName; fake-client UT setup uses WithIndex (sa_guard_test.go:117-118 pattern); missing index fails the test, not silently

Case service:
- UT-AF-2757-CASE-001 success — full case projection: spec (incl. alert scope from RR spec), lifecycle (overall_phase, phase_progress, conditions, timestamps, completion_status), attribution operator_audit
- UT-AF-2757-CASE-002 missing — RR not found → not_found, no data (never another record; exact rr_id identity)
- UT-AF-2757-CASE-003 unavailable — K8s error → unavailable
- UT-AF-2757-CASE-004 empty vs missing — RR exists, no conditions/attribution recorded → success with not-recorded markers, distinct from not_found
- UT-AF-2757-CASE-005 partial — DS attribution enrichment fails at runtime, K8s OK → state partial, RR-recorded data intact; nil-DS deployment (no DS client wired) → state success with not-recorded attribution marker, enrichment omitted
- UT-AF-2757-CASE-006 alert scope never inferred from target — target-only RR yields empty alert scope with provenance, no inference
- UT-AF-2757-CASE-007 exact-identity binding — response case.id equals requested rr_id; any id mismatch fails closed not_found
- UT-AF-2757-CASE-009 partial completeness invariant — completeness=partial only ever appears with state=partial
- UT-AF-2757-CASE-010 DS enrichment positive path — successful bounded (200-event cap) QueryCorrelationAuditEvents join adds attribution.audit_recorded{initiator, acting_users[], truncated} with merge/dedupe semantics vs operator_audit; when the DS page reports HasMore, truncated=true and state=partial; field-level exposure assertion (no fields beyond the envelope contract)
- UT-AF-2757-CASE-011 malformed rr_id — rejected before authz/backend call, state-only response (SI-10, clusterread path-validation pattern)
- UT-AF-2757-AUTH-001 nil user / service account → forbidden before any backend call
- UT-AF-2757-AUTH-002 authorizer error → authorization INFRASTRUCTURE failure fails closed `unavailable` (not forbidden), no data or counts

Workspace service (three DISTINCT absence outcomes — one state is never accepted in place of another: an existing RR with no candidate sessions is `missing` (200, verification.outcome=missing); a selected session failing the owner-UID predicate is `unverified` (200, verification.outcome=unverified); an unknown RR is `not_found` (404 state-only envelope)):
- UT-AF-2757-WS-001 verified — single session, IS-specific predicate (ownerRef GVK+Name+UID vs spec.remediationRequestRef, **no Controller requirement**) matches the real non-controller ownerRef shape; fixture mirrors session/service.go setRROwnerReference output
- UT-AF-2757-WS-001b no-ownerRef fail-closed — best-effort-backfill session with no ownerRef → unverified, no session data (ObjectRef has no UID; name-only cannot prove identity)
- UT-AF-2757-WS-002 missing — RR exists, zero candidate sessions index-resolve → missing, no data (distinct from unverified and from not_found)
- UT-AF-2757-WS-003 unverified — multiple non-terminal candidate sessions → unverified, no session data
- UT-AF-2757-WS-007 disambiguation — multiple candidates with exactly one non-terminal (Active/Disconnected, takeover shape: deterministic is-{rrName} + takeover CRD) → that session wins disambiguation; verification outcome then follows the predicate (fixture carries a matching ownerRef → verified); all-terminal multiple → unverified. Variant: no-ownerRef disambiguation winner → unverified (backfill gap wins nothing)
- UT-AF-2757-WS-004 forged reference — session whose ownerRef or spec.remediationRequestRef carries a UID/GVK/name mismatch (the actual forgery vector) → unverified, no data (never missing and never verified)
- UT-AF-2757-WS-005 exposure boundary — response contains ONLY rr_id/name/phase/created_at/verification; no UserIdentity sub, no lease holder (field-level assertion)
- UT-AF-2757-WS-005b rr_id echo — workspace envelope carries exactly the requested rr_id; an unknown rr_id fails closed `not_found` (404 state-only envelope; `missing` is reserved for an existing RR with no candidate sessions)
- UT-AF-2757-WS-006 unavailable — K8s error → unavailable; also `Healthy=false` with a failed bounded fresh `WaitForCacheSync` → `unavailable`, no data (readiness gate; recoverable when a later sync succeeds)

## Integration tests

- IT-AF-2757-ROUTER-{LIST,CASE,WS} — real mux dispatch through `consoleReadChain`, auth chain enforced, 401/403 paths
- IT-AF-2757-ROUTER-NEGFORGED — forged rr_id / cross-case substitution attempts return not_found, never another case's data
- IT-AF-2757-OPENAPI — handler responses schema-validated against `apifrontend-v1.yaml` (SI-10 pattern)
- IT-AF-2757-WIRING-{LIST,CASE,WS} — `cmd/apifrontend/main.go` constructs and registers all three routes (pattern: clusterread_wiring_2750_test.go)
- IT-AF-2757-AUDIT — read audits emitted with actor attribution on success; forbidden/not_found emit state-only
- IT-AF-2757-AUDIT-ADAPTER — store-adapter payload schema conformance against data-storage-v1.yaml + pkg/audit/openapi_spec_data.yaml mirror (pattern: store_adapter_2750_test.go)
- IT-AF-2757-ROLESDOC — the hand-written console-roles section of docs/user/ROLES_AND_CAPABILITIES.md documents both new capabilities (doc-consistency check; the capabilities are NOT added to the generated roles matrix — console SAR capabilities are not MCP tools)

## E2E

- E2E-AF-2757-RBAC — minimally privileged console identity (remediation tracking only): lists cases, reads case + workspace; identity without the capability gets forbidden with zero data; identity with investigative-only grants cannot list
- E2E-AF-2757-JOURNEY — recorded RR journey: list → case → workspace verification (proves AC-6, AU-2/AU-3, SI-10 control objectives end-to-end)

## Coverage targets

UT scenario coverage ≥ 90% of the matrix above (target 100% of critical: AUTH-*, WS-002/003/004/005, CASE-002/005); all wiring points 100% via Wiring Manifest ITs. No coverage-only tests; every scenario asserts a business outcome.
