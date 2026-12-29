# DD-LLM-006: AWS Bedrock Provider Support via Dual-Client Routing

**Status**: 📋 Proposed (2026-07-06)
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
| Runtime InvokeModel | `us.anthropic.claude-haiku-4-5-20251001-v1:0` | AWS credential chain, SigV4 |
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

## Verification for #1582

The [test plan](../../testing/1582/TEST_PLAN.md) covers configuration,
identity isolation, reloads and stream completion. Synthetic calls in
us-east-1 exercised regular and streamed tool proposals followed by
matching tool results on all three routes. Claude accepted replay of its
signed thinking block. The final message stop arrived separately from
the model stop reason in the preceding event.
Runtime Chat returned `[DONE]` after the usage record. Mantle Chat
ended after the usage record, so accepting that ending requires a model
finish followed by a usage-only frame on that specific route.

The regional foundation model list did not contain Claude v2, Llama 2
13B Chat or Jurassic 2 at verification time. No legacy mapping is assumed.
The shared client implements Chat Completions. Native Responses support
remains outside BR-AI-086.

## Consequences

The operator chooses IAM for Claude or an explicit API key file for GPT
OSS. Unsupported IDs fail closed. Adding a model requires checking its
exact ID, source regions, endpoint, authentication, tool continuation and
stream termination. This verification covers the three listed IDs only.

---

**Document Control**:
- **Created**: 2026-07-06
- **Version**: 1.1
- **Updated**: 2026-12-29
- **Status**: Proposed — three routes verified in us-east-1
