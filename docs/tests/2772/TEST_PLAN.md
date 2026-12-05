# Test Plan: AF Console Policy-Context Read (#2772)

**Issue**: #2772 · **Pattern**: DD-AF-018 / DD-AF-020 · **Consumer**: kubernaut-console#232
**Scope**: `pkg/apifrontend/policyread`, `pkg/apifrontend/handler`, `pkg/apifrontend/audit`,
`cmd/apifrontend`, AF + DataStorage OpenAPI specs.

## 1. Contract decisions under test

- `GET /api/v1/console/policies/context`, no query parameters, GET only.
- Two engines (`aiAnalysis`, `signalProcessing`); AIAnalysis carries threshold, SP omits it.
- `revision` = `sha256:` of the policy ConfigMap key content read at request time;
  `revisionSource=configMap-content`.
- `updatedAt` from newest ConfigMap `managedFields[*].time` else `creationTimestamp`;
  `updatedAtSource` names the source.
- AIAnalysis health = newest bounded AIAnalysis record's `DegradedMode`
  (healthy/degraded); no records → unknown. SP health = unknown (no persisted signal).
- Rego source is returned read-only, capped at 64 KiB, with `sourceTruncated`.
- `recentEvaluations` ≤ 20, newest first, AIAnalysis only, each with `caseId`/`caseLink`
  (server-issued audit-lifecycle link; the audit route authorizes independently).
- One typed audit event per authenticated read; no source text/case ids in the payload.

## 2. Unit scenarios (requirements-based)

| ID | Scenario | Control |
|---|---|---|
| UT-AF-2772-SOURCE-001 | Source returns both engines' content + metadata + threshold in one read | BR-AI-085, BR-AI-088 |
| UT-AF-2772-SOURCE-002 | Missing policy ConfigMap/key/runtime ref fails closed | SI-10 |
| UT-AF-2772-SOURCE-003 | `updatedAt` uses newest managedFields time; falls back to creationTimestamp | AU-3 provenance |
| UT-AF-2772-AUTH-001 | nil identity rejected | AC-6 |
| UT-AF-2772-AUTH-002 | service account rejected | AC-6 |
| UT-AF-2772-AUTH-003 | nil authorizer → unavailable | AC-6 |
| UT-AF-2772-AUTH-004 | SAR error → unavailable, no source read | AC-6 |
| UT-AF-2772-AUTH-005 | denied capability → forbidden, no source read | AC-6 |
| UT-AF-2772-CONTEXT-001 | Both engines projected, SP has no threshold | BR-AI-085/088 |
| UT-AF-2772-CONTEXT-002 | Revision has the documented `sha256:<hex>` shape; source text matches | AU-3, BR-AI-030 |
| UT-AF-2772-CONTEXT-003 | Oversized source capped, truncated marker set | ASVS V8 |
| UT-AF-2772-CONTEXT-004 | Latest degraded AIAnalysis → degraded health with observedAt | BR-AI-014 |
| UT-AF-2772-CONTEXT-005 | Latest healthy AIAnalysis → healthy health | BR-AI-014 |
| UT-AF-2772-CONTEXT-006 | No AIAnalysis → unknown AIAnalysis + SP health | BR-AI-014 |
| UT-AF-2772-CONTEXT-007 | Evaluations newest-first, bounded to 20 | CC7.2 |
| UT-AF-2772-CONTEXT-008 | Evaluation caseId/caseLink derived from RR ref | AU-2/CC7.2 |
| UT-AF-2772-CONTEXT-009 | SP evaluations explicitly empty | honesty |
| UT-AF-2772-CONTEXT-010 | Source read error / history error → unavailable | ASVS V7 |
| UT-AF-2772-CONTEXT-011 | Missing source/history, incomplete or duplicate engine set → unavailable | ASVS V7 |
| UT-AF-2772-CONTEXT-012 | Correlation falls back to the deprecated RemediationID; absent correlation omits caseId/caseLink | AU-2 |
| UT-AF-2772-CONTEXT-013 | Truncation never splits a UTF-8 sequence | ASVS V8 |
| UT-AF-2772-CONTEXT-014 | A newer non-evaluated (in-flight) record does not mask the last engine observation | BR-AI-014 |
| UT-AF-2772-CONTEXT-015 | Absent InvestigationMetadata is unknown, never healthy | BR-AI-014 |
| UT-AF-2772-CONTEXT-016 | Timestamp ties resolve deterministically (order-independent) | CC7.2 |
| UT-AF-2772-CONTEXT-017 | Auto-approved evaluation still reports recorded healthy/degraded health | BR-AI-014 |
| UT-AF-2772-CONTEXT-018 | Persisted bare policy hash is normalized to match engine revision | BR-AI-030 |
| UT-AF-2772-CONTEXT-019 | Unfollowable case identity (over-long or invalid chars) is omitted, keeping the page schema-valid | SI-10 |
| UT-AF-2772-CONTEXT-020 | DS-less deployment keeps caseId but omits the link to the unregistered audit route | AU-3 |
| UT-AF-2772-CONTEXT-021 | Matched-rule bounds never split UTF-8 | ASVS V8 |
| UT-AF-2772-CONTEXT-022 | Missing AI threshold, SP threshold or unpaired update metadata fails before the history scan | ASVS V7 |
| UT-AF-2772-CONTEXT-023 | Matched-rule tie-break is element-wise and traversal-order independent | CC7.2 |
| UT-AF-2772-AUDIT-001 | Deferred service audit records success and failure states | AU-2/AU-3 |
| UT-AF-2772-AUDIT-002 | Handler-boundary emitter records the final wire state | AU-2/AU-3 |
| UT-AF-2772-AUDIT-UNION-001 | Generated event union validates the policy-context payload | AU-2/AU-3 |

## 3. Integration scenarios (wiring + contract)

| ID | Scenario | Control |
|---|---|---|
| IT-AF-2772-ROUTE-001 | Production router dispatches the context route on the authenticated chain; non-GET is 405 | AC-6, SC-8 |
| IT-AF-2772-HTTP-001 | 200 page; no query params required | SI-10 |
| IT-AF-2772-HTTP-002 | Any query parameter → 400 RFC 9457 | SI-10 |
| IT-AF-2772-HTTP-003 | Denied capability / SA → 403 state envelope | AC-6 |
| IT-AF-2772-HTTP-004 | Source error → 503 state-only, no partial body | ASVS V7 |
| IT-AF-2772-HTTP-005 | One audit event per read, handler-boundary state included | AU-2/AU-3 |
| IT-AF-2772-HTTP-006 | A rejected query is audited with `result_state=unavailable` | AU-2/AU-3 |
| IT-AF-2772-OPENAPI-001 | Served page satisfies `PolicyContextPage`; undocumented field rejected | SI-10 |
| IT-AF-2772-OPENAPI-002 | 400 response satisfies `ProblemDetail` | SI-10 |
| IT-AF-2772-AUDIT | Typed payload table persists each read state with the right outcome (forbidden/unavailable → failure) | AU-2/AU-3, CC7.2 |
| IT-AF-2772-PERSIST | Event survives `ValidateAuditEventRequest` against the embedded DataStorage spec (the real persist-path gate) | AU-2/AU-3, CC7.2 |
| IT-AF-2772-WIRING-001/002/003/004/005/006 | `buildRouterConfig` serves the route (001/002), an unwired source fails closed (003), `buildPolicyReadDeps` constructs the source (004) and a nil client leaves it nil (005), and case links follow audit-route registration (006); 004/005 live in `cmd/apifrontend/policyread_wiring_2584_test.go` beside the factory table | CHECKPOINT W |

## 4. Scenario coverage

34 unit scenarios + 12 integration scenarios defined; all critical (auth, fail-closed,
source-integrity, audit) are required passing. Target: ≥90% of defined scenarios with proving
assertions (100% critical). The audit persist path is additionally proven against the embedded
DataStorage spec (`IT-AF-2772-PERSIST`), not only the generated ogen validator.

## 5. Out of scope

- Operator-repo role rendering for `kubernaut_read_policy_context` (follow-up).
- Live console E2E (console repo conforms to the published spec; existing AF E2E lane covers
  the middleware tier).
- GitOps ConfigMap-vs-source drift (explicitly out of scope per #232/#2772).
