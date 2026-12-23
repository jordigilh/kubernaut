# Test Plan: #2918 — persist the statemachine recovery `degraded` marker in the DS session_phase_changed payload

Branch: `feat/2918-degraded-marker` (from `origin/main` @ 745cc5576)
Business requirements: BR-AUDIT-005 v2.0 (audit completeness / reconstruction)
Control objectives: AU-3 (content of audit records), AU-12 (audit generation accountability), SI-10 (enum-constrained input validation)
Design decisions: DD-AF-025 (same-version deployment policy — the DS wire contract is extended additively with an optional field, so old/new same-version AF+DS deployments coexist during rollout), ADR-034 (unified audit event schema)

## 1. Problem

The ambiguous-commit recovery in `pkg/apifrontend/session/statemachine.go` emits `EventSessionPhaseChanged` with a `degraded` detail key (`unresolved` for the transient-verification path, `true` for the committed-but-degraded path), but `buildSessionPhaseChangedPayload` (`pkg/apifrontend/audit/store_adapter.go`) maps only `event_type`/`session_id`/`from_phase`/`to_phase` and drops the key, so the DS-stored AU-12 trail cannot distinguish an unresolved/optimistic record from a confirmed or degraded-confirmed transition.

**Dependency note**: the emission lands via PR #2908 (pinned there by `IT-AF-2903-OWNER-011`), which is **not yet merged into this branch's base** — at this HEAD no production emitter writes the key. This PR is the persistence contract only: an additive optional schema field (DD-AF-025), mergeable independently of #2908.

## 2. Change set

| # | File | Change |
|---|------|--------|
| W1 | `api/openapi/data-storage-v1.yaml` | Optional `degraded` (string, enum `['unresolved', 'true']`) on `ApifrontendSessionPhaseChangedPayload` |
| W2 | `pkg/audit/openapi_spec_data.yaml` | Embedded copy (go:generate cp) |
| W3 | `pkg/datastorage/server/middleware/openapi_spec_data.yaml` | Embedded copy (go:generate cp) |
| W4 | `pkg/datastorage/ogen-client/oas_*_gen.go` | Regen (`make generate-datastorage-client`) |
| W5 | `pkg/apifrontend/audit/store_adapter.go` | `buildSessionPhaseChangedPayload` sets the field when the `degraded` key is present AND the value is one of the two enum constants; absent stays absent (never empty-string), out-of-contract values (including `""`) skip the marker but keep the AU-12 event persistable |

No change to the emission side (recovery logic) — persistence only.

## 3. Scenarios

| Scenario ID | Type | Scenario | Expected result | Verdict |
|---|---|---|---|---|
| UT-AF-2918-001 | UT (validatingStore lineage) | `degraded: "unresolved"` in Detail survives into the stored payload and passes `ValidateAuditEventRequest` (embedded-spec persist-path validation) | persisted `EventData` decodes as `ApifrontendSessionPhaseChangedPayload` with `Degraded == "unresolved"`; the serialized `event_data` JSON carries `degraded:"unresolved"` (CodeRabbit 6486182306: catches a generated-encoder regression the typed assertions cannot) | PASS |
| UT-AF-2918-002 | UT (validatingStore lineage) | `degraded: "true"` survives persistence | `Degraded == "true"`; serialized `event_data` carries `degraded:"true"` | PASS |
| UT-AF-2918-003 | UT (validatingStore lineage) | `degraded` key absent (ordinary confirmed transition) | `Degraded` unset — field absence, not empty string; serialized `event_data` omits the key entirely | PASS |
| UT-AF-2918-004 | UT (validatingStore lineage) | out-of-contract `degraded` value (producer bug), bogus and present-but-empty | event still persists; marker skipped (containment per `ambiguityReasonValue` DD-AF-012 precedent — an invalid enum value must not drop the AU-12 event); empty string persists as field absence | PASS |
| UT-AF-1156-005 (regression) | UT | Existing event-type mapping for `session.phase_changed` | unchanged | PASS |

Wiring Manifest / CHECKPOINT W: the field is consumed by the production persist path (`StoreAdapter.Emit` → `buildSessionPhaseChangedPayload` → ogen client → DS), proven by `UT-AF-2918-001..003` exercising the same `ValidateAuditEventRequest` the `BufferedAuditStore` applies before buffering (pattern: `store_adapter_audit_lifecycle_persist_test.go`, #2749).

## 4. Out of scope (receipted)

- Emission-side values other than the two contract values: contained at the adapter (marker skipped, event persists — UT-AF-2918-004), per the `ambiguityReasonValue` DD-AF-012 precedent; the enum-constrained schema still rejects any bogus marker that would otherwise reach the DS boundary (SI-10).
- Any read-side projection of the marker (nothing queries it yet; follow-up if the console needs it).
- **Pre-existing sibling pattern (review-loop receipt, follow-up out of this PR's scope)**: ten other payload builders in `store_adapter.go` bare-cast Detail values into enum types without containment (`AuthMethod` ×2 :437/:447, `JoinMode` :484, `TerminalPhase` :547, `TriageOutcome` :1094, `DelegationType` :1136, `ResultType` :1146, `Decision` :1155, `Endpoint` :1166, `ToolOutcome` :1185) — same theoretical drop-the-event exposure, all producer-controlled constants, none touched by this diff.
- **Pre-existing harness gap (receipt, inherited from the #2749 validatingStore pattern)**: production `BufferedAuditStore.StoreAudit` (`pkg/audit/store.go:401-405`) additionally enforces the event_type/EventData discriminator match, which `validatingStore` does not mirror; both match for `phase_changed` so the specs are unaffected.
- **Pre-existing detail key (receipt)**: `service.go:612` emits `"forced": "true"` on the force path, which the builder ignores — predates this PR; unrelated to the `degraded` marker.

## 5. Gates

- `go build ./...` — PASS
- `golangci-lint run --timeout=5m` — 0 issues
- `go test ./pkg/apifrontend/... ./pkg/datastorage/... ./pkg/audit/...` — PASS (one pre-existing timing flake `UT-KA-2897-001` in `pkg/audit/drain_guard_test.go`, passes on rerun, unrelated to this change)
- OCR gate (`/ocr-review`) — run pre-PR per methodology
