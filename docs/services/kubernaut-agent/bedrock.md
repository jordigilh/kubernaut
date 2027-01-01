# Amazon Bedrock for Kubernaut Agent

Set the provider, region and authentication method in the [agent's static
configuration](configuration-reference.md#41-aillm-static). Put the exact
model ID in the runtime file. The listed models and APIs were verified
in `us-east-1`. Workload identity exchanges were tested with simulated
endpoints. Verify the injection on your cluster before enabling Claude.

| Runtime model ID | Static `bedrockAuth` | API | Required inference permissions |
| --- | --- | --- | --- |
| `us.anthropic.claude-haiku-4-5-20251001-v1:0` | `podIdentity` or `irsa` | Runtime InvokeModel | `bedrock:InvokeModel` and `bedrock:InvokeModelWithResponseStream` |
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

**Migration from the draft.** Replace `bedrockAuth: iam` in every
Claude profile and restart the agent. Choose one service-account
integration for the pod. Leave GPT OSS profiles on `apiKey`.

| Mode | Cluster | Required admission variables |
| --- | --- | --- |
| `podIdentity` | [EKS Pod Identity](https://docs.aws.amazon.com/eks/latest/userguide/pod-id-how-it-works.html) only | `AWS_CONTAINER_CREDENTIALS_FULL_URI` and `AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE` |
| `irsa` | [EKS IRSA](https://docs.aws.amazon.com/eks/latest/userguide/pod-configuration.html) or ROSA with the same injection | `AWS_ROLE_ARN` and `AWS_WEB_IDENTITY_TOKEN_FILE` |

For Pod Identity, associate the role with the service account and
install the EKS Pod Identity Agent. For IRSA, configure the role trust
policy for the service account and allow access to regional STS.
Check both injected variables on your ROSA version. Self-managed
OpenShift on AWS requires separate verification. Pod Identity outside
EKS and non-AWS clusters are unsupported. OIDC federation on other
platforms is pending verification.

For example, on EKS with Pod Identity use this static configuration.

```yaml
ai:
  llm:
    provider: bedrock
    bedrockRegion: us-east-1
    bedrockAuth: podIdentity
```

In the separate LLM runtime YAML use

```yaml
model: "us.anthropic.claude-haiku-4-5-20251001-v1:0"
```

Omit `apiKeyFile` and any resolved `apiKey`. The agent checks for both
variables and a mounted token file before building a client. A missing
injection names the required variable and stops startup. A failed
reload retains the previous client. The provider reads the projected
token on credential retrieval and picks up rotations automatically.

Pod Identity bypasses proxies because the node's link-local agent receives
the projected token over plain HTTP. IRSA sends the token to regional STS
over HTTPS and honors `HTTPS_PROXY` and `NO_PROXY`. With a standard
[CONNECT tunnel](https://www.rfc-editor.org/rfc/rfc9110.html#section-9.3.6),
TLS keeps the token encrypted through the proxy. If the proxy inspects TLS,
add the regional STS hostname to `NO_PROXY` to keep the exchange direct.
Neither credential exchange follows redirects.

Remove the other mode's variables and all ambient credential sources.
Both modes reject the following nonempty variables.

- Credentials and legacy aliases include `AWS_ACCESS_KEY_ID`,
  `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`, `AWS_ACCESS_KEY`,
  `AWS_SECRET_KEY` and `AWS_SECURITY_TOKEN`.
- Other role and container settings include `AWS_ROLE_SESSION_NAME`,
  `AWS_CONTAINER_AUTHORIZATION_TOKEN` and `AWS_CONTAINER_CREDENTIALS_RELATIVE_URI`.
- Profile and file settings include `AWS_PROFILE`, `AWS_DEFAULT_PROFILE`,
  `AWS_CONFIG_FILE` and `AWS_SHARED_CREDENTIALS_FILE`.
- Endpoint and trust overrides include `AWS_ENDPOINT_URL`, `AWS_ENDPOINT_URL_STS`,
  `AWS_ENDPOINT_URL_BEDROCK`, `AWS_ENDPOINT_URL_BEDROCK_RUNTIME` and `AWS_CA_BUNDLE`.

Both modes also reject `AWS_BEARER_TOKEN_BEDROCK` because the Anthropic
SDK prefers it to signed requests. Shared `~/.aws` files and node
credentials are ignored.

To enable reasoning, set `ai.llm.reasoning` to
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
If a text reply is truncated, the investigator retries once. For manual
thinking, the retry preserves the budget and allows up to twice the
previous answer space within the route limit. At the limit the retry
uses the same total. A second truncation ends the investigation loop.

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
Missing and empty key files fail validation. After the new key is mounted,
choose the rotation procedure for the profile.

- For the base and phase profiles, change the runtime YAML **contents**
  or restart the agent. For example, update a rotation comment in the
  runtime YAML. Touching the file or reapplying identical content leaves
  the hash unchanged, so the watcher skips the reload.
- For a dedicated `ai.alignmentCheck.llm` profile, restart the agent.
  Only startup builds that client. A shared alignment client follows the
  base profile.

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
