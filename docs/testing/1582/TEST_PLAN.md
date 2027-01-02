# Test plan for Kubernaut Agent on Amazon Bedrock

TP-1582-v1.5 follows the [IEEE 829 hybrid template](../TEST_PLAN_TEMPLATE.md).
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
| A stale key changes the AWS identity | Explicit IAM or key choice and isolated sibling profiles. UT-003/004/010 and IT-001/002 |
| A tool result loses its call ID or thinking signature | Exercise the existing client adapters across two turns and check streamed completion. IT-002/003 and AWS smoke checks |
| A tool's declared contract differs from the schema checked after inference | Resolve all schemas before dispatch and compare both requests with the declaration. IT-012/013 |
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
| FedRAMP IA-5, Pod Identity | UT-011 and IT-014/015 require a direct node exchange with a projected token. Reject static keys and re-read the token on refresh. |
| FedRAMP IA-5, IRSA | IT-014/015 require a projected token and role ARN. Reject static keys and exchange the current token with regional STS on refresh. |
| SOC2 CC8.1 | DD-LLM-006 records the owner decision and migration. UT-003 and IT-014/015 bind the declared mode to its source at startup and reload. |

Existing reasoning audit and notification paths remain responsible for
BR-AI-086 AC6 and AC10. No event type, payload, persistence, retention or
approval control changes. SOC2 CC7.2 reconstruction remains with the
existing investigation audit tests.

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
| UT-KA-1582-006 | Reject malformed or multiple JSON values, fractional arguments for integer fields, mismatched finishes, duplicate IDs and unoffered tools | Yes |
| IT-KA-1582-005 | The actual agent executes both valid calls once and executes neither when the second is invalid | Yes |
| IT-KA-1582-006 | Reject incomplete Claude input before SDK normalization, content after a model finish, missing stops, mixed Chat choices, service errors and changed tool IDs | Yes |
| UT-KA-1582-007 | The Claude thinking budget allows room for the answer and honors an explicit cap | Yes |
| IT-KA-1582-007 | Resolved thinking and runtime temperature produce valid signed requests in both modes | Yes |
| UT-KA-1582-008 | All seven noncommercial partition families are excluded. Diagnostics identify the affected profile once. | Yes |
| UT-KA-1582-009 | A refusal stops before RCA extraction with a precise, non-retryable reason. An invalid tool stop still blocks dispatch. | Yes |
| IT-KA-1582-008 | Both Chat endpoints accept usage records with omitted or empty choices after a finish, subject to their transport rules. | Yes |
| IT-KA-1582-009 | Invalid streams and Claude validation exceptions do not retry. Throttling and model stream errors remain retryable, with sanitized errors. | Yes |
| IT-KA-1582-010 | Validate the 21,332 and 21,333 boundary on base profiles, siblings and reload. The previous client remains usable. | Yes |
| IT-KA-1582-011 | Resolve the selected file before construction. An unresolved reference cannot become an anonymous request. | Yes |
| UT-KA-1582-010 | IAM diagnostics name both key fields and never echo credentials. | Yes |
| UT-KA-1582-011 | Pod Identity bypasses proxies with both standard and wrapped HTTP defaults. The default transport stays unchanged. | Yes |
| IT-KA-1582-012 | A malformed or unresolved schema on an unused sibling stops all three routes before a request or callback. | Yes |
| IT-KA-1582-013 | Every constraint reaches Claude and both Chat endpoints. Replay preserves the schema and call ID. Invalid arguments cannot reach dispatch. | Yes |
| IT-KA-1582-014 | Missing injection or a competing source stops construction and reload before swap. A mounted AWS profile supplies no fallback. | Yes |
| IT-KA-1582-015 | Capture the exact projected token and role or agent address, rotate the file and verify renewed SigV4 credentials. | Yes |
| IT-KA-1582-016 | Run the investigation loop through a truncated answer and a successful retry. Test budgets at 16,384, 20,000 and 21,332, both transport limits and a conflicting explicit cap. | Yes |

Require 11/11 unit scenarios and 16/16 wiring points. A focused AWS journey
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
5. Compare the rejected variables in IT-014 with the [setup guide](../../services/kubernaut-agent/bedrock.md#claude-using-the-agents-aws-role).
   In IT-015, make proxy use fail for the node agent. Confirm the two
   tokens reach the agent directly and IRSA still uses regional HTTPS.
6. Check the EventStream dependency on the branch that imports Bedrock.
   The Go scan flagged v1.6.3 for [GO-2026-5764](https://pkg.go.dev/vuln/GO-2026-5764).
   Require v1.7.8 or later and a passing scan with the existing allowlist.

## 10. Environmental needs

Use the Go toolchain and Ginkgo/Gomega versions in `go.mod`. Offline
checks need no AWS access. The live check uses a temporary synthetic
weather conversation in us-east-1 with an injected workload identity or
a Bedrock key. Earlier live SigV4 checks used local credentials and
establish model behavior only. The two workload exchanges use synthetic
HTTP peers until a cluster is available.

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
go test ./internal/kubernautagent/config ./cmd/kubernautagent \
  ./pkg/kubernautagent/llm/anthropicfamily -race -count=1 -ginkgo.focus=1582
go test ./pkg/shared/types ./pkg/kubernautagent/llm/anthropicfamily ./pkg/kubernautagent/llm/openai
go build ./...
go test ./... -run='^$' -timeout=30s
golangci-lint run --timeout=5m
go list -m github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream
IGNORE_FILE=.govulncheck-ignore.yaml ./scripts/ci/govulncheck-gated.sh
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
| Chat trailers | Runtime and Mantle clients | Stream through the real shared reader, compare terminal usage | IT-KA-1582-008 |
| Retry decisions | Both KA adapters | Classify malformed events separately from transient provider failures | IT-KA-1582-009 |
| Budget boundary | Startup and reload | Reject unsupported profile budgets before publishing an updated client | IT-KA-1582-010 |
| API key handoff | Resolved profile to builder | Require a resolved key for Chat, leave IAM independent | IT-KA-1582-011 |
| Offered tools | KA client builder, regular and streaming calls | Resolve every declared input schema locally before invoking a model | IT-KA-1582-012 |
| Tool replay | Claude and Chat request builders and response checks | Preserve the full input schema for the proposal, the tool result and the next reply | IT-KA-1582-013 |
| Identity preflight | Startup and `llmRuntimeReloadCallback` | Validate the selected pair before publishing the client | IT-KA-1582-014 |
| Temporary credentials | `buildHostedClaudeClient` | `NewBedrock` selects one provider for the SigV4 signer | IT-KA-1582-015 |
| Truncation recovery | `RunInteractiveTurn` | Use the Claude reply allowance and transport limit when retrying manual thinking | IT-KA-1582-016 |

### Residual risk outside Bedrock

| Scenario | Deliberate scope | Residual risk |
| --- | --- | --- |
| UT-KA-1582-006 and IT-KA-1582-005/012/013 | Only KA Bedrock clients prevalidate schemas and gate the complete tool batch. Native Claude, Vertex, Gemini, OpenAI and compatible gateways keep existing dispatch behavior. | A malformed turn on an existing provider can still reach concurrent dispatch. Changing those contracts needs separate provider fixtures and compatibility review. |

### State and fixture review

| State | Writer or terminal behavior |
| --- | --- |
| Startup and empty phase map | The builder requires a resolved key for Chat or the selected workload injection for Claude. The base client remains available with zero phase registrations. |
| Phase and alignment profiles | The resolver checks each profile independently before construction. Each profile must support regular Claude calls because gates and RCA extraction can run without streaming. |
| Empty tool registry | The investigator still supplies the phase's result tool or both workflow result tools. A request with no offers accepts text and rejects any returned tool. |
| First and subsequent tool offers | Each adapter resolves the current tools before writing a request. It retains only this call's schema map for the reply. The next turn resolves its own list. Invalid declarations never start a stream or invoke a callback. |
| First and subsequent requests | Each stream owns its buffers. The model finish supplies the pending reply. Final usage updates token counts. Runtime needs the transport marker. Mantle can end after a usage record following the model finish. |
| Reload | The watcher skips unchanged runtime content. Base and phase clients refresh on a successful reload. A dedicated alignment key requires a restart. An invalid phase budget rejects the candidate and keeps the previous client. |
| Failure and shutdown | Malformed streams and refusals return no tool calls and no final callback. The existing client and stream owners still close resources. The schema map needs no goroutine, registry entry or shutdown hook. |

The regular and streamed requests use the production builder. Tests
check SigV4 scope, Chat bearer selection, the regional paths, tool IDs,
thinking settings, and `stream_options.include_usage`. Signed Claude
traces showed a final message stop after the stop reason. Runtime and
Mantle sent a finish followed by usage with empty choices. Only Runtime
then sent `[DONE]`. Omitted choices, failed HTTP requests, provider
errors and malformed frames are synthetic cases. IT-009 injects an
unknown Claude event during a tool call. The SDK handles ping and error
events separately. The guard treats an unrecognized event as permanent
and returns no tools or completion callback. In separate synthetic
HTTP 200 responses, an AWS exception frame carries its category in
`:exception-type`. A Claude error chunk carries it in `error.type`.
Both travel through the pinned SDK. Input validation stops after one
attempt, while throttling, overload and model stream errors can retry
before any output. Unknown exception codes and raw messages stay hidden.

The AWS tool replay used a single synthetic city argument, a local
`$ref` into `$defs`, `required`, both property count limits and
`additionalProperties: false`. Compare every outgoing declaration to
the original before forwarding it. The offline fixture also checks the
real Alertmanager `get_alerts` declaration on the first call and replay.
A third tool has no parameters. Both requests on each route must contain
an object input schema with empty properties for that tool.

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
The [maintainer review](https://github.com/jordigilh/kubernaut/pull/2968#pullrequestreview-6554024829)
added UT-008/009 and IT-008 through IT-011. Live Runtime and Mantle
traces contained empty choices on final usage. Omitted choices and
in-band errors are compatibility and failure fixtures. The compact
`data:` fixtures also exercise the [optional space in an SSE field](https://html.spec.whatwg.org/multipage/server-sent-events.html#event-stream-interpretation)
on Bedrock, including an error after pending tools.

The [follow-up review](https://github.com/jordigilh/kubernaut/pull/2968#pullrequestreview-6555272863)
adds UT-010 and IT-012/013. Exercise regular and streamed calls, a valid
first tool and an invalid sibling, and a second turn containing a tool
result. Check the actual request after SDK serialization. Verify that
a schema error prevents network access, callbacks and retries.

The December 30 review extends UT-006 and IT-006/009. A live numeric
tool call on both Chat endpoints carried choice zero in every frame
with a choice. Usage-only frames had no active choice. Claude started
with an empty input object and delivered the input through four deltas.
Compare the offer and the returned arguments. Retain initial input
when no deltas follow. Reject mixed sources, unindexed deltas, broken
blocks, mixed choices and invalid siblings before returning a tool or
signaling completion.
Confirm that a billing error stops after one request and that throttling,
timeouts and service failures retain the retry policy.

The December 30 identity revision allocates 15 minutes for failing
startup and reload cases, 20 for provider wiring and 15 for refactoring
and verification. Exercise each required variable separately and inject
every competing source in turn. Confirm neither shared files nor
environment keys can sign a request. Keep the previous client on a
failed reload. Roll back by restoring the previous non-Bedrock provider
and restarting the agent.
