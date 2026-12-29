## Enhancement Proposal: AI Workload Remediation

> **Draft — not yet opened as an issue.**
> Companion spike: [`docs/spikes/ai-workload-remediation/README.md`](../../spikes/ai-workload-remediation/README.md)
> (adversarially reviewed, rounds 1–2 applied; 5 de-risking sub-spikes scaffolded).

### Bottom line

**The ask**: approve this proposal as the fourth Kubernaut domain — same
pipeline, new signals and workflows. No control-plane rewrite. The decision
in front of you is scope approval for Phase 1 (a dry-run domain pack), not
authorization to build Phases 2–5.

- **What**: Kubernaut manages AI workloads themselves — LLM inference runtimes
  (vLLM), MCP tool servers, agent harnesses, disaggregated topologies.
- **How**: Wave 1 is a **domain pack on the existing alert-remediation
  pillar**. vLLM and DCGM already expose Prometheus metrics, so AI signals
  flow through the live gateway, Rego classification, and RemediationRequest
  creation with **zero ingestion platform change**.
- **Deferred**: pillar registration (Wave 2, via the multi-pillar contract),
  measured verification (Phase 3, via the #859 injection point), harness
  management (Phase 5, sized to v1.7).
- **Evidence**: every claim here traces to the companion spike, which survived
  two adversarial review rounds with all citations verified against the live
  repo and the external recipe catalog.

### Vision

Kubernetes teams running AI workloads have serving dashboards, GPU telemetry,
routers, and benchmark harnesses. None of them *decides* anything. When TTFT
degrades at 2 a.m., a human still correlates engine metrics, GPU state, and
deploy history before daring to touch a production model server.

Kubernaut adds the missing **reasoning layer**: detect the signal, investigate
with measured baselines instead of guessed thresholds, select the
minimum-effective fix, execute under governance, verify by measurement.

| Pillar | Signal source | LLM reasoning | Action |
|--------|--------------|---------------|--------|
| **Alert remediation** (live) | Prometheus, AlertManager, K8s events | Root cause analysis | Remediation workflows |
| **Cost optimization** (#555, proposed) | Koku, Kubecost, OpenCost, VPA | Contextual resource analysis | Optimization workflows |
| **Threat remediation** (#554, proposed) | RHACS, Falco, Trivy, OPA, audit logs | Contextual risk assessment | Security response workflows |
| **AI workload remediation** (this proposal) | vLLM/DCGM metrics, MCP gateway telemetry, harness sessions, benchmark evidence | Contextual reliability analysis | AI reliability workflows |

**Delivery framing** (from the companion spike): Wave 1 ships as a domain
pack. Pillar registration via the multi-pillar data contract is deferred to
Wave 2, when non-alert telemetry (harness sessions, MCP verdicts) forces the
pillar question. Trade-off accepted: with no pillar discriminator, AI and
non-AI remediations are indistinguishable in the audit/model layer until the
contract lands.

### The gap Kubernaut fills

| Layer | What exists today | What's missing |
|---|---|---|
| Serving engines | vLLM/DCGM expose rich metrics | Reasoning about what's *abnormal* in context |
| GPU operators + DCGM | Provision accelerators, report health | Deciding *when* migration is safe |
| llm-d / routers | Route and disaggregate prefill/decode | Diagnosing pool-imbalance *causes* |
| Benchmark harnesses (GuideLLM, AIPerf) | Measure envelopes under controlled load | Using measurements as live baselines |
| Recipe catalogs ([inference-playbooks](https://github.com/openshift-psap/inference-playbooks)) | Validated configs with evidence | Acting on drift from them, safely |

The missing piece is always the same: **the decision**. Triage, correlate,
assess blast radius, pick the proportional fix, verify. Today that's manual —
Kubernaut's reasoning layer replaces steps 1–4 and automates step 5.

### Where the LLM reasoning adds novel value

Each example is future behavior, grounded in verified current-state facts.
Dependencies are in the prerequisites table — nothing below assumes they
exist today.

#### 1. Contextual SLO-burn triage (vs. static thresholds)

**Takeaway: measured baselines beat guessed thresholds.**

Alert says "TTFT p95 above 5 s." The LLM instead reasons: "TTFT p95 is 8 s at
observed concurrency ~12. The measured baseline for this config (GLM-5.3,
TP8, GB200) at concurrency 12 is 7.8 s p95, per the recipe's committed
benchmark run — note the recipe itself is `contributed`/`needs-verification`
in the catalog, so any restore takes the human gate under this proposal's
trust ladder. Queue depth and KV cache are inside their envelopes; deploy
history shows `max_num_seqs` was lowered below the recipe's pinned value 20
minutes ago. Effective cause: config regression, not load. Recommended:
restore the pinned value — the flag's rationale documents why it was set
there."

#### 2. Cross-layer correlation (vs. siloed dashboards)

**Takeaway: four dashboards, one cause — the LLM finds it.**

Inference queue backlog rises 4 minutes after an agent session exceeds its
iteration budget and enters a retry loop hammering the MCP server. Each layer
sees a different symptom; only the correlation shows the real problem is a
runaway *client*, not inference capacity. Recommendation: interrupt the
session (preserve transcript), do NOT scale the pool.

#### 3. Disaggregated topology diagnosis (vs. single-deployment thinking)

**Takeaway: prefill/decode imbalance is a traffic-mix question, not a
scaling question.**

Prefill at 90%, decode at 40%: the LLM correlates the shift with long-context
agentic traffic, checks the validated pool ratio for that workload, and
rebalances pools instead of buying GPU capacity.

#### 4. Evidence-grounded configuration reasoning (vs. parameter guessing)

**Takeaway: drift from a pinned config is a better diagnosis than "add more
GPU memory."**

vLLM OOMKills. The recipe's pinned manifest sets `gpu_memory_utilization:
0.9` with FP8 KV cache (`--kv-cache-dtype fp8`) and `max_num_seqs: 16` — each
flag carries its documented rationale. The running deployment drifted to
default FP16 KV cache, roughly doubling per-sequence footprint. Effective
cause: config drift from the recipe's pinned configuration. Recommended:
restore the pinned values — gated by maturity label (this exemplar is
`contributed`, so human approval applies); drift *detection* itself is new
mechanism work (fingerprinting the rendered pinned manifest), scoped in
sub-spike P4-B.

#### 5. Runaway agent recognition (vs. budget-abort logs)

**Takeaway: distinguish a stuck client from an overloaded server.**

Three sessions hit budget exhaustion in 30 minutes; spend is 8× baseline; the
sessions' last tool calls repeat identically against a tool that changed
schema this morning. Assessment: agent stuck on a tool-contract mismatch,
burning GPU spend. Recommendation: interrupt the session, roll back the MCP
server to the schema the agent was authored against, notify the owner.

#### 6. Proportional response with blast-radius awareness

**Takeaway: never "restart everything" as a default.**

Three agent deployments sit behind the llm-d router. A degraded replica is
1 of 3: drain-and-restart it behind readiness gates; a full rollout restart
would break in-flight agent sessions mid-tool-call. Engine-version rollbacks
check the engine-version mapping + recipe evidence first.

#### 7. Verify by measurement (vs. alert-clearing alone)

**Takeaway: "alert cleared" is not "fixed."**

Post-remediation, a `verify-inference-slo` EA agent (Effectiveness injection
point, #859 — open proposal) runs a bounded GuideLLM probe (~300 s) and
compares TTFT/ITL percentiles against the matched-harness envelope at matched
concurrency. It catches the residual 15% degradation alert-clearing misses.
Constraints: harness-matching is mandatory, AIPerf-scale verification is
opt-in (runtime, GPU cost, alert re-fire risk), fallback to built-in
dimensions when unconfigured. Feasibility is being spiked (P3-A/P3-B).

### How it maps to Kubernaut's architecture

```
┌──────────────┐     ┌──────────────┐     ┌──────────────┐     ┌──────────────┐
│  AI runtime  │     │  LLM-driven  │     │   Workflow   │     │  Closed-loop │
│   Signal     │────▶│ Investigation│────▶│  Execution   │────▶│ Verification │
│ (vLLM/DCGM   │     │ (envelope    │     │ (restart,    │     │ (alert       │
│  metrics,    │     │  reasoning,  │     │  retune,     │     │  cleared +   │
│  MCP gateway │     │  cross-layer │     │  rebalance,  │     │  measured    │
│  telemetry,  │     │  correlation,│     │  roll back,  │     │  envelope    │
│  harness     │     │  drift vs    │     │  interrupt)  │     │  via EA      │
│  sessions)   │     │  recipe)     │     │              │     │  agent)      │
└──────────────┘     └──────────────┘     └──────────────┘     └──────────────┘
```

#### Signal ingestion

**Wave 1 (no platform change)** — existing Prometheus adapter:

| Source | Signal type | Example |
|--------|------------|---------|
| vLLM metrics | Serving degradation | `VLLMTTFTSLOBurn` (TTFT p95 outside measured envelope), `VLLMQueueBacklogHigh`, `VLLMKVCachePressure`, `VLLMRequestFailures` |
| DCGM exporter | GPU health | `GPUMemoryPressure`, thermal/throttling |
| Predictive variants | Capacity forecast | `predict_linear` on KV cache / queue trends (`PVRunwayShort` precedent) |

Prerequisite: severity labels mapped in Rego or an operator catch-all
(DD-SEVERITY-001 v1.3 — classification is fail-closed). Second prerequisite:
**alert rules must preserve a resource-identifying label** (e.g. `pod`,
`deployment`) **and, for namespaced resources, the correct `namespace` (or
`exported_namespace`) label** — both including through aggregation. Target
extraction is label-driven (BR-GATEWAY-184 priority order) and denylists
Prometheus scrape-metadata labels (`job`, `service`, `instance`, `endpoint`,
`container`, per #1045): a `namespace`/`job`/`service`-only alert resolves
to `Unknown/unknown` and RemediationRequest creation rejects the unknown
target; and an alert that preserves `deployment` but omits the namespace is
assigned `default` (`extractAlertResource`, `prometheus_adapter.go:471-479`),
which can misidentify the target. No adapter change is needed when the
prerequisite holds.

**Wave 2 (new adapters)** — MCP gateway telemetry (tool error/timeout
counters, schema-drift diffs, injection-verdict telemetry — new capability
reusing the shadow-agent verdict machinery), harness session events (budget
exhaustion, runaway detection, spend anomalies), token/cost telemetry via
OpenMeter (#1360, shared with Cost).

#### Investigation (Kubernaut Agent toolset)

Existing tools cover Wave 1 (`prometheus_query`, K8s toolset, catalog tools).
New AI-domain tools (Wave 2):

| Tool | Provides |
|------|----------|
| `get_inference_runtime` | Running model, engine config, health endpoints, replica topology |
| `get_mcp_server_state` | Tool list with schemas, call volume/error rates, recent verdicts |
| `get_agent_session_state` | Session status, iteration budget consumption, token spend |
| `get_inference_recipe` | Recipes matching model/hardware/platform from the deployed catalog copy (GitOps-vendored known-good for Wave 1; provenance-pinned mirror re-evaluated at the catalog-adapter spike) — flags with rationale, pinned manifest, measured KPI envelope |

Fleet note: remote-cluster access via the MCP Gateway with byte-identical
tool schema (ADR-068), so the same tools manage AI workloads fleet-wide.

#### Workflow catalog

| Workflow | Trigger | Action |
|----------|---------|--------|
| Inference replica scale-out | Queue backlog sustained (genuine capacity) | Scale Deployment / adjust HPA |
| Engine config tuning | KV cache pressure / TTFT degradation | Patch `max_num_seqs`, `gpu_memory_utilization`, scheduling policy — rationale-aware via recipe flags where available |
| Replica drain + restart | Degraded or OOM'd replica | Restart one replica at a time behind readiness gates |
| GPU node migration | GPU health degradation | Taint/affinity-driven reschedule |
| Model config rollback | Bad rollout | Git revert (GitOps-aware selection — `gitops-drift` precedent) |
| Restore to validated recipe | Drift from validated config | Restore pinned manifest; autonomy gated by maturity (validated/production eligible; contributed/day-zero → human gate) |
| Engine-version guard | Any engine upgrade/rollback | Precondition check against engine-version mapping + recipe evidence |
| PD pool rebalance | Prefill/decode imbalance | Scale pools toward validated ratio for observed traffic mix |
| Router restart / rollback | llmd-router error storm | Restart or roll back router under scoped ServiceAccount |
| Bounded benchmark verification | Post-remediation, where a matched-harness baseline exists (opt-in) | EA agent runs a bounded GuideLLM probe; structured verdict vs envelope; falls back to built-in dimensions when unconfigured; AIPerf-scale runs non-default |
| MCP server restart / tool quarantine | Tool error storm / injection verdict | Restart server; disable tool via config preserving evidence |
| Agent session interrupt | Runaway loop / budget exhaustion | Kill session, preserve transcript for forensics |
| Model-tier rerouting | Token spend anomaly | Switch routing tier / spend circuit breaker |

#### Verification

Built-in EffectivenessMonitor dimensions apply: health, alert resolution,
spec drift. The metric-comparison dimension needs bounded query-spec work
(its PromQL set is hardcoded today) — note that work adds **pre/post sample
comparison** (the scorer compares first/last window samples and takes no
baseline input), not verification against recipe baselines. Baseline-vs-
envelope matching and bounded benchmark verification are delivered as an EA
agent at the Effectiveness injection point (#859, open proposal) with
fallback to built-in dimensions — **not** as platform extensions to EM's
scorer.

### What makes this different from existing tools

| Capability | Existing tools | Kubernaut |
|-----------|---------------|-----------|
| Serving metrics | ✅ vLLM/DCGM dashboards | Uses their data as signal input |
| Benchmarks | ✅ GuideLLM/AIPerf harnesses | Uses their evidence as baselines; runs bounded probes as verification |
| Recipe catalogs | ✅ inference-playbooks | Uses validated configs as restore targets; inherits fail-closed maturity posture |
| GPU/node provisioning | ✅ GPU operators, autoscalers | Reasons about *when* migration is safe |
| Routing/disaggregation | ✅ llm-d, RHOAI | Reasons about pool-imbalance causes |
| Cross-layer correlation | ❌ Siloed dashboards | Connects engine ↔ GPU ↔ router ↔ tools ↔ agent clients |
| Envelope triage | ❌ Static thresholds | Measured baselines at matched concurrency, per platform/harness |
| Drift vs. validated config | ❌ No mechanism | Recipe-fingerprint detection (new mechanism, sub-spike P4-B) |
| Proportional response | ❌ Manual runbooks | LLM selects minimum-effective action per incident |
| Governed execution + measured verification | ❌ Manual | Registered workflows, approval gates, audit trail, EA-agent verdicts |

**Key differentiator**: existing tools answer **"what is the AI stack
doing?"**. Kubernaut answers **"is that abnormal against measured evidence,
which layer is responsible, and what is the safest proportional response?"**

### Prerequisites and dependencies

| Prerequisite | Status | Notes |
|-------------|--------|-------|
| Gateway signal ingestion (Prometheus) | v1.0 ✅ | Wave 1 needs zero ingestion change |
| Severity Rego mapping | v1.0 ✅ (config) | Fail-closed per DD-SEVERITY-001 v1.3; vLLM alerts need mapped labels or operator catch-all |
| Workflow execution (Jobs/Tekton/Ansible) | v1.0 ✅ | AI workflows use existing engines |
| EffectivenessMonitor built-in dimensions | v1.0 ✅ | Health/alert/spec-drift apply; metrics dimension needs bounded query-spec work (pre/post comparison only) |
| AI-domain investigation prompts | New (Phase 1 interim) | Prompt builder loads one embedded template (`builder.go:168-181`); selection mechanism is the open prompt-bundle proposal. Interim: generic RCA (catalog tools are workflow-discovery-phase only, `investigator.go:910-951`); AI guidance via a bounded template extension or the prompt-bundle proposal |
| Multi-pillar data contract | Recommendation (not yet implemented) | `pillar` discriminator proposed in the companion spike; Wave 2 dependency |
| Effectiveness injection point (EA agents) | Open proposal (#859) | Delivery vehicle for measured verification; Wave 1 falls back to built-in dimensions |
| v1.7 supervision primitives | Open proposals (#1536/#1535/#1681/#1516) | Wave 3 consumes AuthBridge tee, OpenShell sandbox, tool-call caps; sized to v1.7 |
| Custom agents (AgenticWorkflow CRD) | Open proposal (#1536, v1.7) | Harness management targets after this lands |
| inference-playbooks integration | External | GitOps-vendored known-good (Wave 1) or provenance-pinned mirror (catalog-adapter spike); catalog contracts actively churning |
| Approval-input extension (maturity/provenance) | New (required by Phase 2) | Today's OPA input (`buildRegoInputMap`) carries no such field; needed for maturity-gated autonomy |
| Automatic policy-deny outcome | Missing (shared with #554; required by Phase 2) | Must be designed, wired, tested before either domain assumes it |
| MCP gateway telemetry / harness session adapters | New (Wave 2) | Following DD-GATEWAY-010 adapter conventions |

### Scope and timeline

Phased trust-building, modeled on the Threat Remediation discovery path —
recommendation/dry-run before governed autonomy:

1. **Phase 1 — Dry-run domain pack (Wave 1)** — ~2 weeks: AI signal alert
   families, workflow catalog entries, using the existing toolset and the
   existing embedded investigation template. **Accepted limitation**: RCA
   runs with generic guidance — catalog tools are restricted to the
   workflow-discovery phase and RCA completes before discovery starts
   (`investigator.go:910-951`), so workflow-catalog metadata cannot guide
   the initial investigation. AI-domain RCA guidance is new work: a bounded
   embedded-template extension during Phase 1, or the open prompt-bundle
   proposal when it lands. Investigates and recommends; executes nothing
   without approval. Demo scenario: vLLM TTFT degradation from an
   inference-playbooks recipe. Zero ingestion platform change.
2. **Phase 2 — Governed autonomy** — ~2 weeks: approval-gated low-risk
   workflows (restart, rebalance); maturity-gated restore-to-recipe (via the
   approval-input extension); metrics query-spec work lands (pre/post TTFT/
   queue sample comparison — baseline-vs-envelope matching stays with the
   Phase 3 EA agent).
3. **Phase 3 — Measured verification** — ~1 week after #859: the
   `verify-inference-slo` EA agent, spiked first (P3-A/P3-B).
4. **Phase 4 — Wave 2 adapters and tools** — ~3 weeks: MCP gateway telemetry,
   harness session events, new KA tools; pillar registration re-evaluated
   against the multi-pillar contract.
5. **Phase 5 — Wave 3, sized to v1.7**: agent-harness management consuming
   AuthBridge/OpenShell primitives. Not scheduled until v1.7 lands.

If approved, this proposal decomposes into formal `BR-[CATEGORY]-[NUMBER]`
requirements with owners and mapped UT/IT/E2E scenarios, mirroring the
threat-remediation discovery→BR pattern (`TR-REQ-*` → `BR-SECURITY-554`).
Future implementation must map audit events to the project-standard control
areas before code is written (SOC 2 CC7.2/CC8.1; FedRAMP AU-2/AU-3/AU-9/AU-11,
AC-4/AC-6, SC-8, SI-10), mirroring `BR-SECURITY-554`'s control mapping.

### Key principle

Kubernaut does not replace serving engines, GPU operators, routers,
benchmark harnesses, recipe catalogs, or security detection. It provides the
**reasoning layer** between AI telemetry and governed action — then acts
safely, and verifies by measurement.

### Boundaries

- **Not threat-grade security.** Per `BR-SECURITY-554`'s boundary rule,
  agent-runtime supervision is a related expansion, not a prerequisite of
  either domain. Injection verdicts feed Threat (#554) for the security
  narrative; this domain owns availability. Neither domain depends on the
  other's adapters.
- **Fail-closed on evidence.** No qualifying evidence → human gate. A recipe
  whose evidence does not validate its serving image (the catalog marks these
  explicitly) is never auto-approved.
- **No self-remediation loops.** Nothing today prevents remediating
  Kubernaut's own control plane; remediations targeting Kubernaut's own
  components route unconditionally through the human approval gate until
  dependency-awareness exists.
- **Benchmark evidence ≠ live traffic.** Envelope-based comparison at matched
  concurrency, per platform and per harness; never static threshold transfer,
  never exact-match verification.

### Related

- #554 — Threat Remediation (sibling pillar; shared policy-deny gap, shared
  EA-agent verification vehicle, converging agent-workload surface)
- #555 — Cost Optimization (sibling pillar; shared GPU right-sizing signals
  via #1360)
- #859 — Effectiveness injection point (verification delivery vehicle)
- #1536, #1535, #1681, #1516 — v1.7 custom agents and supervision primitives
- #711, #818 — prompt bundles, pluggable verification strategies
- #739 — non-Kubernetes workflows (`targetSystem`)
- [Multi-pillar data-contract spike](../../spikes/multi-pillar-data-contract/README.md)
- [AI Workload Remediation spike](../../spikes/ai-workload-remediation/README.md)
  (evidence base; adversarially reviewed) and its de-risking sub-spikes
  ([P3-A](ai-workload-remediation/spike-p3a-envelope-verification/README.md),
  [P3-B](ai-workload-remediation/spike-p3b-ea-agent-contract/README.md),
  [P4-A](ai-workload-remediation/spike-p4a-mcp-gateway-telemetry/README.md),
  [P4-B](ai-workload-remediation/spike-p4b-recipe-fingerprint-pillar/README.md),
  [P5-A](ai-workload-remediation/spike-p5a-supervision-mapping/README.md))
  — scaffolded alongside this proposal; executed spike records graduate to
  `docs/spikes/ai-workload-remediation/`
- [openshift-psap/inference-playbooks](https://github.com/openshift-psap/inference-playbooks)
  (external evidence source; triaged in the companion spike)
