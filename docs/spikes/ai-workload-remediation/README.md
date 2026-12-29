# Spike: AI Workload Remediation — Kubernaut as the React Platform for AI Infrastructure

**Status**: Draft (discovery spike; adversarial review rounds 1–2 applied, pending design review)
**Date**: 2026-12-29
**Owner**: Jordi Gil
**Related capabilities**: Threat Remediation (enhancement proposal), Cost Optimization (enhancement proposal), ServiceNow signal source, Hermes harness proposal, FinOps MVP, the [multi-pillar data-contract spike](../multi-pillar-data-contract/README.md), and an external evidence triage of [openshift-psap/inference-playbooks](https://github.com/openshift-psap/inference-playbooks). Issue anchors live in the findings and evidence sections below.

## Question

Can Kubernaut's existing signal → investigation → workflow selection → execution →
verification pipeline manage **AI workloads themselves** — LLM inference runtimes
(vLLM and OpenAI-compatible servers), MCP tool servers, and agent harnesses
(Hermes-style runtimes, custom agents) — as a first-class domain?
And what platform changes does that actually require?

This is an application of the "generic react platform" direction: Kubernaut consumes
signals beyond Prometheus alerts (#554, #555) and reacts with domain-appropriate
workflows. Here, AI workloads are **both the signal source and the remediation
target**.

## Conclusion

**YES — with a specific framing: AI workload management is a new *domain*, not a
new control plane.** Findings, in order of importance:

1. **Wave 1 needs zero new ingestion infrastructure.** vLLM exposes Prometheus
   metrics natively (`vllm:num_requests_waiting`,
   `vllm:time_to_first_token_seconds`, `vllm:kv_cache_usage_perc` — renamed from
   `gpu_cache_usage_perc` in vLLM 0.9; in the v1 engine only exposed with
   `show_hidden_metrics=True`), and GPU health comes from the DCGM exporter.
   SLO-burn and saturation alerts on those metrics flow through the existing
   Prometheus adapter, SignalProcessing classification, and RemediationRequest
   creation unchanged. The predictive-alert precedent (`PVRunwayShort`,
   `predict_linear` on PVC fill) maps directly to KV-cache and queue-depth
   forecasting. **One config-level caveat**: severity Rego keys on the severity
   label value, and per the fail-closed amendment (DD-SEVERITY-001 v1.3, #2467)
   an unmapped severity fails the Classifying phase — the firing vLLM alerts
   must carry a mapped severity label, or the operator must provide a Rego
   catch-all. Adapter target resolution is discovery-backed label→kind
   (`extractTargetResource`, `prometheus_adapter.go:743`), so a vLLM Deployment
   alert resolves without adapter changes.

2. **The multi-pillar data contract anticipates this — but is itself still a
   recommendation.** The [multi-pillar-data-contract
   spike](../multi-pillar-data-contract/README.md) proposes a `pillar`
   discriminator (`alert-remediation`, `threat-remediation`,
   `compliance-remediation`, `supply-chain-security`, `cost-optimization`) plus
   `targetType`, with an extensibility invariant: adding a pillar is additive at
   the pillar boundary. **No `pillar` field exists in code today** (zero matches
   in `api/` and `pkg/`); the source spike is marked "recommendation ready for
   design approval" and does not authorize CRD changes. A proposed
   `ai-workload-remediation` pillar value *would* fit that registry once
   approved — it is not a prerequisite for Wave 1 (see Alternatives). The
   `ProviderData` contract drift (`string` at `remediationrequest_types.go:408`
   vs documented `json.RawMessage`) does remain a prerequisite before any new
   pillar payload lands.

3. **The gap is domain depth, not platform mechanics.** What's missing is:
   an AI-reliability investigation prompt bundle, a handful of new KA tools
   (inference-runtime inspection, MCP server state, agent session state), an
   AI workflow catalog, and AI-aware effectiveness metrics. The control plane —
   gateway dedup, Rego severity, approval gates, Tekton/Ansible execution,
   EffectivenessMonitor, audit reconstruction — is reused as-is.

4. **Three of four EffectivenessMonitor dimensions apply unchanged.** Health
   (pods healthy), alert resolution (vLLM alerts cleared), and spec drift
   (inference config unchanged) apply as-is; only the metric names are
   domain-specific. The **metric-comparison dimension does not**: its scorer
   runs a hardcoded PromQL set (`cpu`, `memory`, `http_request_duration_p95_ms`,
   `http_error_rate`, `http_throughput_rps` plus cluster-scoped Node/PV queries —
   `assess_components.go:333-362`), so TTFT/queue-depth comparison requires new
   query-spec code. That is a bounded platform change, and the only one Wave 1
   strictly needs beyond config. Scope note: the query-spec work adds
   **pre/post comparison** (the scorer compares the first and last Prometheus
   samples of the window — `assess_components.go:516-539` — and takes no
   baseline input, `scorer.go:26-36`); verifying against a recipe's measured
   envelope is separate work, assigned to the EA agent (finding 9, sub-spikes
   P3-A/P3-B), not delivered by the query-spec change. The
   inference-playbooks triage (finding 8) supplies the baseline *data* that
   EA-agent comparison consumes.

5. **MCP management is native territory.** Kubernaut already operates MCP
   infrastructure end to end: the fleet K8s MCP Server behind the MCP Gateway
   (gateway-only topology per ADR-068, which supersedes ADR-067; spikes S1–S13),
   the Console over MCP/A2A, and the shadow-agent injection defense. Managing
   in-cluster MCP tool servers as *remediation targets* (restart, quarantine a
   tool, roll back a tool server) extends surface Kubernaut already owns.

6. **Two senses of "harness" must not be conflated.** #1740 proposes Hermes as
   the runtime for Kubernaut's *own* investigator. This spike is about
   harnesses as *managed workloads*: customer-authored agents running
   in-cluster. **Custom agents are proposal-stage today** — the
   `AgenticWorkflow` CRD direction (PROPOSAL-EXT-006, superseded toward the
   opaque-OCI design of #1536) sits in milestone v1.7 on the roadmap; no such
   CRD exists in `api/`. Both senses can coexist; they have opposite directions
   of dependency. Wave-3 scope for this pillar should be sized against the v1.7
   custom-agent milestone, not assumed.

7. **Dogfooding closes the loop.** Kubernaut's own stack (KA, AF, MCP gateway)
   is an AI workload. Its observed failure modes — LLM call retry gaps (#1612,
   fixed), context overflow on small-context models (#1615, open), hard
   tool-call aborts (#1613, open), provider quirks (#1604, open; #1749, fixed)
   — are exactly the signal classes this pillar would consume. Kubernaut
   managing its own AI control plane is both the best demo scenario and the
   sharpest test of the safety model (remediating a workload the remediator
   depends on).

8. **External evidence grounding: openshift-psap/inference-playbooks.** The
   [inference-playbooks](https://github.com/openshift-psap/inference-playbooks)
   catalog (recipes + benchmark evidence for LLM serving on OpenShift/K8s with
   GPUs) closes two of this spike's open gaps at once — baseline data for the
   EffectivenessMonitor metrics dimension, and pinned known-good configs for
   restore workflows (drift *detection* against them needs new mechanism work;
   see triage) — and adds use cases the original draft missed (disaggregated
   topologies, verify-by-measurement, maturity-aware autonomy). See the triage
   section below.

9. **Pipeline injection points change the delivery vehicle.** Kubernaut's
   roadmap introduces injection points where operators add their own agentic
   workflows to the remediation pipeline — investigation hooks
   (`pre-investigation`, `pre-workflow-selection`, PROPOSAL-EXT-003 §4.3,
   #711 prompt bundles) and, most relevant here, the Effectiveness Framework
   (EF): operator-authored **EA agents** that complement the existing
   EffectivenessAssessment contract with verification signals for their scope,
   provided by their own methods rather than the built-in AlertManager /
   Prometheus / spec-hash checks (#859 — open proposal, `phase: em-validation`
   PromptBundles / opaque OCI agents per #1536; also #818 "pluggable
   verification strategies per execution target"). For this domain that is
   the natural home for AI-specific verification: a `verify-inference-slo` EA
   agent can run a bounded GuideLLM probe, query TTFT/queue metrics with its
   own PromQL, or check MCP tool health — returning a structured
   pass/fail/degraded verdict that feeds EM scoring, with fallback to the
   built-in dimensions when no agent is configured. **This is
   proposal-stage architecture** (no `AgenticWorkflow` CRD or `em-validation`
   phase exists in code today), but it reshapes the spike: the AI domain's
   verification logic can ship as operator-authored EA agents instead of
   platform extensions to EM's hardcoded scorer — see Alternatives.

10. **v1.7 and Threat Remediation converge on this domain.** The v1.7
    milestone (ROADMAP.md:53-63) delivers the primitives this spike's Wave-3
    and the Threat Remediation pillar (#554) both depend on: opaque OCI
    custom agents with KA as supervised harness (#1536), AuthBridge
    interception of every outbound LLM/MCP call with an extensible
    shadow-evaluator tee (#1535, #1681), OpenShell sandbox isolation, and
    kube-mcp-server as the default standardized access layer (#1516). The
    threat-remediation corpus
    (`THREAT_REMEDIATION_PRODUCT_DISCOVERY.md`, `BR-SECURITY-554`) is
    explicit that **agent-runtime supervision is a related expansion, not a
    prerequisite** for its narrower K8s threat-response pilot — and its
    incident design case (the July 2026 OpenAI/Hugging Face agent intrusion:
    unauthorized agent egress, exposed credentials, K8s/node escalation,
    tool-call spoofing) **is an AI-workload security incident**. The two
    domains meet at the same surface: MCP tool quarantine, agent session
    interrupt, injection-verdict handling, and supervision of opaque agents.
    Practical consequences: (a) this domain's Wave-3 (harness management)
    consumes v1.7's supervision primitives rather than building its own;
    (b) threat-remediation's security-specific verification (TR-REQ-009:
    revoked credentials no longer authenticate, rescans confirm state) and
    this domain's verify-by-measurement share the same EF EA-agent delivery
    vehicle (#859); (c) both domains inherit the same current-state gap —
    **no wired automatic policy-deny outcome** (approval today is
    auto-approve or manual review), which both need for fail-closed
    postures; (d) threat remediation's phased path (recommendation-only
    pilot before governed containment) is the trust-building model this
    domain's proposal should follow.

## Alternatives considered

**A. New pillar via the multi-pillar contract (registered
`ai-workload-remediation`).**
Pros: clean discriminator for AI-specific prompts/catalogs/verification
projections; extensibility invariant keeps the footprint additive; future
Wave-2/3 telemetry (harness sessions, MCP verdicts) gets a first-class home.
Cons: depends on the multi-pillar contract landing first (design approval +
`ProviderData` drift fix); buys nothing for Wave 1, whose signals are ordinary
Prometheus alerts.

**B. Domain pack on the existing alert-remediation pillar (recommended for
Wave 1).**
Wave-1 signals are plain Prometheus alerts: `signalType` stays `alert`,
`signalSource` stays `prometheus`, and the AI domain lives in the
already-matching surfaces — workflow catalog categories/labels, Rego severity
mapping, EffectivenessMonitor alert-resolution.
**One surface is NOT already-matching**: investigation prompt selection.
The prompt builder loads a single embedded investigation template
(`builder.go:168-181`); there is no per-domain prompt selection mechanism
today, and the prompt-bundle proposal (#711) that would provide one is open.
Wave 1 interim: **RCA runs with generic guidance** — an accepted limitation.
Workflow-catalog metadata cannot substitute: catalog tools are restricted
to the workflow-discovery phase, and RCA completes before discovery starts
(`investigator.go:910-951`). AI-domain RCA guidance is new work: a bounded
embedded-template extension, or #711 prompt bundles when they land.
Pros: zero platform change to prove the domain end to end; no dependency on the
multi-pillar contract timeline; reversible.
Cons: no discriminator means AI and non-AI remediations are indistinguishable
in the audit/model layer until the contract lands; Wave-2 telemetry (harness
sessions, MCP injection verdicts) does not fit the alert shape and will force
the pillar question.

**C. Fold into the existing Cost and Threat pillars.**
GPU right-sizing is Cost (#555); injection response is Threat (#554).
Pros: no new pillar surface at all.
Cons: the reliability narrative (restart, roll back, restore tool service) is
neither cost nor threat; forcing it into either muddies both proposals' scope.
Rejected, but the *signal sharing* is real and acknowledged below.

**Decision**: Wave 1 ships as B (domain pack — deliberately, not by default).
Pillar registration (A) is deferred and re-evaluated when Wave-2 adapter work
starts, at which point it piggybacks on the multi-pillar contract if approved.
This is also the honest sequencing for the proposal issue: it can be opened
without blocking on the multi-pillar contract.

**Delivery vehicle: platform code vs operator-authored injection agents.**
Orthogonal to pillar placement is where the AI domain's logic lives. The
injection-point roadmap (finding 9) adds a fourth option:

**D. AI domain as operator-authored injection agents** — AI investigation
prompts as #711 prompt bundles / pre-investigation hook agents; AI verification
as `verify-inference-slo` EA agents at the EF injection point (#859); AI
signals via the operators' own agent-provided methods for their scope.
Pros: zero platform extension to EM's scorer or the prompt pipeline; each
operator adapts verification to their own serving stack; consistent with the
runtime-agnostic agent direction (#1536).
Cons: depends on the injection-point architecture landing (all
proposal-stage); no shared, reviewed AI catalog — every deployment reinvents
the domain; verification quality varies per operator; the platform's
fail-closed posture (no evidence → human gate) has no single enforcement point.
**Decision (hybrid)**: workflows, catalog entries, and signal adapters remain
platform-packaged (reviewed, auditable, shared); AI-specific *investigation
logic and verification* are delivered as injection agents where the operator's
own methods beat generic platform checks — the EA agent as the escape hatch
that keeps the platform generic, exactly the #859 pattern. Wave 1 can precede
the injection-point landing because its verification falls back to the built-in
dimensions; the AI EA agent slots in when #859 ships.

## Managed workload classes

| Class | Examples | Primary signals | Remediation targets |
|---|---|---|---|
| **LLM inference runtimes** | vLLM, Ollama, TGI, KServe | Queue backlog, KV cache pressure, TTFT/TPOT SLO burn, prefill/decode imbalance, request failures, GPU OOM, DCGM GPU health — all via Prometheus today | Deployment/replica scaling, engine config (`max_num_seqs`, `gpu_memory_utilization`), replica restart, GPU node migration, model-config rollback (GitOps-aware) |
| **MCP tool servers** | K8s MCP server, in-cluster tool providers, MCP gateways | Tool error rate, tool timeouts, schema drift (`tools/list` diff) — via Prometheus/gateway telemetry; injection-verdict telemetry is **new Wave-2 work** (today's shadow-agent verdicts cover KA's own investigation steps, not tool servers) | Server restart, tool quarantine/disable, tool-server rollback, gateway route change |
| **Agent harnesses** | Hermes-style sessions; custom agents (v1.7 #1536, opaque OCI); Kubernaut's own KA/AF | Iteration-budget exhaustion, runaway loops, token-spend anomalies, session failures, provider errors — **new Wave-2/3 adapters**, none exist today; v1.7's AuthBridge shadow-evaluator tee (#1681) and OpenShell sandbox provide the supervision primitives Wave-3 consumes rather than rebuilds | Session interrupt/kill, agent rollback, model-tier rerouting, spend circuit breaker; tool-call budget caps enforced at AuthBridge's interception point (#1536) |
| **Disaggregated / multi-node inference** | llm-d prefill/decode (NixlConnector `kv_producer`/`kv_consumer`), llmd-router, RHOAI `LLMInferenceService`, LeaderWorkerSet multi-node TP/EP | Prefill/decode pool imbalance, KV-transfer failures, router errors or blackholing, LWS member loss, NCCL/NIXL P2P issues — derivable from Prometheus + events **after per-stack monitoring enablement** (router ServiceMonitor requires layering `monitoring.values.yaml`, EPP metrics endpoint is authenticated by default, disaggregation-sidecar metrics are disabled by default — the same caveat class as DCGM) | Pool rebalance (scale prefill or decode pool), router restart, member reschedule, transfer-config rollback |

The disaggregated class comes out of the inference-playbooks triage: the
catalog's schemas and recipes document production topologies (prefill/decode
disaggregation, multi-node TP8 across LeaderWorkerSet members, RHOAI
`LLMInferenceService`, llmd-router) whose failure modes differ from
single-Deployment vLLM — the original draft covered only the latter.

## External evidence grounding: openshift-psap/inference-playbooks

**Triage of the catalog.** [inference-playbooks](https://github.com/openshift-psap/inference-playbooks)
is a reproducible-recipe + benchmark-evidence catalog for LLM serving on
OpenShift/K8s with GPU accelerators. Triaged assets and how Kubernaut could
consume each:

| Playbooks asset | Kubernaut surface | Use case |
|---|---|---|
| Recipe pinned manifests (`recipe.yaml`, v4 schema) + configuration fingerprints from v2 Forge receipts (`results/*/forge-import.json`, `configuration_sha256` computed over recipe *inputs* by `recipe_inputs.configuration_digest`) | Rollback workflows; **new** drift-detection mechanism (see caveats) | **Golden-config restore**: remediation can restore the recipe's pinned manifest instead of guessing. Drift *detection* against it is **new mechanism work**, not the existing spec-drift dimension — Kubernaut's spec hash (`CanonicalResourceFingerprint`) self-compares pre/post/current of the live resource and cannot consume the playbooks' repo-side digest. Two candidate mechanisms: render the pinned manifest and fingerprint it with Kubernaut's canonicalizer, or port `configuration_digest` to Go. Both must handle pinned-manifest realities (Services omitted per repo policy, parameter placeholders, two-member LeaderWorkerSet on GB200) |
| Benchmark `result.json` KPIs — TTFT/ITL/request-latency percentiles, throughput, per-concurrency sweeps | EffectivenessMonitor metric comparison; envelope-derived alert thresholds | **Evidence-grounded performance envelopes**: live TTFT p95 compared against a *measured* baseline at matched concurrency (e.g. GLM-5.3 TP8 on GB200: TTFT p95 7.8 s @ concurrency 12) instead of operator-guessed thresholds. Envelope discipline is mandatory: the catalog's contract states these are recorded measurements, never expected performance; live traffic concurrency is uncontrolled, so threshold transfer must be envelope-based at matched load, per platform and per harness — never static |
| Recipe flags with `why` rationale (`--max-num-seqs 16 …` "Matches the measured TP8 scheduler limit") | KA investigation prompts | **Explainable config tuning**: the agent reasons about why each flag holds its value before proposing changes — directly enriches the engine-config-tuning workflow |
| Maturity labels (`day-zero`, `contributed`, `validated`, `production`; `docs/recipe-maturity.md`) | Trust ladder / approval policy | **Maturity-aware autonomy — via a named input-contract extension**: today's approval Rego input (`{environment, severity, confidence, action_type, remediation_target.kind, warnings, failed_detections, confidence_threshold}`) carries no maturity or catalog-provenance field, so wiring maturity into autonomy means extending the AIAnalysis recommendation payload → OPA input contract. Also note `validated` certifies *benchmark-evidence provenance*, not restore-safety — the catalog itself disclaims deployability. Auto-approve applies only to `validated`/`production` targets; `contributed`/`day-zero` go to the human gate |
| `engine-versions/index.yaml` (RHAI release → vLLM default-runtime mapping; the file itself is *not* release-availability evidence) | Workflow precondition checks | **Version-compatibility guard**: upgrade/rollback remediations check the target version against the mapping **plus recipe evidence** — recipes themselves flag when the serving image is not validated by the attached evidence (e.g. the GB200/GLM-5.3 recipe's status notes its v0.34.0 image is not validated by its historical dev-image evidence) |
| PD/PP disaggregation components (`schema/examples/llmd-pd.components.yaml`, `llmd-optimized`, `lws-pd`) | Workload classes; investigation prompts | Covers the disaggregated class above: NixlConnector roles, router, LeaderWorkerSet |
| Benchmark job manifests (GuideLLM, AIPerf; `benchmarks/manifests/` — runnable `batch/v1` Jobs after parameterization: `REPLACE_ME` endpoint/model/tokenizer and a results PVC) | Workflow execution; **EA-agent verification (EF injection point, #859)** | **Verify-by-measurement (constrained)**: an operator-authored `verify-inference-slo` EA agent runs a bounded GuideLLM probe (~300 s) post-execution via its own methods and returns a structured pass/fail verdict that feeds EM scoring — the EF injection point is what makes this possible without extending EM's read-only deterministic scorer (fallback to built-in dimensions when no agent is configured). Harness-matching applies: the catalog's comparison contract never compares across harnesses, so a GuideLLM run is verified against GuideLLM baselines, not against AIPerf agentx envelopes. AIPerf profiles (~1 h per concurrency + warmup) and load-injection blast radius (synthetic streams can re-fire the very alerts the remediation cleared, and cost GPU-hours on 8×H200-class hardware) make it a non-default, opt-in verification |
| Generated `catalog.json` (machine-readable, build-provenance'd; generated by `tools/build-site.py`, never committed) | New KA tool | `get_inference_recipe`: agent queries validated configs for the running model/hardware/profile during investigation — from a provenance-pinned mirror built at a known source SHA (there is no published catalog API) |

**What this changes in the spike's assessment:**

1. The EffectivenessMonitor metrics gap (finding 4) now has a *data source*, not
   just a code gap: the measured sweeps per (model, hardware, config, harness,
   concurrency) are the baseline values the EA-agent comparison consumes —
   the query-spec work itself only adds pre/post sample comparison.
2. Remediation workflows gain an evidence-grounded "restore to validated
   configuration" action — stronger and more auditable than parameter tweaks,
   and a natural fit for the GitOps-aware revert precedent. Its drift-detection
   prerequisite is new mechanism work (first triage row), scoped into the
   catalog-adapter spike below.
3. The workload-class model must include disaggregated topologies, which the
   original draft missed.
4. Verification can graduate from "alert cleared" to "measured performance back
   inside a matched-harness envelope" — the strongest closed loop in the whole
   design, bounded by the runtime/blast-radius constraints above, and delivered
   through the EF injection point (#859) as an operator-authored EA agent
   rather than a platform extension to EM's scorer.

**Caveats**: benchmark evidence is synthetic-traffic at fixed concurrency;
live traffic shapes differ, so comparisons must be envelope-based (percentile
bands at matched concurrency), never exact-match. Validation labels are
per-platform and fail-closed in the catalog — Kubernaut must inherit that
posture: no qualifying evidence, no auto-approve. And the catalog's own
honesty must be quoted accurately: the exemplar GB200/GLM-5.3 recipe carries
`maturity: contributed`, `state: needs-verification`, a non-Forge
`local-aiperf` run whose qualification explicitly states it does not validate
the v0.34.0 release image, and no `configuration_sha256` receipt — under this
spike's own trust ladder it would take the human gate, not auto-approve.
Forge receipts exist for only a subset of recipes (glm-5.3-flash/h200,
glm-5.3/h200-dep8, deepseek-v4.1-flash, gemma-4, glm-5.2, kimi-k3 at triage
time), so the fingerprint-gated capabilities apply to that subset only.

## Signal ingestion

**Wave 1 (no platform change):** Prometheus alerts on vLLM + DCGM metrics via the
existing adapter. `signalSource` stays `prometheus`; `signalType` stays `alert`.
Domain routing lives in workflow-catalog matching and prompt selection, not a
pillar field (see Alternatives). Examples of alert families:
`VLLMQueueBacklogHigh`, `VLLMKVCachePressure`, `VLLMTTFTSLOBurn`
(`histogram_quantile` on `time_to_first_token_seconds`), `VLLMRequestFailures`,
`GPUMemoryPressure` (DCGM), and predictive variants
(`predict_linear` on cache/queue trends — `PVRunwayShort` precedent).
Prerequisite: severity labels mapped in Rego or an operator catch-all
(DD-SEVERITY-001 v1.3). Second prerequisite: **alert rules must preserve a
resource-identifying label** (e.g. `pod`, `deployment`) **and, for namespaced
resources, the correct `namespace` (or `exported_namespace`) label** — both
including through aggregation. Target extraction is label-driven
(`extractTargetResource`, BR-GATEWAY-184 priority order) and denylists
Prometheus scrape-metadata labels (`job`, `service`, `instance`, `endpoint`,
`container`, per #1045); an alert carrying only `namespace`/`job`/`service`
resolves to `Unknown/unknown` and RemediationRequest creation rejects the
unknown target; and a missing namespace on a namespaced kind is assigned
`default` (`extractAlertResource`, `prometheus_adapter.go:471-479`), which
can misidentify the target. With the prerequisite held, no adapter change
is needed.

**Wave 2 (new adapters, following DD-GATEWAY-010 naming):**
- MCP gateway telemetry adapter (tool error/timeout counters, schema-drift
  diffs; extended to carry shadow-agent-pattern injection verdicts for
  tool-server egress — new capability, reusing the existing verdict machinery)
- Harness session-event adapter (budget exhaustion, runaway detection, spend
  anomalies — per-harness; Hermes-style sessions first, custom agents after
  the v1.7 milestone)
- Token/cost telemetry via OpenMeter (#1360) — shared with the Cost pillar

## Investigation (KA toolset)

Existing tools already cover a large slice: `prometheus_query` (vLLM + DCGM
metrics), the K8s toolset (pods, logs, events, describe), catalog tools
(`list_workflows`, `get_workflow`). New AI-domain tools (wave 2):

- `get_inference_runtime` — running model, engine config, health endpoints,
  replica topology of a vLLM/KServe deployment
- `get_mcp_server_state` — tool list with schemas, call volume/error rates from
  gateway telemetry, recent injection verdicts (Wave-2 telemetry)
- `get_agent_session_state` — harness/custom-agent session status, iteration
  budget consumption, token spend, recent provider errors
- `get_inference_recipe` — query the inference-playbooks catalog (or a mirrored
  copy) for validated recipes matching the running model, hardware profile, and
  platform family; returns flags with rationale, pinned manifest source, and
  measured KPI envelope

Fleet note: per ADR-068 (supersedes ADR-067), remote-cluster tools route
through the MCP Gateway with byte-identical schema, so the same tools manage
AI workloads fleet-wide.

## Workflow catalog (candidate categories)

| Workflow | Trigger | Action |
|---|---|---|
| Inference replica scale-out | Queue backlog sustained | Scale Deployment / adjust HPA |
| Engine config tuning | KV cache pressure / TTFT degradation | Patch `max_num_seqs`, `gpu_memory_utilization`, scheduling policy |
| Replica drain + restart | Degraded or OOM'd replica | Restart one replica at a time behind readiness gates |
| GPU node migration | GPU health degradation | Taint/affinity-driven reschedule |
| Model config rollback | Bad model/config rollout | Git revert (GitOps-aware selection — `gitops-drift` scenario precedent) |
| Restore to validated recipe | Drift from a playbooks-validated config (detection = new mechanism, see triage) | Apply/restore the recipe's pinned manifest; autonomy gated by maturity via a named approval-input extension (validated/production → eligible for auto-approve; contributed/day-zero → human gate) |
| Engine-version guard precondition | Any engine upgrade/rollback | Check target version against `engine-versions` mapping + recipe evidence before executing |
| PD pool rebalance | Prefill/decode imbalance sustained | Scale prefill or decode pool to restore the validated ratio |
| Router restart / rollback | llmd-router error storm or blackholing | Restart or roll back router Deployment under scoped ServiceAccount |
| Bounded benchmark verification (opt-in) | After an inference remediation, where a matched-harness baseline exists | `verify-inference-slo` EA agent (EF injection point, #859) runs a bounded GuideLLM probe (~300 s) post-execution and returns a structured verdict against the matched-harness envelope; falls back to built-in EM dimensions when unconfigured. AIPerf-scale runs are non-default (runtime, GPU-hour cost, alert re-fire risk) |
| MCP server restart | Tool error storm | Restart Deployment under scoped ServiceAccount |
| MCP tool quarantine | Injection verdict / schema drift | Disable tool via config, preserve evidence for security team |
| Agent session interrupt | Runaway loop / budget exhaustion | Kill session, capture transcript for forensics |
| Model-tier rerouting | Token spend anomaly | Switch routing tier / apply spend circuit breaker |

## Cross-pillar overlaps (deliberate, not duplication)

- **Cost (#555, #1360):** GPU right-sizing is the dominant FinOps line item. The
  cost pillar's right-sizing workflows and this domain's scaling workflows share
  signals; AI reliability handles the *availability* response, cost handles the
  *efficiency* response, from the same telemetry.
- **Threat (#554):** the deepest overlap, sharpened by v1.7 (finding 10).
  Injection response feeds both; threat owns the security narrative (contain,
  preserve forensics — per `BR-SECURITY-554`'s boundaries, threat remediation
  is discovery-stage with a recommendation-only-first phased path); this
  domain owns the availability narrative (restart, roll back, restore tool
  service). The two meet concretely at AI-agent workloads: threat's design
  case is an AI-agent intrusion, and its security-specific verification
  (TR-REQ-009) shares this domain's EF EA-agent delivery vehicle. Boundary
  rule from the threat corpus that transfers here: agent-runtime supervision
  is a related expansion, not a prerequisite — this domain must not claim
  threat-grade security, and threat must not depend on this domain's
  telemetry adapters.
- **Alert remediation:** identical signal shape; only the domain knowledge in
  prompts and workflows differs.

## Risks

- **Self-referential feedback loops.** Kubernaut remediating AI workloads it
  itself depends on (its own LLM backend, its own MCP gateway) can create
  remediation loops or self-DoS. **Nothing today prevents remediating
  Kubernaut's own control plane** — no dependency or blast-radius mechanism
  exists in `pkg/` (grep-verified). The workable mitigation anchors on existing
  machinery: route control-plane-targeted remediations through the
  `RemediationApprovalRequest` human-approval gate unconditionally (trust
  ladder), and add dependency-awareness as explicit follow-up work rather than
  assuming it.
- **Telemetry heterogeneity.** vLLM metrics are solid; MCP server and harness
  telemetry vary per runtime. Expect one adapter per harness family; keep tools
  schema-driven via MCP rather than hard-coding.
- **Fast-moving GenAI stack.** vLLM config surface and metric names churn across
  releases (e.g. `gpu_cache_usage_perc` → `kv_cache_usage_perc`, hidden behind
  `show_hidden_metrics` in the v1 engine). Pin alert expressions and tool
  schemas to versions; prefer capability detection over assumption.
- **GPU metrics dependency.** DCGM exporter is an external dependency in the
  same sense Prometheus is — deploy-once infrastructure, but it must be present
  on GPU nodes for the alert families to work.
- **Effectiveness metric gap.** The hardcoded PromQL set in the metrics scorer
  means Wave-1 verification of TTFT/queue recovery silently degrades to the
  generic HTTP/CPU queries unless the query-spec work (finding 4) ships with
  the first AI workflows. The `verify-inference-slo` EA agent (finding 9)
  bypasses this — its own methods bring the queries — but the EF injection
  point it depends on is proposal-stage (#859), so Wave 1 must not assume it.
- **Injection-point dependency.** The EA-agent delivery vehicle depends on
  #859/#1536/#711 landing as designed. Until then the AI domain's verification
  is limited to the built-in dimensions (alert-resolution + generic metrics),
  which under-verifies TTFT/queue recovery. Wave 1 sequencing accepts this gap
  explicitly rather than blocking on the injection-point milestone; the EA
  agent's fallback contract (built-in checks + audit annotation when no agent
  is configured or the agent fails) is inherited from #859's design and must be
  verified as fail-safe, not fail-silent, when that proposal is implemented.
- **No wired policy-deny outcome (shared with Threat Remediation).** The
  threat-remediation discovery records that Kubernaut supports auto-approval
  or manual review today, but no automatic policy-deny path. Both this
  domain's fail-closed postures (no evidence → human gate; catalog
  unavailable → degrade) and threat's escalation requirements assume a
  deny-and-escalate outcome that must first be designed, wired, and tested —
  its absence must not be papered over in either proposal.
- **Benchmark evidence ≠ live traffic.** inference-playbooks baselines are
  synthetic-traffic measurements at fixed concurrency on specific hardware;
  live serving traffic differs in shape and mix. Envelope-based comparison
  (percentile bands at matched concurrency) is mandatory; exact-match
  verification would generate false remediations. Validation labels are
  per-platform and fail-closed in the catalog — Kubernaut must inherit that
  posture (no qualifying evidence → no auto-approve, human gate).
- **External catalog dependency.** The recipe/baseline integration makes
  inference-playbooks an operational dependency of remediation correctness —
  and its contracts are actively churning (schema v4, receipt v2, an in-progress
  authorship migration). Weighed postures, in increasing coupling:
  (a) **no external catalog** — operator-declared baselines and golden configs,
  loses evidence provenance and the measured envelopes; (b) **GitOps-native
  known-good** — vendor the pinned manifests of the recipes actually deployed
  into the deploying repo (the `gitops-drift` revert precedent already works
  this way), catalog used as a one-time import source rather than a live
  dependency; (c) **provenance-pinned mirror** — pin by commit SHA /
  build-provenance digest, rebuild `catalog.json` at a known source SHA, treat
  as read-only reference data. Recommended: (b) for Wave 1 and the demo
  scenario, re-evaluate (c) at the catalog-adapter spike. Degradation must be
  specified, not implied: catalog availability and maturity travel through the
  same approval-input extension as maturity (see triage row 4); when the
  catalog is unavailable, affected remediations route to the
  `RemediationApprovalRequest` human gate with an explicit reason/risk factor
  stating the evidence basis is missing — investigation is never blocked, only
  autonomy is.

## GO/NO-GO and next steps

**GO** for proposal drafting. Proposed sequence:

**De-risking sub-spikes** (scaffolded under
[`docs/requirements/enhancements/ai-workload-remediation/`](../../requirements/enhancements/ai-workload-remediation/) —
pending enhancement work, so they live with the proposal, not here; each
time-boxed with GO/NO-GO criteria. Executed spike records graduate to this
directory as they complete, following the repo convention that `docs/spikes/`
holds implemented spikes):
[spike-p3a-envelope-verification](../../requirements/enhancements/ai-workload-remediation/spike-p3a-envelope-verification/README.md)
(envelope comparison feasibility — the riskiest Phase-3 claim),
[spike-p3b-ea-agent-contract](../../requirements/enhancements/ai-workload-remediation/spike-p3b-ea-agent-contract/README.md)
(`verify-inference-slo` I/O contract against EM's real phase machine),
[spike-p4a-mcp-gateway-telemetry](../../requirements/enhancements/ai-workload-remediation/spike-p4a-mcp-gateway-telemetry/README.md)
(what the MCP Gateway actually exposes),
[spike-p4b-recipe-fingerprint-pillar](../../requirements/enhancements/ai-workload-remediation/spike-p4b-recipe-fingerprint-pillar/README.md)
(fingerprint mechanism decision + pillar-entry dry-run — the least-proven
technical claim),
[spike-p5a-supervision-mapping](../../requirements/enhancements/ai-workload-remediation/spike-p5a-supervision-mapping/README.md)
(which Wave-3 workflows are spikable pre-v1.7).

1. Open an enhancement proposal issue styled after #554/#555 — AI Workload
   Remediation as the next *domain* on the generic react platform, Wave 1 as
   an alert-remediation domain pack, pillar registration deferred to Wave 2
   (per Alternatives), and a phased trust-building path modeled on the
   threat-remediation corpus (recommendation/dry-run first, autonomy
   graduated per workload).
2. Wave 1 demo scenario in `kubernaut-demo-scenarios`: vLLM TTFT degradation
   deployed from an inference-playbooks recipe (pure Prometheus alerts —
   proves the **generic alert pipeline** handles AI runtime signals end to end
   with zero platform change; the *domain* pack adds the AI catalog on top,
   with AI prompts as new work per Alternatives B's interim note; the recipe
   supplies a realistic deployment and its measured
   baseline).
3. Metrics query-spec spike: extend the EffectivenessMonitor metrics scorer
   beyond the hardcoded PromQL set (the one bounded platform change Wave 1's
   verification needs) — adding pre/post TTFT/queue sample comparison;
   baseline-vs-envelope matching belongs to the EA agent (sub-spike P3-A),
   not this work.
4. Catalog-adapter spike: `get_inference_recipe` KA tool + recipe-fingerprint
   drift-detection mechanism (render-and-canonicalize, or port
   `configuration_digest`) + the approval-input extension for
   maturity/provenance — evaluating the GitOps-vendored posture (b) against the
   provenance-pinned mirror posture (c) from the Risks section.
5. EA-agent spike (dependent on #859): `verify-inference-slo` EA agent at the
   EF injection point — bounded GuideLLM probe, matched-harness envelope
   comparison, structured pass/fail/degraded verdict, fallback-to-defaults
   contract; the reference implementation of the AI domain's verification.
6. Wave 2 spike: MCP gateway telemetry adapter (schema-drift + injection-verdict
   signals) — re-evaluate pillar registration here, piggybacking on the
   multi-pillar contract if it has landed (after the `ProviderData` drift fix).

## Evidence reviewed

- Issues: #554, #555 (pillar proposals), #1338 (ServiceNow signal source),
  #1740 (Hermes as Kubernaut's own harness — contrasted in finding 6),
  #1360 (FinOps MVP), #1612 (closed/fixed), #1613, #1615, #1604 (open),
  #1614, #1749, #601 (closed/fixed), #1536 (v1.7 custom-agent direction,
  opaque-OCI AgenticWorkflow contract), #859 (EM externalized effectiveness
  validation — the EF injection point; open proposal), #711 (investigation
  prompt bundles; open), #818 (vision epic — pluggable verification
  strategies), #2467 (severity fail-closed amendment)
- `docs/spikes/multi-pillar-data-contract/README.md` (pillar discriminator as
  *recommendation*, lines 3, 167, 367; extensibility invariant; `ProviderData`
  drift, line 65)
- `pkg/gateway/types/types.go:35` (`NormalizedSignal`),
  `pkg/gateway/k8s_event_adapter_test.go:407-415` (source naming),
  `pkg/gateway/prometheus_adapter.go:743` (`extractTargetResource`)
- `api/signalprocessing/v1alpha1/signalprocessing_types.go:242-269`
  (`SignalClassification`, Rego severity),
  `api/remediation/v1alpha1/remediationrequest_types.go:408` (`ProviderData string`)
- `internal/controller/effectivenessmonitor/assess_components.go:333-362`
  (hardcoded metrics PromQL set)
- `config/severity-policy-example.rego` (severity keys on label value)
- ADR-015 (alert→signal naming), ADR-067 (superseded) / **ADR-068**
  (gateway-only fleet topology — current authority), ADR-EM-001
  (EffectivenessMonitor lifecycle), DD-GATEWAY-010 (adapter naming),
  DD-SEVERITY-001 (severity via Rego, v1.3 fail-closed amendment)
- `docs/services/crd-controllers/07-effectivenessmonitor/overview.md:26, 40-43`
  (the four deterministic dimensions)
- PROPOSAL-EXT-003, PROPOSAL-EXT-006 (both superseded — cited as historical
  context for the custom-agent direction only)
- `docs/roadmap/ROADMAP.md:53-63, 74-81` (v1.7 custom investigation agents —
  AuthBridge/OpenShell, kube-mcp-server by default; operational expansion:
  threat remediation #554, cost #555, non-K8s workflows #739)
- `docs/requirements/enhancements/THREAT_REMEDIATION_PRODUCT_DISCOVERY.md`
  (discovery artifact, 2026-09-14: TR-REQ-001..012, scope boundaries, phased
  product path, July 2026 agent-intrusion design case, policy-deny
  current-state observation)
- `docs/requirements/BR-SECURITY-554-threat-remediation.md` (proposed, not
  approved: product boundaries incl. "agent-runtime supervision is a related
  expansion, not a prerequisite"; control mapping)
- `docs/testing/554/AGENTIC_EVALUATION_SCOPE.md` (proposed evaluation scope;
  threat effectiveness signals undecided pending a future spike)
- v1.7 milestone (milestone/8, 11 open / 2 closed): #1536, #1535, #1681,
  #1516 plus operational items (AF HA #2606, KA turn-checkpoint recovery
  #2532, standalone RAR overrides #2572)
- PROPOSAL-EXT-003 §4.3 (injection-point mapping — `pre-investigation`,
  `pre-workflow-selection` hooks; historical context for the
  runtime-agnostic direction)
- `docs/spikes/multi-cluster-mcp-gateway/` (S1–S13: fleet MCP tool surface)
- kubernaut.ai (pipeline phases, fleet MCP architecture, trust ladder)
- openshift-psap/inference-playbooks (triaged 2026-12-29): `README.md`,
  `docs/catalog-contract.md`, `docs/recipe-maturity.md`,
  `engine-versions/index.yaml`, `schema/examples/llmd-pd.components.yaml`,
  `schema/examples/lws-pd.components.yaml`, sample recipe
  `models/glm-5.3/recipes/gb200-x8-tp8-mtp3-agentx-1m/` (`recipe.yaml` +
  benchmark `result.json` with per-concurrency TTFT/ITL sweeps + `run.yaml`
  with its non-Forge `local-aiperf` qualification),
  `benchmarks/manifests/guidellm-8k1k-job.yaml` (bounded `max_duration 300 s`),
  Forge-receipt-bearing recipes (glm-5.3-flash/h200, glm-5.3/h200-dep8,
  deepseek-v4.1-flash, gemma-4, glm-5.2, kimi-k3), llm-d observability
  documentation (router/EPP/sidecar metrics enablement defaults)
- Adversarial review round 1 (2026-12-29, subagent): ground-truth verification
  of all citations above; source of corrections to pillar status, EM metrics
  claim, `AgenticWorkflow` status, and metric names.
- Adversarial review round 2 (2026-12-29, subagent): verified all
  inference-playbooks claims against the live repository; source of
  corrections to fingerprint attribution, drift-detection mechanism,
  verify-by-measurement constraints, maturity/approval-input gap, and catalog
  dependency postures.
