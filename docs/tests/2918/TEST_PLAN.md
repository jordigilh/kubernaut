# Test Plan: #2918 — persist the statemachine recovery `degraded` marker in the DS session_phase_changed payload

Branch: `feat/2918-degraded-marker` (from `origin/main` @ 745cc5576)
Business requirements: BR-AUDIT-005 v2.0 (audit completeness / reconstruction)
Control objectives: AU-3 (content of audit records), AU-12 (audit generation accountability), SI-10 (enum-constrained input validation)
Design decisions: DD-AF-025 (same-version deployment policy — the DS wire contract is extended additively with an optional field, so old/new same-version AF+DS deployments coexist during rollout), ADR-034 (unified audit event schema)

## 1. Problem

The ambiguous-commit recovery in `pkg/apifrontend/session/statemachine.go` (PR #2908, pinned by `IT-AF-2903-OWNER-011`) emits `EventSessionPhaseChanged` with a `degraded` detail key (`unresolved` for the transient-verification path, `true` for the committed-but-degraded path). `buildSessionPhaseChangedPayload` (`pkg/apifrontend/audit/store_adapter.go`) maps only `event_type`/`session_id`/`from_phase`/`to_phase` and drops the key, so the DS-stored AU-12 trail cannot distinguish an unresolved/optimistic record from a confirmed or degraded-confirmed transition.

## 2. Change set

| # | File | Change |
|---|------|--------|
| W1 | `api/openapi/data-storage-v1.yaml` | Optional `degraded` (string, enum `['unresolved', 'true']`) on `ApifrontendSessionPhaseChangedPayload` |
| W2 | `pkg/audit/openapi_spec_data.yaml` | Embedded copy (go:generate cp) |
| W3 | `pkg/datastorage/server/middleware/openapi_spec_data.yaml` | Embedded copy (go:generate cp) |
| W4 | `pkg/datastorage/ogen-client/oas_*_gen.go` | Regen (`make generate-datastorage-client`) |
| W5 | `pkg/apifrontend/audit/store_adapter.go` | `buildSessionPhaseChangedPayload` sets the field presence-based: only when the `degraded` detail key exists; absent stays absent (never empty-string) — same presence convention as the transcript payload's optional fields |

No change to the emission side (recovery logic) — persistence only.

## 3. Scenarios

| Scenario ID | Type | Scenario | Expected result | Verdict |
|---|---|---|---|---|
| UT-AF-2918-001 | UT (validatingStore lineage) | `degraded: "unresolved"` in Detail survives into the stored payload and passes `ValidateAuditEventRequest` (embedded-spec persist-path validation) | persisted `EventData` decodes as `ApifrontendSessionPhaseChangedPayload` with `Degraded == "unresolved"` | PASS |
| UT-AF-2918-002 | UT (validatingStore lineage) | `degraded: "true"` survives persistence | `Degraded == "true"` | PASS |
| UT-AF-2918-003 | UT (validatingStore lineage) | `degraded` key absent (ordinary confirmed transition) | `Degraded` unset — field absence, not empty string | PASS |
| UT-AF-2918-004 | UT (validatingStore lineage) | out-of-contract `degraded` value (producer bug) | event still persists; marker skipped (containment per `ambiguityReasonValue` DD-AF-012 precedent — an invalid enum value must not drop the AU-12 event) | PASS |
| UT-AF-1156-005 (regression) | UT | Existing event-type mapping for `session.phase_changed` | unchanged | PASS |

Wiring Manifest / CHECKPOINT W: the field is consumed by the production persist path (`StoreAdapter.Emit` → `buildSessionPhaseChangedPayload` → ogen client → DS), proven by `UT-AF-2918-001..003` exercising the same `ValidateAuditEventRequest` the `BufferedAuditStore` applies before buffering (pattern: `store_adapter_audit_lifecycle_persist_test.go`, #2749).

## 4. Out of scope

- Emission-side values other than the two contract values: contained at the adapter (marker skipped, event persists — UT-AF-2918-004), per the `ambiguityReasonValue` DD-AF-012 precedent; the enum-constrained schema still rejects any bogus marker that would otherwise reach the DS boundary (SI-10).
- Any read-side projection of the marker (nothing queries it yet; follow-up if the console needs it).

## 5. Gates

- `go build ./...` — PASS
- `golangci-lint run --timeout=5m` — 0 issues
- `go test ./pkg/apifrontend/... ./pkg/datastorage/... ./pkg/audit/...` — PASS (one pre-existing timing flake `UT-KA-2897-001` in `pkg/audit/drain_guard_test.go`, passes on rerun, unrelated to this change)
- OCR gate (`/ocr-review`) — run pre-PR per methodology
