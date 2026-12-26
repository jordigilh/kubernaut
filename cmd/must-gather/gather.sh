#!/bin/bash
# Copyright 2025 Jordi Gil
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Kubernaut Must-Gather - Main Collection Script
# BR-PLATFORM-001: Enterprise diagnostic collection
# Usage: /usr/bin/gather [--since=24h] [--dest-dir=/must-gather] [--no-sanitize]

set -euo pipefail

# Script directory
SCRIPT_DIR="/usr/share/must-gather"
COLLECTORS_DIR="${SCRIPT_DIR}/collectors"
SANITIZERS_DIR="${SCRIPT_DIR}/sanitizers"
UTILS_DIR="${SCRIPT_DIR}/utils"

# Default configuration
SINCE_DURATION="24h"
DEST_DIR="/must-gather"
SANITIZE_ENABLED="true"
MAX_SIZE_MB=500
# Issue #2037: single-release-namespace deployment model (all chart-managed
# services, including notification-controller, render into
# {{ .Release.Namespace }} -- the old separate kubernaut-notifications
# namespace is obsolete). kubernaut-workflows remains distinct: it's where
# Tekton PipelineRuns execute (DD-WE-002), not a service-pod namespace.
RELEASE_NAMESPACE="kubernaut-system"
WORKFLOW_NAMESPACE="kubernaut-workflows"
# Issue #2037: the kubernaut-operator (a separate OLM-style component,
# quay.io/kubernaut-ai/kubernaut-operator, distinct from this Helm chart)
# deploys its own controller-manager into this namespace when installed.
# Unlike RELEASE_NAMESPACE/WORKFLOW_NAMESPACE, this is OPTIONAL -- most
# installs are Helm-chart-only and never have it -- so logs.sh collects from
# it only if it actually exists on the cluster (mirrors crds.sh's dynamic,
# self-healing discovery pattern rather than assuming presence).
OPERATOR_NAMESPACE="kubernaut-operator-system"
# Issue #2036: repeatable --extra-namespace flag for mesh/gateway infra
# namespaces (Kuadrant's mcp-system/gateway-system/istio-system, Envoy AI
# Gateway's envoy-gateway-system/envoy-ai-gateway-system) that
# DeployFleetCoreInfra creates outside RELEASE_NAMESPACE/WORKFLOW_NAMESPACE/
# OPERATOR_NAMESPACE. Stored as a scalar CSV string, not a bash array: this
# variable is exported and consumed by logs.sh in a SEPARATE `bash logs.sh`
# subprocess, and bash arrays cannot cross that boundary via export (only
# scalars can) -- confirmed by direct repro during this change.
EXTRA_NAMESPACES_CSV=""
# Issue #2877: the PID suffix makes same-second concurrency safe. The old
# second-resolution timestamp let two runs started in the same second with
# the same --dest-dir share COLLECTION_NAME and sweep each other's output
# (including the archive gate's delete). PID is chosen over a UUID because
# it adds no external tool dependency (uuidgen is not guaranteed in the
# image) and keeps names lexicographically sortable by timestamp. Same-host
# concurrent runs have distinct PIDs. Containerized runs are NOT separated
# by the suffix: gather is the container entrypoint (PID 1 in every
# container), so two same-second containers sharing a bind-mounted dest-dir
# build the same name -- containerized runs avoid collisions by giving each
# run its own OutputDir (e.g. /tmp/kubernaut-must-gather/{service}/{cluster}).
TIMESTAMP=$(date +%Y%m%d-%H%M%S)
COLLECTION_NAME="kubernaut-must-gather-${TIMESTAMP}-$$"

# Parse command-line arguments
while [[ $# -gt 0 ]]; do
    case $1 in
        --since=*)
            SINCE_DURATION="${1#*=}"
            shift
            ;;
        --dest-dir=*)
            DEST_DIR="${1#*=}"
            shift
            ;;
        --no-sanitize)
            SANITIZE_ENABLED="false"
            shift
            ;;
        --max-size=*)
            MAX_SIZE_MB="${1#*=}"
            shift
            ;;
        --namespace=*)
            RELEASE_NAMESPACE="${1#*=}"
            shift
            ;;
        --workflow-namespace=*)
            WORKFLOW_NAMESPACE="${1#*=}"
            shift
            ;;
        --operator-namespace=*)
            OPERATOR_NAMESPACE="${1#*=}"
            shift
            ;;
        --extra-namespace=*)
            extra_ns="${1#*=}"
            if [ -z "${EXTRA_NAMESPACES_CSV}" ]; then
                EXTRA_NAMESPACES_CSV="${extra_ns}"
            else
                EXTRA_NAMESPACES_CSV="${EXTRA_NAMESPACES_CSV},${extra_ns}"
            fi
            shift
            ;;
        --help|-h)
            echo "Kubernaut Must-Gather Diagnostic Collection Tool"
            echo ""
            echo "Usage: gather [OPTIONS]"
            echo ""
            echo "Options:"
            echo "  --since=DURATION          Log collection timeframe (default: 24h)"
            echo "  --dest-dir=PATH           Output directory (default: /must-gather)"
            echo "  --no-sanitize             Disable automatic sanitization (internal use only)"
            echo "  --max-size=MB             Maximum collection size in MB (default: 500)"
            echo "  --namespace=NS            Kubernaut Helm release namespace (default: kubernaut-system)"
            echo "  --workflow-namespace=NS   Tekton PipelineRun execution namespace (default: kubernaut-workflows)"
            echo "  --operator-namespace=NS   Optional kubernaut-operator namespace, collected if present (default: kubernaut-operator-system)"
            echo "  --extra-namespace=NS      Additional namespace to collect pod logs from (repeatable, e.g. mesh/gateway infra namespaces)"
            echo "  --help, -h                Show this help message"
            echo ""
            echo "Examples:"
            echo "  gather                           # Default collection (24h logs)"
            echo "  gather --since=48h               # Collect last 48 hours"
            echo "  gather --dest-dir=/tmp/diagnostics"
            echo "  gather --namespace=my-kubernaut  # Non-default Helm release namespace"
            echo "  gather --extra-namespace=istio-system --extra-namespace=mcp-system"
            exit 0
            ;;
        *)
            echo "Error: Unknown option: $1"
            echo "Use --help for usage information"
            # Fixed-string status lines (#2938-on-#2937): the CI publisher
            # extracts ONLY lines matching ^MUST-GATHER-STATUS: reason=[a-z-]+$
            # from the run log -- never variable content.
            echo "MUST-GATHER-STATUS: reason=invalid-arguments"
            exit 1
            ;;
    esac
done

# KUBERNAUT_NAMESPACES is used locally in THIS process only (the summary
# banner below and collection-metadata.json's namespaces_collected field) --
# kept as a real array here since there's no subprocess boundary to cross.
KUBERNAUT_NAMESPACES=(
    "${RELEASE_NAMESPACE}"
    "${WORKFLOW_NAMESPACE}"
)

# Issue #2196: events.sh/metrics.sh/cluster-state.sh run as separate `bash
# <script>.sh` subprocesses, and bash cannot export array variables across
# that boundary (only scalars) -- exporting KUBERNAUT_NAMESPACES itself did
# nothing there. Export the same comma-joined-CSV-then-reconstruct pattern
# already used for EXTRA_NAMESPACES_CSV (#2036/#2194); each of those 3
# collectors calls utils/namespace.sh's resolve_kubernaut_namespaces() to
# rebuild the array locally from this scalar.
KUBERNAUT_NAMESPACES_CSV=$(IFS=','; echo "${KUBERNAUT_NAMESPACES[*]}")

# Export configuration for collectors
export SINCE_DURATION
export DEST_DIR
export SANITIZE_ENABLED
export MAX_SIZE_MB
export RELEASE_NAMESPACE
export WORKFLOW_NAMESPACE
export OPERATOR_NAMESPACE
export EXTRA_NAMESPACES_CSV
export KUBERNAUT_NAMESPACES_CSV
export COLLECTION_NAME

# Create collection directory structure
COLLECTION_DIR="${DEST_DIR}/${COLLECTION_NAME}"
mkdir -p "${COLLECTION_DIR}"/{cluster-scoped,namespaces,crds,events,datastorage,metrics,logs}

echo "=========================================="
echo "Kubernaut Must-Gather Diagnostic Collection"
echo "=========================================="
echo "Version: 1.0.0"
echo "Collection: ${COLLECTION_NAME}"
echo "Timestamp: $(date --rfc-3339=seconds)"
echo "Since: ${SINCE_DURATION}"
echo "Sanitization: ${SANITIZE_ENABLED}"
echo "Max Size: ${MAX_SIZE_MB}MB"
echo "Namespaces: ${KUBERNAUT_NAMESPACES[*]}"
echo "=========================================="
echo ""

# Capture start time
START_TIME=$(date +%s)

# Version information
# Issue #2502: preserve failure-time node evidence before any live collector can fail.
bash "${COLLECTORS_DIR}/fleet-service-path.sh" "${COLLECTION_DIR}" || echo "Warning: Fleet Service-path collection had errors"
echo "Collecting version information..."
kubectl version --output=yaml > "${COLLECTION_DIR}/version-info.yaml" 2>/dev/null || true

# Execute collectors in order
# BR-PLATFORM-001: Collection order optimized for diagnostics

echo ""
echo "Phase 1: CRD Collection (dynamic discovery)..."
bash "${COLLECTORS_DIR}/crds.sh" "${COLLECTION_DIR}" || echo "Warning: CRD collection had errors"

echo ""
echo "Phase 2: Service Logs Collection (all pods in ${RELEASE_NAMESPACE})..."
bash "${COLLECTORS_DIR}/logs.sh" "${COLLECTION_DIR}" || echo "Warning: Log collection had errors"

echo ""
echo "Phase 3: Kubernetes Events..."
bash "${COLLECTORS_DIR}/events.sh" "${COLLECTION_DIR}" || echo "Warning: Event collection had errors"

echo ""
echo "Phase 4: Cluster State (RBAC, Storage, Network)..."
bash "${COLLECTORS_DIR}/cluster-state.sh" "${COLLECTION_DIR}" || echo "Warning: Cluster state collection had errors"

echo ""
echo "Phase 5: Tekton Resources (PipelineRuns, TaskRuns)..."
bash "${COLLECTORS_DIR}/tekton.sh" "${COLLECTION_DIR}" || echo "Warning: Tekton collection had errors"

echo ""
echo "Phase 6: Kubernetes Jobs (Job-executor workflows)..."
bash "${COLLECTORS_DIR}/jobs.sh" "${COLLECTION_DIR}" || echo "Warning: Jobs collection had errors"

echo ""
echo "Phase 7: DataStorage REST API (workflows, audit events)..."
bash "${COLLECTORS_DIR}/datastorage.sh" "${COLLECTION_DIR}" || echo "Warning: DataStorage API collection had errors"

echo ""
echo "Phase 8: Database Infrastructure (PostgreSQL, Redis)..."
bash "${COLLECTORS_DIR}/database.sh" "${COLLECTION_DIR}" || echo "Warning: Database collection had errors"

echo ""
echo "Phase 9: Metrics Collection..."
bash "${COLLECTORS_DIR}/metrics.sh" "${COLLECTION_DIR}" || echo "Warning: Metrics collection had errors"

# Generate collection metadata
# CodeRabbit r4989011458: written BEFORE the sanitization phase so the
# sanitizer and the betterleaks gate both cover it -- cluster_name (from the
# kubectl context) and collection_flags (--since value) are operator input
# and must not reach the archive unscanned. Trade-off recorded:
# collection_duration_seconds measures the COLLECTION phase only (it
# excludes sanitization/scanner time); total run time remains in the logs.
echo ""
echo "Generating collection metadata..."
END_TIME=$(date +%s)
DURATION=$((END_TIME - START_TIME))

cat > "${COLLECTION_DIR}/collection-metadata.json" <<EOF
{
  "collection_time": "$(date --rfc-3339=seconds)",
  "kubernaut_version": "v1.0.0",
  "must_gather_version": "v1.0.0",
  "kubernetes_version": "$(kubectl version --short 2>/dev/null | grep Server | cut -d' ' -f3 || echo 'unknown')",
  "cluster_name": "$(kubectl config current-context 2>/dev/null || echo 'unknown')",
  "collection_duration_seconds": ${DURATION},
  "namespaces_collected": $(printf '%s\n' "${KUBERNAUT_NAMESPACES[@]}" | jq -R . | jq -s .),
  "sanitization_enabled": ${SANITIZE_ENABLED},
  "collection_flags": ["--since=${SINCE_DURATION}"],
  "errors": []
}
EOF

# Sanitization (if enabled)
# Issue #2839: fail-closed -- a sanitizer failure must abort the run with no
# archive. The previous `|| echo Warning` let a failed sanitization phase
# ship a fully unsanitized bundle (BR-PLATFORM-001.9; FedRAMP AU-9 -- the
# bundle carries audit-event data).
if [ "${SANITIZE_ENABLED}" = "true" ]; then
    echo ""
    echo "Phase 10: Sanitizing sensitive data..."
    if ! bash "${SANITIZERS_DIR}/sanitize-all.sh" "${COLLECTION_DIR}"; then
        echo "ERROR: Sanitization failed. Aborting -- refusing to archive unsanitized diagnostic data."
        echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
        echo "MUST-GATHER-STATUS: reason=sanitization-refused"
        exit 1
    fi
fi

# Issue #2839 belt-and-suspenders: even with sanitization disabled, no
# unsanitized original (*.pre-sanitize) or orphaned working copy
# (*.sanitizing) may reach the checksums or the archive. sanitize-all.sh
# sweeps its own leftovers; this catches anything created outside it.
# CodeRabbit PR #2876: the sweep is fail-closed end to end -- a find or rm
# failure aborts the run (an unremovable leftover must not let the run
# proceed and later present the directory as swept), and only successful
# removals are counted. Runs BEFORE checksum generation so SHA256SUMS
# stays consistent with shipped content.
PRESANITIZE_SWEEP_STATUS=0
PRESANITIZE_COUNT=0
PRESANITIZE_LIST_FILE=$(mktemp)
find "${COLLECTION_DIR}" -type f \( -name "*.pre-sanitize" -o -name "*.sanitizing" \) -print0 > "${PRESANITIZE_LIST_FILE}" || PRESANITIZE_SWEEP_STATUS=$?
if [ "${PRESANITIZE_SWEEP_STATUS}" -eq 0 ]; then
    while IFS= read -r -d '' presan_file; do
        if rm -f "${presan_file}"; then
            PRESANITIZE_COUNT=$((PRESANITIZE_COUNT + 1))
        else
            echo "ERROR: could not remove unsanitized leftover ${presan_file}."
            PRESANITIZE_SWEEP_STATUS=1
        fi
    done < "${PRESANITIZE_LIST_FILE}"
fi
rm -f "${PRESANITIZE_LIST_FILE}"
if [ "${PRESANITIZE_SWEEP_STATUS}" -ne 0 ]; then
    echo "ERROR: Failed to sweep ${COLLECTION_DIR} for unsanitized leftovers; refusing to continue."
    echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
    echo "MUST-GATHER-STATUS: reason=leftover-sweep-failed"
    exit 1
fi
if [ "${PRESANITIZE_COUNT}" -gt 0 ]; then
    echo "WARNING: removed ${PRESANITIZE_COUNT} unsanitized leftover file(s) (*.pre-sanitize/*.sanitizing) before checksum/archive"
fi

# Issue #2839 / #2878 / #2891 (betterleaks-as-gate): scanner-backed
# verification. The masking pre-pass is best-effort; the GUARANTEE is
# that an upstream-maintained secret scanner finds nothing in the
# sanitized tree. Any finding fails closed -- no archive ships
# (BR-PLATFORM-001.9; FedRAMP AU-9). The report is redacted (--redact)
# and written OUTSIDE the collection dir so it is never archived; the
# --no-sanitize path skips this gate and remains documented as
# internal-only.
# CodeRabbit r4989011456 (carried over from the gitleaks gate): the
# scanner re-creates the report file with the process umask mode,
# discarding mktemp's 0600 -- so the report lives in a private
# mktemp -d (0700) directory instead, which blocks other local users
# whatever mode the scanner assigns. Kept only on failure (operator
# triage); removed on success.
# CodeRabbit r4989011461 (updated for betterleaks): betterleaks exits 1
# for confirmed findings, for scanner errors (bad config, unreadable
# source), AND for scans that end incomplete (Issue #2891). The report
# distinguishes them: findings produce a JSON envelope
# {schema_version, findings[], scan{state,...}} with findings >= 1 and
# scan.state "complete"; scanner errors produce no report or a report
# whose scan.state is not "complete" -- so operators get the correct
# diagnosis while ALL outcomes stay fail-closed. An incomplete scan is
# diagnosed as a scanner error even when it emitted partial findings:
# it proves nothing about the unscanned remainder. Success likewise
# requires the report itself to say "complete" -- the exit code alone
# is not trusted. Neither is a "complete" report that still carries
# findings -- every signal must agree before the bundle may ship.
# NEVER pass -v / --validate / --analyze: those flags make network
# calls to credential providers; the gate runs fully offline
# (betterleaks fs with none of them opens zero sockets).
if [ "${SANITIZE_ENABLED}" = "true" ]; then
    BETTERLEAKS_DIR=$(mktemp -d)
    BETTERLEAKS_REPORT="${BETTERLEAKS_DIR}/report.json"
    BETTERLEAKS_STATUS=0
    # env -u (mirroring the TAR_OPTIONS neutralization below): betterleaks
    # binds --validate/--analyze to the BETTERLEAKS_VALIDATE /
    # BETTERLEAKS_ANALYZE environment variables, so an inherited value
    # enables provider mode (network calls) even though the flags are
    # absent -- and with validation on, a finding can even exit 0
    # (probe-verified with v2.0.3). Clear both for this invocation to
    # enforce the offline requirement (CodeRabbit PR #2898).
    env -u BETTERLEAKS_VALIDATE -u BETTERLEAKS_ANALYZE \
        betterleaks fs "${COLLECTION_DIR}" \
        -c "${SANITIZERS_DIR}/betterleaks.toml" \
        -o "${BETTERLEAKS_REPORT}" \
        --redact --silent > /dev/null 2>&1 || BETTERLEAKS_STATUS=$?
    # Success requires ALL of: exit 0, a report that parses as EXACTLY
    # ONE JSON document whose findings field is an array and whose
    # scan.state is "complete", and a findings count of exactly 0 --
    # a clean-looking exit code alone is not trusted (defense against
    # future scanner-version drift). Each jq read is guarded by its
    # exit status inside an `if` (set -e safe): jq exits 0 only when
    # the WHOLE file parsed, and partial output printed before a parse
    # failure is discarded (CodeRabbit PR #2898 round 2: `$(jq ... ||
    # echo x)` preserved pre-failure output). The -s (slurp) mode
    # additionally rejects multi-document streams: a trailing `{}`
    # after an otherwise-clean report must not count as verified
    # (CodeRabbit PR #2898 round 3). A report whose findings field is
    # missing/null/non-array yields an empty state and count. The
    # failure predicate uses STRING comparisons only -- a `[ x -gt 0 ]`
    # integer test on a malformed value errors with exit 2, which an
    # `if` treats as FALSE, silently routing to the success branch
    # (probe-verified).
    BETTERLEAKS_FINDINGS=""
    BETTERLEAKS_STATE=""
    if [ -s "${BETTERLEAKS_REPORT}" ]; then
        # The state comparison happens INSIDE jq, emitting the fixed
        # marker "complete" only on an exact match: a state value like
        # "complete\n" would otherwise survive command-substitution
        # newline-stripping and pass as complete (CodeRabbit PR #2898
        # round 4).
        if BL_JQ_OUT=$(jq -rs 'if length == 1 and ((.[0].findings // null) | type) == "array" and ((.[0].scan.state // "") == "complete") then "complete" else "" end' "${BETTERLEAKS_REPORT}" 2>/dev/null); then
            BETTERLEAKS_STATE="${BL_JQ_OUT}"
        fi
        if BL_JQ_OUT=$(jq -rs 'if length == 1 and ((.[0].findings // null) | type) == "array" then (.[0].findings | length) else "" end' "${BETTERLEAKS_REPORT}" 2>/dev/null); then
            BETTERLEAKS_FINDINGS="${BL_JQ_OUT}"
        fi
    fi
    # An empty (unparsed/invalid) findings count can never equal "0",
    # so every unknown collapses into the fail-closed branch below.
    if [ "${BETTERLEAKS_STATUS}" -ne 0 ] || [ "${BETTERLEAKS_STATE}" != "complete" ] || [ "${BETTERLEAKS_FINDINGS}" != "0" ]; then
        if [ "${BETTERLEAKS_STATE}" = "complete" ] && [ -n "${BETTERLEAKS_FINDINGS}" ] && [ "${BETTERLEAKS_FINDINGS}" != "0" ]; then
            echo "ERROR: secret scanner (betterleaks) found credentials in the sanitized collection. Refusing to ship. Report: ${BETTERLEAKS_REPORT} (locations only, secrets redacted -- handle securely)."
            echo "MUST-GATHER-STATUS: reason=secret-scan-refused"
        else
            echo "ERROR: secret scanner (betterleaks) verification did not complete (exit ${BETTERLEAKS_STATUS}; no complete findings report was produced). Refusing to ship without scanner verification."
            echo "MUST-GATHER-STATUS: reason=secret-scan-incomplete"
        fi
        echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
        exit 1
    fi
    rm -rf "${BETTERLEAKS_DIR}"
fi

# Generate checksums
echo ""
echo "Generating SHA256 checksums..."
bash "${UTILS_DIR}/checksum.sh" "${COLLECTION_DIR}" || echo "Warning: Checksum generation had errors"

# Package into tarball
echo ""
echo "Creating compressed archive..."
ARCHIVE_NAME="${COLLECTION_NAME}.tar.gz"
# CodeRabbit fresh-eyes, PR #2876: this fallback is fail-open by design and
# by pre-existing contract -- the uncompressed directory IS the deliverable
# when tar fails. It is safe only because sanitize (fail-closed) and the
# leftover sweep above have already run over this directory, so the
# uncompressed content is sanitized. Say so explicitly.
# CodeRabbit PR #2876: neutralize inherited TAR_OPTIONS at creation too --
# an inherited option (e.g. a conflicting quoting-style) can force creation
# failure into the fail-open fallback below.
ARCHIVE_CREATE_FAILED=0
env -u TAR_OPTIONS tar -czf "${DEST_DIR}/${ARCHIVE_NAME}" -C "${DEST_DIR}" "${COLLECTION_NAME}" 2>/dev/null || {
    ARCHIVE_CREATE_FAILED=1
    # Delete any partial archive: it never passed the gate, and a partial
    # that lists cleanly must not be shippable by the CI publisher while
    # this run's status says archive-creation-failed (synthesis #2937).
    rm -f "${DEST_DIR}/${ARCHIVE_NAME}"
    echo "Warning: Failed to create archive, leaving uncompressed directory"
    echo "MUST-GATHER-STATUS: reason=archive-creation-failed"
    echo "WARNING: ${COLLECTION_DIR} is the deliverable. Leftover .pre-sanitize/.sanitizing files were swept before this point; with sanitization enabled (the default), its contents were sanitized as well. The archive-level verification below cannot run."
}

# Issue #2839 final gate: the shipped archive must contain zero unsanitized
# .pre-sanitize/.sanitizing leftovers, and the gate itself must be able to
# READ the archive -- an unreadable/truncated tar.gz fails closed too (a
# listing that cannot be produced proves nothing about its contents).
# Skipped when creation failed: a partial archive could otherwise list
# cleanly and emit reason=ok with no shippable bundle (fresh-eyes #2937).
if [ "${ARCHIVE_CREATE_FAILED}" -eq 0 ] && [ -f "${DEST_DIR}/${ARCHIVE_NAME}" ]; then
    # CodeRabbit PR #2876: neutralize inherited TAR_OPTIONS and pin the
    # listing format -- an inherited --quoting-style=shell-always makes tar
    # emit 'name.sanitizing' (quoted), defeating the suffix grep while
    # still exiting 0.
    ARCHIVE_LISTING_STATUS=0
    ARCHIVE_LISTING=$(env -u TAR_OPTIONS tar --quoting-style=literal -tzf "${DEST_DIR}/${ARCHIVE_NAME}") || ARCHIVE_LISTING_STATUS=$?
    if [ "${ARCHIVE_LISTING_STATUS}" -ne 0 ]; then
        echo "ERROR: Failed to verify archive contents (archive unreadable -- tar error above). Refusing to ship; deleting archive."
        echo "MUST-GATHER-STATUS: reason=archive-gate-refused"
        if [ "${SANITIZE_ENABLED}" = "true" ]; then
            echo "NOTE: the collection directory ${COLLECTION_DIR} was sanitized and swept before packaging; it remains usable -- re-archive it, do not recollect."
        else
            echo "WARNING: this run used --no-sanitize; ${COLLECTION_DIR} contains UNSANITIZED data. Do NOT share or repackage it without sanitizing."
        fi
        rm -f "${DEST_DIR}/${ARCHIVE_NAME}"
        exit 1
    fi
    # Note: no grep -q -- it exits on first match and SIGPIPEs tar on large
    # listings, which pipefail would turn into a false "no match".
    ARCHIVE_LEFTOVERS=$(printf '%s\n' "${ARCHIVE_LISTING}" | grep -E '\.(pre-sanitize|sanitizing)$' || true)
    if [ -n "${ARCHIVE_LEFTOVERS}" ]; then
        echo "ERROR: Archive contains unsanitized .pre-sanitize/.sanitizing files. Refusing to ship; deleting archive."
        echo "MUST-GATHER-STATUS: reason=archive-gate-refused"
        rm -f "${DEST_DIR}/${ARCHIVE_NAME}"
        exit 1
    fi
fi

# Final summary
ARCHIVE_SIZE=$(du -h "${DEST_DIR}/${ARCHIVE_NAME}" 2>/dev/null | cut -f1 || echo "N/A")
echo ""
echo "=========================================="
echo "Collection Complete!"
echo "=========================================="
# ok only when the archive was created AND passed the gate -- the
# fail-open no-archive path already emitted archive-creation-failed.
if [ "${ARCHIVE_CREATE_FAILED}" -eq 0 ] && [ -f "${DEST_DIR}/${ARCHIVE_NAME}" ]; then
    echo "MUST-GATHER-STATUS: reason=ok"
fi
echo "Archive: ${DEST_DIR}/${ARCHIVE_NAME}"
echo "Size: ${ARCHIVE_SIZE}"
echo "Duration: ${DURATION} seconds"
echo "Checksums: ${COLLECTION_DIR}/SHA256SUMS"
echo ""
echo "To extract:"
echo "  tar -xzf ${ARCHIVE_NAME}"
echo ""
echo "To verify checksums:"
echo "  cd ${COLLECTION_NAME} && sha256sum -c SHA256SUMS"
echo "=========================================="

exit 0
