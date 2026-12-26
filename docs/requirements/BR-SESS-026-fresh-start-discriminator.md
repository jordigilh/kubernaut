# BR-SESS-026: Fresh-Start Discriminator on the A2A Send Response

**Business Requirement ID**: BR-SESS-026
**Category**: API Frontend (AF) — Session Services
**Priority**: P1
**Target Version**: V1.6
**Status**: Approved (derived; ratified on issue #2947)
**Date**: 2026-12-25
**Related Issue**: [#2947](https://github.com/jordigilh/kubernaut/issues/2947)
**Lineage**: BR-SESS-020 (session continuity), BR-SESS-025 (stale session
invalidation) — defined in `docs/tests/1472/TEST_PLAN.md §2.3`

---

## Business Need

### Problem Statement

A send to `/a2a/invoke` either resumes an existing session or silently starts a
fresh one. The two governing windows are independent — the ActiveContextRegistry
window (2h max TTL / 10m idle) bounds only the empty-contextId redirect, while
explicit-contextId reattach is bounded by session-store residency. Past either
window the response carries no signal distinguishing fresh start from resume:
a fresh start after store loss even reuses the SAME contextId. The console
(kubernaut-console#402 AC-5) must therefore infer "fresh context started" from
client-side window knowledge — time elapsed plus whether the user explicitly
rotated — never from a receipt. This violates the #2903 arc's principle: honest
seams in the contract, not client inference.

### Business Objective

The response itself tells the console whether the send started a fresh session,
and the contract pins the full behavior for both empty and explicit contextId.

---

## Acceptance Criteria

1. A message/send response carries
   `result.metadata["kubernaut_context_started"] = "fresh_start"` exactly when
   that send created a new session; absence on the final task event means the
   session was resumed — only for sends that resolved a session (a send that
   failed before session resolution carries no create-versus-resume receipt).
2. The key is stamped only at the session-creation site (`CRDSessionService.Create`),
   which is also the `session.created` audit emission point — the stamp can
   underclaim (absent) but never overclaim.
3. The final task event is authoritative; events serialized before session
   creation may lack the key.
4. The discriminator is scoped to the send response; it does not persist into
   the session-transcript read projection. `tasks/resubscribe` streams never
   carry it; the send response is the authoritative read.
   (Contract prose documents both edges.)
5. Contract prose (`api/apifrontend/openapi/apifrontend-v1.yaml`, `/a2a/invoke`)
   documents the two-window semantics, the contract-stable bounds, the
   discriminator, and the read-missing/send-fresh pairing as intended.

---

## Controls Mapping

| Control | Application |
|---------|-------------|
| AU-2 / AU-3 | Every fresh start emits `session.created` for the resulting session_id; the transition receipt is the request-carried contextId plus that event |
| SC-7 | The stamp makes a same-contextId fresh start (store loss) visible, so a stale context cannot silently cross conversation boundaries |
| SOC2 CC7.2 | The fresh-vs-resume transition is reconstructable from audit traces |

---

## References

- Plan of record: `docs/tests/2947/IMPLEMENTATION_PLAN.md`
- Contract: `api/apifrontend/openapi/apifrontend-v1.yaml` (`/a2a/invoke`)
- Console consumer: kubernaut-console#402 (AC-5)
