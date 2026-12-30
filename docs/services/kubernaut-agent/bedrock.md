# Amazon Bedrock for Kubernaut Agent

Set the provider, region and authentication method in the [agent's static
configuration](configuration-reference.md#41-aillm-static). Put the exact
model ID in the runtime file. The following combinations were verified
in `us-east-1`.

| Runtime model ID | Static `bedrockAuth` | API | Required inference permissions |
| --- | --- | --- | --- |
| `us.anthropic.claude-haiku-4-5-20251001-v1:0` | `iam` | Runtime InvokeModel | `bedrock:InvokeModel` and `bedrock:InvokeModelWithResponseStream` |
| `openai.gpt-oss-20b-1:0` | `apiKey` | Runtime Chat Completions | `bedrock:InvokeModel` and `bedrock:InvokeModelWithResponseStream` |
| `openai.gpt-oss-20b` | `apiKey` | Mantle Chat Completions | `bedrock-mantle:CreateInference` |

Confirm [regional availability](https://docs.aws.amazon.com/bedrock/latest/userguide/model-cards.html)
and account access before deployment. The US Claude profile can process
requests across its destination regions. Scope access to the inference
profile and its underlying models. The agent rejects unknown IDs and
keeps the configured region and model unchanged. This integration
accepts commercial AWS regions only. GovCloud has separate access
requirements. GovCloud and other AWS partitions remain unverified
and are excluded from this configuration.

## Claude using the agent's AWS role

Choose the role through the AWS SDK credential chain, for example by
associating it with the agent's service account. In the static YAML use

```yaml
ai:
  llm:
    provider: bedrock
    bedrockRegion: us-east-1
    bedrockAuth: iam
```

In the separate LLM runtime YAML use

```yaml
model: "us.anthropic.claude-haiku-4-5-20251001-v1:0"
```

Omit `apiKeyFile`. IAM also rejects a key supplied in memory. The
`apiKey` in that diagnostic names the resolved value, which cannot be
set directly in YAML. Remove `AWS_BEARER_TOKEN_BEDROCK` from the agent
environment because the Anthropic SDK gives it precedence over signed
requests. To enable reasoning, set `ai.llm.reasoning` to
`{enabled: true, budgetTokens: 1024}`. With `enabled: true` alone, the
default high effort requests 10,000 thinking tokens. An explicit budget
overrides the effort tier. Set a profile budget between 1,024 and 21,332
tokens. The agent rejects 21,333 and higher at startup and reload.
RCA extraction, gate checks, alignment and summaries can use regular
calls even when the investigator streams to an observer.

[Bedrock extended thinking](https://docs.aws.amazon.com/bedrock/latest/userguide/claude-messages-extended-thinking.html)
counts thinking and reply tokens together. By default the agent allows
up to 4,096 reply tokens in addition to the thinking budget, within the
21,333-token limit for regular calls. Only an explicit per-call streamed
override can use Haiku's larger 64,000-token total limit. An explicit
total cap must exceed the budget. The agent omits temperature
while thinking is active. With thinking off it retains a configured zero.

## GPT OSS using a Bedrock API key

Mount a Bedrock API key as a Secret file. In the static YAML use

```yaml
ai:
  llm:
    provider: bedrock
    bedrockRegion: us-east-1
    bedrockAuth: apiKey
```

In the separate LLM runtime YAML use

```yaml
model: "openai.gpt-oss-20b-1:0"
apiKeyFile: /etc/kubernaut-agent/credentials/bedrock-key
```

For Mantle select `openai.gpt-oss-20b` before starting the agent. Runtime
uses `/openai/v1/chat/completions` and Mantle uses `/v1/chat/completions`.
The agent reads the named file at startup and runtime configuration reload.
After rotating the key, reload the runtime configuration or restart the
agent. Missing and empty files fail validation.

## Configuration boundaries

- Omit `endpoint`, `azureApiVersion`, OAuth2 and authentication headers.
  The agent derives the regional HTTPS host and refuses redirects.
- Each phase or alignment profile must supply its own provider, model,
  region, authentication mode and any required key file. Changing model
  or provider requires a restart.
- This configuration applies to Kubernaut Agent. API Frontend credentials
  remain independent. The two GPT OSS routes use Chat Completions and
  do not implement Responses API reasoning.
- Give each tool an object input schema. The agent resolves local
  references before inference and forwards the full declaration on
  all three routes. If a schema fails, check the named tool's JSON,
  keyword types and local references. Remote references are disabled.
- A tool request needs an assistant reply, a complete stream when
  streaming is enabled, and a successful tool stop. The agent checks all
  calls against the offered tools and their schemas before starting any.
- A refusal or content filter ends the turn with a specific error.
  The agent does not repeat refused requests or malformed streams.
  Service diagnostics include safe error categories or an HTTP status.
- The [test plan](../../testing/1582/TEST_PLAN.md) describes the model
  and streaming checks. The supported IDs are explicit so a new model
  needs verification before it enters the routing table.
