# DD-LLM-006: AWS Bedrock Provider Support via Dual-Client Routing

**Status**: Implemented in [#2968](https://github.com/jordigilh/kubernaut/pull/2968), pending merge
**Priority**: P3
**Owner**: KubernautAgent Team
**Scope**: `cmd/kubernautagent/llm_builder.go`, `pkg/kubernautagent/llm/anthropicfamily`, `pkg/kubernautagent/llm/openai`
**Related**: [BR-AI-086](../../requirements/BR-AI-086-llm-reasoning-token-support.md), [DD-LLM-004](./DD-LLM-004-langchaingo-removal-generalized-clients.md), [DD-LLM-005](./DD-LLM-005-model-aware-reasoning-support.md), Issue #1582

---

## Context & Problem

The removal of the `langchaingo` backend left KA without a working
Bedrock provider. The July 2026 documentation spike proposed three
routes through the existing Claude and Chat clients. Live checks on
2026-12-29 narrowed that proposal to the exact IDs in the
[agent configuration guide](../../services/kubernaut-agent/bedrock.md).
Family names alone do not establish support for an API.

| Route | Model verified in us-east-1 | Authentication |
| --- | --- | --- |
| Runtime InvokeModel | `us.anthropic.claude-haiku-4-5-20251001-v1:0` | SigV4 via `podIdentity` or `irsa` |
| Runtime `/openai/v1/chat/completions` | `openai.gpt-oss-20b-1:0` | Bedrock API key |
| Mantle `/v1/chat/completions` | `openai.gpt-oss-20b` | Bedrock API key |

## Alternatives Considered

### Alternative A — Single new `pkg/kubernautagent/llm/bedrock` client wrapping the AWS SDK directly (rejected)

- **Pros**: One package, one mental model for "Bedrock".
- **Cons**: Duplicates protocol logic (message conversion, tool-call handling, reasoning mapping) that DD-LLM-004's two clients already implement; a Claude-on-Bedrock request is byte-for-byte the same Anthropic Messages API shape `anthropicfamily` already builds, just routed to a different endpoint/auth — reimplementing it in a third client directly contradicts CHECKPOINT B.

### Alternative B — Select an existing client by exact model ID

KA resolves one model, region and authentication mode for each profile.
`anthropicfamily.NewBedrock` delegates signing, InvokeModel request shaping
and EventStream translation to the Anthropic SDK. The two Chat routes
reuse the OpenAI-compatible client with regional URLs derived from the
configured model and region.

This approach preserves the existing message, tool and reasoning mappings.
It requires live verification before adding each model ID. The routing
table is shared by validation and construction so that an unsupported
combination fails before model dispatch.

### Decision

**Alternative B**, per explicit user direction ("can we support openapi as well? I don't want to have regressions with the current configuration") — this also directly satisfies the compatibility-floor principle in DD-LLM-005 for Bedrock's non-Claude models, since they route through the same fail-closed OpenAI-compatible client.

### Workload identity for signed Claude calls

The [owner decision](https://github.com/jordigilh/kubernaut/pull/2968#discussion_r5100760004)
removes the draft's `bedrockAuth: iam`. Migrate every Claude profile to
one of the following sources. The profile declares the source and
`bedrockRegion`. The platform supplies the role and projected token.
GPT OSS keeps its existing `apiKey` mode.

| Mode | Platform | Required injection | Provider |
| --- | --- | --- | --- |
| `podIdentity` | EKS only | `AWS_CONTAINER_CREDENTIALS_FULL_URI` and `AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE` | EKS Pod Identity Agent at its link-local address |
| `irsa` | EKS or ROSA with the same STS injection | `AWS_ROLE_ARN` and `AWS_WEB_IDENTITY_TOKEN_FILE` | Regional STS AssumeRoleWithWebIdentity |

Construction checks that the pair and token file exist and rejects
mixed sources, inline secrets and transport overrides. A missing
injection stops startup or rejects the candidate reload before swap.
The selected provider reads the token at retrieval and refreshes
temporary credentials without a client rebuild. A mounted `~/.aws`
directory cannot supply credentials. Static AWS keys, including a
Secret containing them, and fallback to node credentials are excluded.

Verify the service-account injection on the deployed ROSA version.
Self-managed OpenShift on AWS uses the Cloud Credential Operator and
needs separate verification. ARO, on-premises and other non-AWS clusters
are unsupported. OIDC federation through the web identity provider is
designed pending verification for those deployments. See the
[migration and failure guide](../../services/kubernaut-agent/bedrock.md#claude-using-the-agents-aws-role).

### Scope of tool validation

The Bedrock adapters call `ResolveBedrockTools` before sending a request.
They resolve each declared object schema locally, including definitions
referenced with `$ref`. A malformed schema or an unresolved reference
stops the request with a tool name and a safe diagnostic. No network
loader is configured. The Claude SDK forwards the declaration as raw
`input_schema` and Chat retains the original `function.parameters`.
For a tool without parameters both adapters send an object schema with
empty properties. This keeps the required Claude field on the wire.
`CheckToolTurn` checks the full reply against those same resolved schemas.
The schemas belong to one request, so phase changes and reloads cannot
reuse a stale tool definition.

The concurrent dispatcher is shared with native Anthropic, Vertex, Gemini,
OpenAI and compatible gateways. Applying Bedrock's checks there would
change how those existing integrations handle provider-specific stops,
schemas and partial calls. A malformed turn from another provider can
still reach dispatch. Extending the check requires a separate review of
each provider's contract and fixtures.

A Bedrock refusal or guardrail intervention stops the turn with a
specific non-retryable error. We rejected the alternative of returning
an empty success because RCA extraction would then attempt a correction.
The earlier implementation classified a refusal as a malformed reply.
A successful HTTP connection can still carry an AWS
[`validationException`](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ResponseStream.html)
or a Claude input error. The SDK supplies the error type separately from
the raw body. These failures and malformed events stop the request.
Before observer output, throttling and model stream failures retain the
existing retry policy. Diagnostics expose only recognized codes or the
HTTP status.

## Verification for #1582

The [test plan](../../testing/1582/TEST_PLAN.md) covers configuration,
identity isolation, reloads and stream completion. Synthetic calls in
us-east-1 exercised regular and streamed tool proposals followed by
matching tool results on all three routes. We compared the serialized
schema on all four requests per route, including `$defs`, `$ref`,
`required`, both property count limits and `additionalProperties: false`.
Claude accepted replay of its signed thinking block. The final message
stop arrived separately from the model stop reason in the preceding
event.
Runtime Chat returned `[DONE]` after the usage record. Mantle Chat
ended after the usage record, so accepting that ending requires a model
finish followed by a usage-only frame on that specific route.
Both services sent `choices: []` on the final usage frame in the live
checks. The reader also accepts an omitted choices field on that frame.

The regional foundation model list did not contain Claude v2, Llama 2
13B Chat or Jurassic 2 at verification time. No legacy mapping is assumed.
The shared client implements Chat Completions. Native Responses support
remains outside BR-AI-086.

## Consequences

The operator chooses a workload identity for Claude or an explicit API key file for GPT
OSS. Unsupported IDs fail closed. Adding a model requires checking its
exact ID, source regions, endpoint, authentication, tool continuation and
stream termination. This verification covers the three listed IDs only.

---

**Document Control**:
- **Created**: 2026-07-06
- **Version**: 1.4
- **Updated**: 2026-12-30
- **Status**: Implemented in #2968, pending merge
