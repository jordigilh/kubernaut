# Test plan for Kubernaut Agent on Amazon Bedrock

TP-1582-v1.0 follows the [IEEE 829 hybrid template](../TEST_PLAN_TEMPLATE.md).
BumaldaOverTheWater94, 2026-12-29, branch `BumaldaOverTheWater94/bedrock`.

## 1. Introduction

Verify that an operator can run the investigation loop with a supported
Bedrock model. An incorrect region, model or credential must fail before
the agent sends a prompt. Require passing checks for every scenario and
production connection below.

## 2. References

- [Issue #1582](https://github.com/jordigilh/kubernaut/issues/1582)
- [BR-AI-086](../../requirements/BR-AI-086-llm-reasoning-token-support.md)
- [DD-LLM-006](../../architecture/decisions/DD-LLM-006-bedrock-dual-client-routing.md)
- [Identity lock](../../architecture/decisions/DD-LLM-008-restart-required-llm-identity-lock.md)
- [Independent profiles](../../architecture/decisions/DD-LLM-012-independent-sibling-llm-profile-resolution.md)

## 3. Risks and mitigations

| Risk | Prevention and evidence |
| --- | --- |
| A model or a region sends credentials to the wrong service | Exact model table, regional HTTPS hosts and no redirects. UT-001/002 and IT-002/003 |
| A stale key changes the AWS identity | Explicit IAM or key choice and isolated sibling profiles. UT-003/004 and IT-001/002 |
| A tool result loses its call ID or thinking signature | Exercise the existing client adapters across two turns and check streamed completion. IT-002/003 and AWS smoke checks |
| A reload invalidates the current conversation | Reject model changes and keep the current client on failure. IT-001 |

## 4. Scope

The first routes are Claude Haiku 4.5 on signed Runtime InvokeModel and
GPT OSS 20B on API-key Chat Completions at Runtime and Mantle.
The API Frontend, operator CRD repository, native Responses support,
model discovery and changes to the audit schema are outside this patch.

## 5. Approach

Write failing Ginkgo wiring specs before unit specs, then implement the
three routes and refactor common setup. Use real configuration resolution,
builders and clients. Substitute only the network peer in offline tests.
Compare fixtures against the pinned SDK and synthetic AWS calls. Suspend
a route if a live response contradicts the fixture or a credential crosses
an endpoint boundary. Correct the route and rerun the affected checks.

## 6. Test items

Compare against upstream `6431bfa0`. Exercise the shared transport rules,
KA runtime envelope, complete phase and alignment profiles, client builder,
reload callback and the SDK's Bedrock adaptation. Use the existing KA
Ginkgo suites beside these packages.

## 7. BR coverage matrix

| Contract | Verification |
| --- | --- |
| BR-AI-086 AC1–4, AC7–9 | Both client families keep message mapping, opt-in reasoning, tool IDs and the existing restart rule |
| BR-AI-090 | Every sibling resolves its own credential, route and model |
| FedRAMP AC-4, AC-6, SC-8 and SI-10 | Conflicting authentication, malformed regions, unsupported IDs and redirects fail closed |

Existing reasoning audit and notification paths remain responsible for
BR-AI-086 AC6 and AC10. No event type, payload, persistence, retention or
approval control changes. SOC2 CC7.2 reconstruction remains with the
existing investigation audit tests. CC8.1 covers this change's review.

## 8. Test scenarios

| Scenario | Outcome | Critical |
| --- | --- | --- |
| UT-KA-1582-001 | Only known exact model IDs select a client and endpoint | Yes |
| UT-KA-1582-002 | An invalid region or conflicting endpoint is rejected | Yes |
| UT-KA-1582-003 | Missing, blank and conflicting credentials fail closed | Yes |
| UT-KA-1582-004 | Complete profiles retain transport and reasoning validation without sharing credentials | Yes |
| IT-KA-1582-001 | Startup and reload resolve a file key and preserve the model lock | Yes |
| IT-KA-1582-002 | Claude reaches signed InvokeModel with its selected region and reasoning settings | Yes |
| IT-KA-1582-003 | Both Chat routes carry the key to the correct URL and decode provider responses | Yes |
| UT-KA-1582-005 | Stream deltas form one complete final message and a truncated stream fails | Yes |
| IT-KA-1582-004 | Mantle accepts a final usage frame after a model finish. Runtime still requires the transport terminator | Yes |
| UT-KA-1582-006 | Turn validation rejects a mismatched finish, duplicate call IDs, malformed arguments and tools outside this turn | Yes |
| IT-KA-1582-005 | The actual agent executes both valid calls once and executes neither when the second is invalid | Yes |
| IT-KA-1582-006 | A missing Claude stop, a Chat service error or a changed tool identity blocks stream completion | Yes |
| UT-KA-1582-007 | The Claude thinking budget allows room for the answer and honors an explicit cap | Yes |
| IT-KA-1582-007 | Resolved thinking and runtime temperature produce valid signed requests in both modes | Yes |

Require 7/7 unit scenarios and 7/7 wiring points. A focused AWS journey
checks external wire behavior. It does not certify a deployed cluster.

## 9. Test cases

1. Load static and runtime YAML, resolve the complete profile and build
   the client. Rotate a temporary key. Change the model during reload and
   verify that the previous identity remains active.
2. Use synthetic AWS credentials and set unrelated first-party defaults.
   Check the regional host, signature scope, path, API version and
   reasoning fields. Reject a conflicting bearer token.
3. Send chat requests to both GPT OSS routes. Check model, authorization,
   usage and results. Refuse redirects before a second request.
4. Try an unknown model, missing credentials, conflicting authentication,
   malformed region, override endpoint and incompatible reasoning setting.
   Verify the failure precedes model dispatch.

## 10. Environmental needs

Use the Go toolchain and Ginkgo/Gomega versions in `go.mod`. Offline
checks need no AWS access. The live check uses a temporary synthetic
weather conversation in us-east-1 with a local IAM identity or a Bedrock
key. No tool is executed and no infrastructure is provisioned.

## 11. Dependencies and schedule

The existing Anthropic SDK and shared Chat client provide the protocols.
Allow 45 minutes for the plan and failing tests, 90 minutes for wiring
and 90 minutes for refactoring, documentation and checks. Roll back by
restoring the previous provider settings and restarting the agent.

## 12. Test deliverables

Commit the unit and wiring specs, configuration examples, routing notes
and this plan. Report package checks, verified AWS combinations and
remaining limitations in the pull request. Exclude credentials and prompts
from logs.

## 13. Execution

```sh
go test ./internal/kubernautagent/config ./cmd/kubernautagent -count=1 -ginkgo.focus=1582
go test ./pkg/shared/types ./pkg/kubernautagent/llm/anthropicfamily ./pkg/kubernautagent/llm/openai
go build ./...
go test ./... -run='^$' -timeout=30s
golangci-lint run --timeout=5m
make test
```

## 14. Wiring verification

| Component | Production entry point | Wiring | Spec |
| --- | --- | --- | --- |
| Profile selection | Bootstrap and reload | `ResolveEffectiveLLM`, `llmRuntimeReloadCallback` | IT-KA-1582-001 |
| Signed Claude | `buildLLMClientFromConfig` | Existing Anthropic client with Bedrock SDK option | IT-KA-1582-002 |
| Runtime and Mantle Chat | `buildLLMClientFromConfig` | Existing KA OpenAI-compatible client | IT-KA-1582-003 |
| Streaming | KA Chat client | Shared SSE reader with explicit Bedrock behavior | IT-KA-1582-004 |
| Tool handoff | Investigation loop | Validate the complete turn before returning the client response | IT-KA-1582-005 |
| Streamed tool proposal | KA client builder | Decode AWS EventStream or Chat SSE through the production SDK and transport | IT-KA-1582-006 |
| Claude reasoning | Startup and pinned client | Merge reasoning defaults and runtime temperature for both call modes | IT-KA-1582-007 |

## 15. Existing tests requiring updates

UT-KA-2258-002 must recognize the regional endpoint exemption.
UT-KA-1581-002b must still reject an unregistered provider. Replace
its historical Bedrock example with an unknown provider.

## 16. Changelog

2026-12-29 — Initial plan following the model and credential preflight.
The live tool run exposed missing final text and a Mantle usage trailer.
Added UT-005 and IT-004 before correcting the stream reader.
Review of the concurrent tool dispatcher added UT-006 and IT-005 to
verify that malformed batches cannot trigger individual actions.
A synthetic Claude InvokeModel stream confirmed that message_delta and
message_stop arrive separately. IT-006 exercises the complete sequence
and missing frames along with Chat fragment and error cases.
The same fixtures reject wrong-role replies on both protocols.
IT-001 and IT-002 exercise the startup builder and confirm that a bad
key or an ambient bearer token cannot replace the current client.
Synthetic IAM requests exposed an implicit thinking budget above the
default output cap and a conflicting temperature. UT-007 and IT-007
cover both constraints and the disabled-thinking control.
