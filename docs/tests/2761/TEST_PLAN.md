# Test Plan — #2761 RAR-scoped review evidence (TP-2761 v1.2)

IEEE 829-2008 hybrid. Contract baseline: [CONTRACT.md](CONTRACT.md) FROZEN v1.0
(console parity session, 2026-12-07; adversarial plan review rounds 1–2 findings
folded in — served-query error branch added, state table recounted at 13 rows,
count-pin enumeration completed at 17 Expect sites, rbacdocs gate added).

## Scope

`kubernaut_list_approval_request_evidence` (new tool), shared #2749 core extraction
(`auditlifecycle.ReadPage`), registration + grant + rbacdocs surfaces. Out of scope:
console rendering (kubernaut-console #274), DS query internals (pinned by #2749
suites), `kubernaut_get_approval_request` / `kubernaut_approve` wire (unchanged —
#2783 watch-out).

## Business requirements & controls

| Requirement | Controls | Proving tier |
|---|---|---|
| BR-AUDIT-005 reconstruction scoping | AU-9 (fail-closed correlation) | UT 003–008 |
| BR-AUDIT-006 approval audit trail surface | AU-3 (attribution), CC7.2 (read trail) | UT 015–016, IT 004 |
| #2565 approval-safety lineage (typed/redacted read) | ASVS 7.x, AU-9 | UT 013–014 |
| Narrow reviewer grant | AC-6 | IT 001 |
| Input validation | SI-10 | UT 001–002 |
| Retention posture carried | AU-11 | UT 013 (per-event fields) |

## Scenario matrix (UT — every CONTRACT.md §5 state-table row has a proving test)

See IMPLEMENTATION_PLAN.md RED table, UT-AF-2761-001 … 018. State-table coverage:
**13/13 rows** (not_found ×5, unavailable ×5, partial ×2, empty, success). The
byte-trim data-loss path (F1) is proven by UT-010's join-across-pages assertion plus
the ≥1-event floor; the short-page cursor rule by UT-011. Critical scenarios (state
table, redaction, cursor compensation, grant, audit fingerprint) at 100%; all 18
defined UT scenarios proven — no additional tests beyond the contract's scenarios.

## Integration

IT-AF-2761-001…004 per IMPLEMENTATION_PLAN.md, including the 17-site count-pin
enumeration (plus every `It()` title naming a tool count) and the rbacdocs parity gate
(FocusAreaCatalog + regenerated ROLES_AND_CAPABILITIES.md). Mocks: DS client (external
dependency), fake K8s client for RAR fixtures. No production-code mocks.

## Fixture ground-truth fidelity

- RAR fixtures carry `Spec.RemediationRequestRef.Name` + controller owner ref, matching
  the real CRD shape (`api/remediation/v1`), and at least one group-ful target kind
  (`apps/v1`) where target identity is rendered.
- DS `CorrelationAuditPage` fixtures mirror the ds layer's typed projection (itself
  pinned against the DS wire by #2749 suites) — including `PaginationKnown`,
  `Attribution.CaseRef`, `RetentionDays *int` nullability.
- Contract fidelity is checked against the committed CONTRACT.md, not session memory.

## Write-set enumeration (review checkpoint)

The extraction moves writers of: `Page` construction (from `Service.Read` to
`ReadPage`), `resolveCase` callers, `projectPage` callers. Every reachable state of the
Console route (success/partial/empty/not_found/unavailable/forbidden, scan-bound
exhaustion, PaginationKnown-missing, error-path audit emission with served-page
`total_events`) must have the same writer before and after — proven by running the
existing auditlifecycle suite unchanged against the extracted core. Verified blast
radius: `Service.Read` has exactly one caller (handler/console_audit_lifecycle.go:69);
`policyread` uses only `ValidCorrelationID` (untouched); `cmd/apifrontend/main.go:947`
only constructs the service.

## Gates

`go build ./...`; `golangci-lint run --timeout=5m`; `make test`; `make
docs-roles-matrix` (no diff); focused: `go test ./pkg/apifrontend/auditlifecycle/...
./pkg/apifrontend/tools/... ./pkg/apifrontend/handler/... ./pkg/apifrontend/agent/...`
