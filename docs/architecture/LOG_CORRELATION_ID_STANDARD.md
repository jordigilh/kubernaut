# Log Correlation ID Standard - Kubernaut V1

**Version**: 1.2
**Last Updated**: December 20, 2026
**Status**: Authoritative standard
**Scope**: Kubernaut service logs

## Overview

An operator investigating a remediation should be able to start with the
RemediationRequest (RR) name and find the work each service did for it.
Several HTTP requests and several controller reconciles may contribute to
a single remediation. Each has its own local identifiers.

[DD-METRICS-002](decisions/DD-METRICS-002-jsonl-sql-log-search.md) defines
the schema. [The service matrix](../testing/2820/TEST_PLAN.md#44-scenario-matrix-on-behalf-of-an-rr-per-service)
defines the boundaries. Issue #2820 rolls out correlation in stages. PR 3a
covers RemediationOrchestrator, SignalProcessing, AIAnalysis and authwebhook.
The remaining services follow in 3b and 3c. A partial rollout can return an
incomplete timeline.

## Correlation ID Format

| Field | Value | When to include it |
|---|---|---|
| `correlation_id` | Exact RR `metadata.name` | Application work for an identified RR, including work after cancellation |
| `request_id` | The service's HTTP request ID | When available, including before the RR exists and on `security_event` records |
| `requestID` | Admission request UID from controller-runtime v0.25.3 [DefaultLogConstructor](https://github.com/kubernetes-sigs/controller-runtime/blob/v0.25.3/pkg/webhook/admission/webhook.go#L208-L218) | Webhook request logger only. Join RR work across services on `correlation_id`. |
| `reconcileID` | The framework's reconcile identifier | Preserve it when deriving a logger from controller-runtime |

Omit unavailable fields. Never mint an RR identifier, use an empty string
or substitute a child name, UID, signal fingerprint, HTTP header or reconcile ID.
Background work such as cache sync, configuration reload, readiness and audit
flush has no single parent RR. The same applies to framework records outside
the application reconcile and to a failed child fetch with no known parent.

**Audit exception.** A line reporting a specific audit event echoes that
event's audit identifier verbatim. Examples include standalone notifications
and configuration changes. A log query can therefore match a non-remediation
event. Use the event category and resource identity to interpret such rows.
For example, an AgentSession audit write failure carries the admission UID as
`correlation_id` for both admitted and denied events.
Audit reconstruction continues to use the audit channel.

## HTTP Header Propagation

Preserve each service's existing HTTP request ID handling. Gateway can log a
request before it knows the RR. After RR creation or a deduplication hit, the
two identifiers can coexist. An incoming request ID alone cannot establish
the RR identity. This standard does not introduce a new HTTP header.

## CRD-Based Propagation

| Work | Source of the parent name |
|---|---|
| RR reconciliation | `req.Name`, even when the lookup fails |
| RemediationApprovalRequest | `spec.remediationRequestRef.name` on the approval |
| SignalProcessing, AIAnalysis and WorkflowExecution | `spec.remediationRequestRef.name` after fetch |
| NotificationRequest | The optional RR reference when present. Standalone notifications have no parent. |
| EffectivenessAssessment | `spec.correlationID`, including watchdog work |
| Admission | The RR's name or the admitted object's RR reference. For notification DELETE read the old object. |

The reconstruction label is `kubernaut.ai/correlation-id`
([builder](../../pkg/datastorage/reconstruction/builder.go)). Controllers
should read the explicit references above. They do not require a separate
label lookup or a label on every object.

## Logging Standards

### Standard Log Format

A representative application line, shown as a single JSON record, is

```json
{"timestamp":"2026-12-20T09:30:45.123000000Z","level":"info","service":"remediationorchestrator","message":"Initializing new RemediationRequest","schema_version":"1","correlation_id":"rr-example"}
```

See the [logging standard](LOGGING_STANDARD.md#line-schema-dd-metrics-002)
for the mandatory fields. A logger can also carry controller, namespace,
object and component metadata. Give target and child fields distinct names
so that each JSON key appears only once.

## Implementation Patterns

Use `kubelog` for `github.com/jordigilh/kubernaut/pkg/log` and `log` for
`sigs.k8s.io/controller-runtime/pkg/log`. Derive the logger once when the RR
becomes known and pass the derived context to downstream calls.

```go
// After successfully fetching the child
ctx = kubelog.WithCorrelationID(ctx, analysis.Spec.RemediationRequestRef.Name)
logger := log.FromContext(ctx)
logger.Info("Reconciling AIAnalysis")
```

For request work, use `kubelog.WithRequestID(ctx, requestID)` once at ingress
when the logger does not already carry the field. Both helpers preserve the
parent context and ignore empty inputs. The first non-empty ID of each kind
wins on that context branch. Derive separate branches from the original
context for different IDs. The helpers cannot detect fields added directly
with `WithValues`.

Use `kubelog.FromContextOr(ctx, componentLogger)` for a component also called
without a context logger. Never store an enriched logger back on a shared
controller, handler or client. A later reconcile may belong to another RR.

## Service-Specific Patterns

- In 3a, use the parent name during approval and cancellation, including
  error handling. Catalog admission and startup work have no RR.
- In 3b, keep notification delivery and effectiveness checks associated with
  their parent. Resolve apifrontend sessions before attaching the field.
- In 3c, use the resolved RR for Gateway and the investigation identity for
  Kubernaut Agent. DataStorage distinguishes reads from audit writes. A batch
  can contain events from several RRs.

## Troubleshooting and Debugging

AgentSession admission adds the RR name only after the lookup succeeds.
A creator with RBAC permission can reference an existing RR. The lookup
confirms existence in the namespace and does not prove ownership.

For JSONL already collected from participating services, query by exact value.
For example, with `jq` and a directory of application logs, run

```bash
jq -sc --arg rr 'rr-example' '
  map(select(.correlation_id == $rr)) | sort_by(.timestamp)[] |
  {timestamp, service, level, message, request_id}
' ./*.jsonl
```

For Loki with a `namespace` stream label, a query for one remediation is

```logql
{namespace="kubernaut-system"} | json | correlation_id="rr-example"
```

If a service appears to be missing, first search its raw output by the RR
or child name independently of `correlation_id`. Check the rollout wave,
whether the reference was available, the active log level and the context
passed to helpers. A query filtered by correlation alone cannot reveal an
omitted field.

## References

- [Logging standard](LOGGING_STANDARD.md)
- [DD-METRICS-002](decisions/DD-METRICS-002-jsonl-sql-log-search.md)
- [#2820 test plan](../testing/2820/TEST_PLAN.md)

| Version | Date | Changes |
|---|---|---|
| 1.2 | 2026-12-20 | Use the RR name, distinguish HTTP request IDs and document missing values and audit echoes. |
| 1.1 | 2026-12-15 | Standardize message, timestamp, service and schema version. |
| 1.0 | 2025-10-06 | Initial standard. |
