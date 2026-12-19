# TP-2884: AF-Managed Terminal-Remediation Follow-Up Session Type

Test Plan: #2884 — IEEE 829-2008 hybrid (Kubernaut v2.0). Rev 5 (adversarial plan-review
rounds 1-4 corrections applied).
Source spike: `docs/tests/2884/SPIKE.md` (receipts against `origin/main` @ `dda2f3f88`).

## 1. Scope

In-scope BRs:

- **BR-INTERACTIVE-012** (new): Terminal-remediation follow-up sessions — constrained,
  read-only, ephemeral, audit-captured AF session type answering questions about a terminal
  remediation from recorded context only (no KA session, no live cluster reads).
- **BR-AUDIT-005** (existing): follow-up Q&A events land in the unified audit store,
  queryable by correlation_id (rr_id), enabling full remediation reconstruction (SOC2 CC7.2).
- **BR-OPS-013** (existing): follow-up session lifecycle events auditable (init/idle/dispose).

Out of scope: console UI consumption (kubernaut-console#389), ADR-014 status-authority
amendment, live object-status reads (deferred enumerated-target tool), new personas.

**E2E tier — scoped justification (localized-change stopping rule, AGENTS.md):** this change
is a kubernaut-side capability whose end-to-end journey (console drawer → follow-up Q&A →
terminal-history rendering) is driven by the console-side lane (kubernaut-console#389), which
owns the E2E proving journey for the shared control objectives. This repo proves the control
objectives at UT + IT tiers; the CC7.2 reconstruction IT (023) exercises the real
`auditlifecycle.Service` read path that the console's E2E consumes. An AF-only process-level
E2E for the follow-up journey is deferred to the console integration to avoid duplicating the
journey in two repos; revisit at GA consolidation if the console lane does not land its E2E.

## 2. Control objectives pinned per cell

FedRAMP: AU-2 (event set), AU-3 (actor attribution, structured payloads), AU-12 (audit
generation incl. denial auditing), AC-4 (information
flow: session_id never forwarded to KA; session bound to one rr_id), AC-6 (least privilege:
tool grant + SAR verb), SI-10 (input validation on rr_id/question). SOC2: CC7.2
(reconstruction from traces). OWASP ASVS: V4.x access control (fail-closed tool exclusion,
session-to-rr binding), V5.x (input validation), V7.x (audit logging with sanitization),
V3.x (session lifecycle: TTL, lifetime cap, dispose, single active session per
(principal, rr_id)). SC-8 is unchanged (transport TLS is pre-existing and untouched).

## 3. Scenario matrix (requirements-based)

| ID | Scenario | Type | BR / Controls | Tier |
|---|---|---|---|---|
| UT-AF-2884-001 | initialize with `session_type=followup` + terminal rr_id is accepted; session bound to rr_id + principal; `followup_session_started` emitted once with rr_id correlation and principal | normal | BR-INTERACTIVE-012, AC-6, AU-2 | UT |
| UT-AF-2884-002 | initialize with non-terminal rr_id is rejected fail-closed with a typed error; rejection audited; no session retained | critical | BR-INTERACTIVE-012, AC-6, SI-10 | UT |
| UT-AF-2884-003 | unknown/absent session_type → interactive class (back-compat; stub-path interactive behavior byte-identical) | normal | BR-INTERACTIVE-012 | UT |
| UT-AF-2884-004 | unknown rr_id / malformed rr_id / oversized question rejected (SI-10) | critical | SI-10 | UT |
| UT-AF-2884-005 | second initialize same (principal, rr_id) while active → typed rejection carrying the existing session id (or the "session initializing" variant inside the claim→response window); no second session created | normal | ASVS V3 | UT |
| UT-AF-2884-006 | context assembler: envelope built from RR record + investigation summary + correlation audit timeline, stamped `as_of_terminal`; scope only from recorded targets | critical | BR-INTERACTIVE-012 | UT |
| UT-AF-2884-007 | answering scope limited to remediation: out-of-scope question → `followup_out_of_scope_refused`; **no answer delivered to the client** (constrained-LLM adjudication; structured refusal) | critical | BR-INTERACTIVE-012, AC-6 | UT |
| UT-AF-2884-008 | follow-up tool set contains only `kubernaut_followup_query`; lifecycle/write tools absent | critical | AC-6 | UT |
| UT-AF-2884-009 | Q&A audit events carry rr_id correlation, principal, sanitized text, `context_as_of`; sanitization applied before audit write | critical | BR-AUDIT-005, AU-2, AU-3, CC7.2, ASVS V7 | UT |
| UT-AF-2884-010 | session_id never forwarded to KA from a follow-up query (anti-forwarding) | critical | AC-4 | UT |
| UT-AF-2884-011 | SAR gate: `kubernaut_followup_query` verb fail-closed; no grant → denied + audited | critical | AC-6, AU-12 | UT |
| UT-AF-2884-012 | client DELETE teardown audits `followup_session_disposed` with reason `client_delete` and index-sourced principal; an un-hinted teardown (idle TTL) carries the honest `unknown` default | normal | BR-OPS-013, AU-2, AU-3 | UT |
| UT-AF-2884-013 | hard lifetime cap (config) synthesizes internal DELETE teardown; `followup_session_disposed` audited once with reason `lifetime_cap` (reaper-originated DELETE not relabeled `client_delete`) | normal | BR-INTERACTIVE-012 SC5, BR-OPS-013, AU-2, ASVS V3 | UT |
| UT-AF-2884-014 | query whose rr_id differs from the session binding → refused + audited; no context assembled for the foreign RR | critical | AC-4, AC-6 | UT |
| UT-AF-2884-015 | stub path (`Bridge == nil`): follow-up initialize fail-closed rejected; interactive stub behavior unchanged | critical | AC-6 | UT |
| UT-AF-2884-016 | concurrent duplicate initialize same (principal, rr_id): exactly one session created (atomic claim); loser gets typed rejection (initializing-variant or id-carrying) | critical | ASVS V3, AC-6 | UT |
| UT-AF-2884-017 | re-initialize after disposal (idle/cap/DELETE) succeeds: registry entry evicted via the EventStore-wrapper SessionClosed observation | normal | BR-INTERACTIVE-012 SC5, BR-OPS-013 | UT |
| UT-AF-2884-018 | follow-up disabled in config → follow-up initialize rejected fail-closed with typed error; interactive class unaffected | normal | BR-INTERACTIVE-012, AC-6 | UT |
| UT-AF-2884-019 | initialize fails after claim (SDK-level failure, no Mcp-Session-Id in response) → placeholder rolled back; (principal, rr_id) not blocked | critical | BR-INTERACTIVE-012 SC5, ASVS V3 | UT |
| IT-AF-2884-020 | wiring: followup dispatch through production `/mcp` entry (`cmd/apifrontend` stack) — initialize → query → dispose journey | wiring | Wiring Manifest R1-R5 | IT |
| IT-AF-2884-021 | wiring: SDK session→server binding routes follow-up POST/GET/DELETE; eager dispose idempotent (repeat DELETE → stable 404, one dispose audit) | wiring | Wiring Manifest R2 | IT |
| IT-AF-2884-022 | wiring: excluded tool call over the wire returns unknown-tool error (fail-closed exclusion) | wiring | AC-6 | IT |
| IT-AF-2884-023 | reconstruction: given rr_id, follow-up Q&A events reconstructable via the real `auditlifecycle.Service` read from the unified audit store alone (CC7.2) | compliance | BR-AUDIT-005, CC7.2 | IT |

Coverage: 19 UT scenarios / 19 defined (critical: 002, 004, 006, 007, 008, 009, 010, 011,
014, 015, 016, 019 — all covered), 4 IT / 4 wiring+compliance rows. No padding scenarios;
nothing pending/skipped. The max-question-size bound (UT-004) lives in
`pkg/apifrontend/config` (followup block) per Wiring Manifest R8. IT-020 additionally runs
with the real `SARChecker` and the updated `e2e-user-rbac.yaml` fixture so the new
resourceName grants through the production SAR path (Wiring Manifest R7).

## 4. Framework

Ginkgo/Gomega BDD per methodology. Mocks only for external deps (LLM runner, K8s client via
fake builder). Real business logic for assembly, gating, reuse registry, dispatch. IT-023
runs against the real `pkg/apifrontend/auditlifecycle.Service` over an embedded store adapter
— no mock audit sink for the reconstruction proof.

## 5. Execution

```bash
go test ./pkg/apifrontend/... -count=1   # suite-level; scenario IDs live in Ginkgo It() strings
go test ./pkg/apifrontend/handler/... -ginkgo.focus "UT-AF-2884" -count=1
go test ./test/integration/apifrontend/... -ginkgo.focus "IT-AF-2884" -count=1
go build ./... && golangci-lint run --timeout=5m
```
