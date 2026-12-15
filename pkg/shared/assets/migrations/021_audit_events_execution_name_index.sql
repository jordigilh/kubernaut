-- Migration 021: Partial expression index on event_data execution_name for
-- the name-keyed execution-history query (Issue #2842, DS-lane follow-up
-- from #2837/#2837-PR).
--
-- GET /api/v1/remediation-history/executions?executionId=<name> narrows
-- candidate correlations with the subquery
--   SELECT correlation_id FROM audit_events
--   WHERE event_type = ANY(<WFE family>) AND event_data->>'execution_name' = $n
-- (pkg/datastorage/reconstruction/execution_projection_query.go). The
-- existing GIN index (idx_audit_events_event_data_gin, jsonb_ops) serves
-- containment (@>), not ->> text equality, so without this index the
-- lookup is a sequential scan over the full 7-year AU-11 retained trail —
-- the AF console history detail read's hot path.
--
-- Partial expression index mirroring the 001_v1_schema.sql:452-453 /
-- 004_add_post_hash_index.sql pattern: only rows whose payload records an
-- execution_name (the six workflowexecution.* event types — the only
-- payloads the producer records it on) are indexed.
--
-- The table is date-partitioned; an index created on the partitioned
-- parent cascades to existing partitions and to partitions attached later
-- (pkg/datastorage/partition/ensure.go), so one statement covers the
-- monthly partitions the retention window rolls forward.
--
-- SOC2 CC8.1 / FedRAMP AU-9: index-only change, no semantic change to what
-- is captured or how audit records are reconstructed.

-- +goose Up
CREATE INDEX IF NOT EXISTS idx_audit_events_execution_name
  ON audit_events ((event_data->>'execution_name'), event_timestamp DESC)
  WHERE event_data->>'execution_name' IS NOT NULL;

-- Complementary partial index for the keyed subquery's arm 2 (#2842
-- CodeRabbit F3+N2): correlations whose WFE identity evidence could not
-- be named (execution_name NULL from a failed/absent decode, or the
-- empty-string legacy shape) stay in the candidate set so their skips and
-- unnamed rows are read and surfaced via window.identity_loss — a keyed
-- miss can never claim confirmed absence over unread identity evidence.
-- The predicate is LITERALLY IDENTICAL to the arm-2 query predicate (the
-- six name-bearing WFE event types as an IN list — NOT a bare
-- 'workflowexecution.%' prefix, which would also admit the healthy
-- authwebhook workflowexecution.block.cleared event type and its
-- correlations' events under the retrieval cap) so the planner's
-- partial-index implication check is trivial; the btree key is not
-- seekable through the IN list (no text_pattern_ops) — the intent is a
-- small-population partial scan (healthy producers always set the
-- schema-required execution_name on these types), not a seek.
-- INCLUDE (correlation_id) lets the arm's SELECT correlation_id run
-- index-only.
CREATE INDEX IF NOT EXISTS idx_audit_events_wfe_unnamed
  ON audit_events (event_type, event_timestamp DESC) INCLUDE (correlation_id)
  WHERE event_type IN ('workflowexecution.selection.completed', 'workflowexecution.execution.started', 'workflowexecution.workflow.started', 'workflowexecution.phase.transitioned', 'workflowexecution.workflow.completed', 'workflowexecution.workflow.failed')
    AND (event_data->>'execution_name' IS NULL OR event_data->>'execution_name' = '');

-- +goose Down
DROP INDEX IF EXISTS idx_audit_events_wfe_unnamed;
DROP INDEX IF EXISTS idx_audit_events_execution_name;
