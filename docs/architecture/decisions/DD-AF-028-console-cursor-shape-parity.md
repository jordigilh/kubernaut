# DD-AF-028: Console Cursor Shape Parity — Emitted Cursor Fields

Status: Ratified on issue #2983 (2026-12-30). Extends the #2977 parity fix
(PR #2978, DD-AF-026 amendment) from the transcript route to the three
remaining bare console cursor fields.

## Context

Three emitted console cursor fields were bare `type: string` while their
routes' cursor request params are patterned: `ManagedResourcePage.next_cursor`
and `PolicyScopePage.nextCursor` (both gated by `ConsoleCursor`,
`^[A-Za-z0-9._~-]+$`, maxLength 512) and `WorkflowCatalogPage.nextCursor`
(gated by `ConsoleWorkflowCursor`, `^v1:[0-9]+$`, maxLength 32). As written,
the schemas permitted a server-issued cursor the param rejects — the paging
walk strands mid-list. Four sibling fields (`AuditLifecyclePaging`,
`ConsoleRemediationCasePaging`, `ConsoleExecutionPaging`,
`ConsoleExecutionHistoryPaging`) were already symmetric.

## Decision

Pin each emitted field's derivation-guaranteed shape, opacity prose retained
(shape validation is not parsing):

- `ManagedResourcePage.next_cursor` and `PolicyScopePage.nextCursor` carry
  `pattern: '^r-[0-9a-f]{64}$'` — `AssemblePage`
  (pkg/fleet/inventory/types.go) emits the last item's canonical resource
  ID, produced by `CanonicalResourceIDChecked` as `"r-" + hex(sha256(...))`
  in both lanes (the local `policyread` reader and the FMC remote reader,
  pkg/fleet/fmc/inventory_reader.go). The server already validates the
  incoming cursor against this exact pattern (`resourceIDPattern`).
- `WorkflowCatalogPage.nextCursor` carries `pattern: '^v1:[1-9][0-9]*$'` —
  `encodeCursor` (pkg/apifrontend/workflowread/service.go) emits
  `"v1:" + offset` with the value strictly positive (emitted only when more
  items remain); matches the remediation-case and execution paging
  siblings' convention.

## Acceptance

- `console_cursor_shape_parity_openapi_2983_test.go`
  (IT-AF-2983-OPENAPI-001/002/003, FedRAMP SI-10) pins the three patterns
  (RED observed: expected `""` to equal each pattern).
- All spec-conformance suites (handler, policyread, workflowread, fleet)
  pass unchanged — no fixture hand-builds a cursor the patterns reject.
- Zero runtime delta: no codegen from `apifrontend-v1.yaml`.

## Residuals

- The `ConsoleCursor` request param accepts a superset
  (`^[A-Za-z0-9._~-]+$`, maxLength 512) of what the managed-resources and
  policy-scope servers actually validate (`^r-[0-9a-f]{64}$`) — the param
  under-states server validation; tightening it is a client-facing contract
  change left out of this slice.
