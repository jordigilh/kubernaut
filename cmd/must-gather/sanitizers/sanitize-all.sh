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

# Kubernaut Must-Gather - Data Sanitization
# BR-PLATFORM-001.9: Remove sensitive data (passwords, keys, PII)
#
# This script sanitizes collected diagnostic data to comply with:
# - GDPR (EU General Data Protection Regulation)
# - CCPA (California Consumer Privacy Act)
# - FedRAMP AU-9 (protection of audit information -- the bundle carries
#   DataStorage audit-event data)
#
# Issue #2839 design notes (amended by DD-PLATFORM-013 / Issue #2878):
# - No unsanitized <file>.pre-sanitize original is ever created or left
#   behind; originals are overwritten in place and any leftovers
#   (*.pre-sanitize, *.sanitizing) are swept fail-closed at the end of
#   the run (and again by gather.sh before checksums/archiving).
# - The redaction engine is mg-redact, a static Go binary built in-image
#   from pkg/shared/sanitization/mustgather -- the one pattern owner
#   shared with the service-side sanitizers (Ginkgo-covered rule set,
#   RE2's linear-time engine, net/url connection-string parsing).
# - Structured documents (*.json, *.yaml, *.yml) are redacted
#   STRUCTURALLY: a real parser (encoding/json streaming with duplicate
#   rejection; gopkg.in/yaml.v3 Node API, comment-preserving) walks the
#   document and replaces the complete value under each sensitive key
#   plus secret content patterns inside string values AND comments.
#   Value boundaries are exact by construction. Comments are preserved
#   and masked in place -- PyYAML dropped them, which forced the #2880
#   comment sweep to strip every comment from a file whose comments
#   merely mentioned a pattern. Files that do not parse (e.g. the
#   clusterroles.yaml collector fallback can emit grep-cut fragments)
#   fall back to the free-text rules below. A redaction failure after a
#   successful parse fails closed: the run aborts and gather.sh's gate
#   prevents packaging.
# - The free-text rules therefore apply ONLY to free text
#   (*.log, *.txt, unparseable structured files), where "mask the
#   complete token" is always the correct boundary.

set -euo pipefail

# Configuration
COLLECTION_DIR="${1:-}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# DD-PLATFORM-013 / Issue #2878: the redaction engine is the static Go
# binary built in-image from pkg/shared/sanitization/mustgather (the one
# pattern owner shared with the service-side sanitizers). It replaces
# redact_struct.py (python3 + PyYAML) for the structural pass and the
# sed/ERE free-text rules below. MG_REDACT_BIN overrides for local
# (non-container) debugging; a sibling binary next to this script is the
# second choice.
REDACTOR="${MG_REDACT_BIN:-/usr/local/bin/mg-redact}"
if [ ! -x "${REDACTOR}" ] && [ -x "${SCRIPT_DIR}/mg-redact" ]; then
    REDACTOR="${SCRIPT_DIR}/mg-redact"
fi
if [ ! -x "${REDACTOR}" ]; then
    echo "ERROR: redactor binary not found (looked at /usr/local/bin/mg-redact, \${MG_REDACT_BIN}, ${SCRIPT_DIR}/mg-redact). Refusing to claim the collection is sanitized."
    exit 1
fi

if [[ -z "${COLLECTION_DIR}" ]]; then
    echo "Usage: $0 <collection-directory>"
    exit 1
fi

if [[ ! -d "${COLLECTION_DIR}" ]]; then
    echo "Error: Collection directory does not exist: ${COLLECTION_DIR}"
    exit 1
fi

# Per-run scratch space for the identity/redacted/free-text dumps. It
# lives OUTSIDE the collection directory (mktemp -d) so no artifact of
# the redaction pipeline can be swept into the bundle. The EXIT trap is
# registered IMMEDIATELY after allocation (CodeRabbit r4989011477
# lesson) and also covers the discovery/leftover list files allocated
# below; usage-error exits above run before any allocation.
REDACT_TMP_DIR=$(mktemp -d) || {
    echo "ERROR: could not create redaction scratch directory. Refusing to claim the collection is sanitized."
    exit 1
}
trap 'rm -f "${DISCOVERY_LIST_FILE:-}" "${LEFTOVER_LIST_FILE:-}"; rm -rf "${REDACT_TMP_DIR:-}"' EXIT

# mg-redact stderr (parse-error positions, duplicate-key names, opaque-tag
# diagnostics) is captured here instead of discarded, and echoed on any
# fail-closed abort -- an operator must see WHY the run refused, not just
# an exit number.
REDACTOR_ERR_LOG="${REDACT_TMP_DIR}/redactor-errors.log"
report_redactor_errors() {
    if [ -s "${REDACTOR_ERR_LOG}" ]; then
        echo "mg-redact diagnostics:"
        cat "${REDACTOR_ERR_LOG}"
    fi
}

echo "Starting data sanitization..."
echo "Collection directory: ${COLLECTION_DIR}"

# Initialize sanitization report
REPORT_FILE="${COLLECTION_DIR}/sanitization-report.txt"
cat > "${REPORT_FILE}" <<EOF
Kubernaut Must-Gather - Sanitization Report
============================================
Generated: $(date -u +"%Y-%m-%d %H:%M:%S UTC")
Collection: ${COLLECTION_DIR}

This report documents the sanitization process applied to diagnostic data
to ensure compliance with GDPR, CCPA, and FedRAMP requirements.

Sanitization Actions:
EOF

SANITIZED_COUNT=0
FILES_PROCESSED=0

# Function to compare two files by content (the must-gather image ships
# no diff/cmp; md5sum from coreutils is always present). Fail closed on
# any checksum failure: a hash that silently becomes the empty string
# would compare equal and keep the UNSANITIZED original while the run
# reports success.
files_equal() {
    local hash1 hash2
    hash1=$(md5sum < "$1") || {
        echo "ERROR: could not checksum $1. Refusing to claim the collection is sanitized."
        echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
        exit 1
    }
    hash2=$(md5sum < "$2") || {
        echo "ERROR: could not checksum $2. Refusing to claim the collection is sanitized."
        echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
        exit 1
    }
    [ "${hash1}" = "${hash2}" ]
}

# Function to sanitize a single file
sanitize_file() {
    local file="$1"
    local temp_file="${file}.sanitizing"

    FILES_PROCESSED=$((FILES_PROCESSED + 1))

    # Issue #2839: no ${file}.pre-sanitize backup is created here. The backup
    # was an unsanitized original of every sanitized file living INSIDE the
    # collection directory, which gather.sh tars into the support bundle --
    # shipping exactly the secrets the sanitizer removed (BR-PLATFORM-001.9).

    local changes_made=false
    local structural_applied=false
    cp "${file}" "${temp_file}"

    # ---- Structural pass for parseable *.json / *.yaml / *.yml ----------
    # mg-redact walks the parsed document (key redaction + content
    # patterns inside string values and comments), so parsed files never
    # see the free-text rules at all (CodeRabbit r4985550058: gating the
    # free-text rules on changes_made let a clean parsed file fall
    # through to the file-wide value: rule and mask non-secret members).
    # Exit codes branch exactly like redact_struct.py did:
    #   0 parsed (identity/redacted dumps decide the rewrite, so clean
    #     files keep their original bytes)
    #   2 parse failure -> fall through to the free-text rules (e.g. the
    #     clusterroles.yaml collector fallback can emit grep-cut
    #     fragments)
    #   4 duplicate mapping members -> FAIL CLOSED: the free-text rules
    #     cannot guarantee complete masking of what the parser decodes
    #     (escaped keys like pass\u0077ord, block scalars)
    #   anything else -> FAIL CLOSED (a file that parses but cannot be
    #     redacted must never be claimed sanitized)
    local struct_fmt=""
    case "${file}" in
        *.json) struct_fmt="json" ;;
        *.yaml|*.yml) struct_fmt="yaml" ;;
    esac
    if [ -n "${struct_fmt}" ]; then
        local identity_out="${REDACT_TMP_DIR}/identity.out"
        local redacted_out="${REDACT_TMP_DIR}/redacted.out"
        local red_status=0
        : > "${REDACTOR_ERR_LOG}"
        "${REDACTOR}" --identity "${struct_fmt}" --out "${identity_out}" < "${temp_file}" 2>>"${REDACTOR_ERR_LOG}" || red_status=$?
        case "${red_status}" in
            0)
                structural_applied=true
                red_status=0
                : > "${REDACTOR_ERR_LOG}"
                "${REDACTOR}" "${struct_fmt}" --out "${redacted_out}" < "${temp_file}" 2>>"${REDACTOR_ERR_LOG}" || red_status=$?
                if [ "${red_status}" -ne 0 ]; then
                    rm -f "${temp_file}"
                    echo "ERROR: structural redaction failed for ${file} (mg-redact exit ${red_status}) after successful parse. Refusing to claim the collection is sanitized."
                    report_redactor_errors
                    echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
                    exit 1
                fi
                # Only rewrite when redaction changed the document (semantic
                # compare against the identity dump), so clean files keep
                # their original bytes. Comments are preserved by the yaml
                # walker, so a credential inside a comment makes the dumps
                # differ (the masked-comment redacted dump is written); a
                # clean comment keeps the original bytes.
                if ! files_equal "${identity_out}" "${redacted_out}"; then
                    cp "${redacted_out}" "${temp_file}"
                    changes_made=true
                fi
                ;;
            2)
                : # Parse failure: the file is free text (or a grep-cut
                  # fragment); fall through to the free-text rules unchanged.
                ;;
            4)
                rm -f "${temp_file}"
                echo "ERROR: duplicate mapping members in ${file} -- refusing to claim the collection is sanitized (the free-text fallback cannot guarantee complete masking of decoded keys)."
                report_redactor_errors
                echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
                exit 1
                ;;
            *)
                rm -f "${temp_file}"
                echo "ERROR: structural identity parse failed unexpectedly for ${file} (mg-redact exit ${red_status}). Refusing to claim the collection is sanitized."
                report_redactor_errors
                echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
                exit 1
                ;;
        esac
    fi

    # ---- Free-text rules -------------------------------------------------
    # Applied to *.log/*.txt and unparseable structured files. mg-redact
    # text mode is the same content-pattern engine the structural pass
    # applies inside string values, plus the two free-text-only gates
    # (kind:Secret base64 members, Tekton value: members), so the
    # free-text path can never mask LESS than the structural path.
    # Boundary policy for free text: mask the COMPLETE value -- quoted
    # values mask through their own closing quote (escape-aware, so a
    # JSON string embedded in a log line masks whole), unterminated
    # quotes mask to end of token, unquoted values mask the whole
    # non-space run.
    if [ "${structural_applied}" = "false" ]; then
        local free_out="${REDACT_TMP_DIR}/freetext.out"
        local free_status=0
        : > "${REDACTOR_ERR_LOG}"
        "${REDACTOR}" text --out "${free_out}" < "${temp_file}" 2>>"${REDACTOR_ERR_LOG}" || free_status=$?
        if [ "${free_status}" -ne 0 ]; then
            rm -f "${temp_file}"
            echo "ERROR: free-text redaction failed for ${file} (mg-redact exit ${free_status}). Refusing to claim the collection is sanitized."
            report_redactor_errors
            echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
            exit 1
        fi
        if ! files_equal "${temp_file}" "${free_out}"; then
            cp "${free_out}" "${temp_file}"
            changes_made=true
        fi
    fi

    if [[ "${changes_made}" == "true" ]]; then
        mv "${temp_file}" "${file}"
        SANITIZED_COUNT=$((SANITIZED_COUNT + 1))
        echo "  ✓ Sanitized: ${file#"${COLLECTION_DIR}"/}" >> "${REPORT_FILE}"
    else
        # No changes, discard the working copy
        rm "${temp_file}"
    fi
}

# Find and sanitize all YAML, JSON, and log files
echo "Scanning for files to sanitize..."

# Fail closed: run find in an explicit conditional over a NUL-delimited
# temp list (a find failure inside a process substitution was silently
# discarded -- and `set -e` killed the substitution subshell before the
# status capture could run, leaving the status EMPTY, which slips past a
# numeric -ne 0 test). Abort on a missing OR nonzero status.
# CodeRabbit r4989011477: both temp list files are covered by the EXIT
# trap registered at REDACT_TMP_DIR allocation time above.
DISCOVERY_LIST_FILE=$(mktemp)
DISCOVERY_STATUS=0
find "${COLLECTION_DIR}" -type f \( -name "*.yaml" -o -name "*.yml" -o -name "*.json" -o -name "*.log" -o -name "*.txt" \) ! -name "sanitization-report.txt" -print0 > "${DISCOVERY_LIST_FILE}" || DISCOVERY_STATUS=$?
if [ -z "${DISCOVERY_STATUS}" ] || [ "${DISCOVERY_STATUS}" -ne 0 ]; then
    rm -f "${DISCOVERY_LIST_FILE}"
    echo "ERROR: Failed to scan ${COLLECTION_DIR} for files to sanitize (find status: '${DISCOVERY_STATUS}'). Refusing to claim the collection is sanitized."
    exit 1
fi
while IFS= read -r -d '' file; do
    sanitize_file "$file"
done < "${DISCOVERY_LIST_FILE}"
rm -f "${DISCOVERY_LIST_FILE}"

# Issue #2839: unsanitized originals must never ship. Sweep any leftover
# *.pre-sanitize backups (no longer created by this script, but a rerun in
# a shared directory or an interrupted prior run may have left them) and
# any orphaned *.sanitizing working copies. This runs BEFORE gather.sh
# generates checksums and archives. Fail closed if the scan or a removal
# fails -- an incomplete sweep must not report a clean collection.
LEFTOVER_LIST_FILE=$(mktemp)
if ! find "${COLLECTION_DIR}" -type f \( -name "*.pre-sanitize" -o -name "*.sanitizing" \) -print0 > "${LEFTOVER_LIST_FILE}"; then
    rm -f "${LEFTOVER_LIST_FILE}"
    echo "ERROR: Failed to scan ${COLLECTION_DIR} for unsanitized leftovers. Refusing to claim the collection is clean."
    exit 1
fi
SWEPT_COUNT=0
while IFS= read -r -d '' leftover; do
    if rm -f "${leftover}"; then
        SWEPT_COUNT=$((SWEPT_COUNT + 1))
        echo "  ✗ Removed unsanitized leftover: ${leftover#"${COLLECTION_DIR}"/}" >> "${REPORT_FILE}"
    else
        echo "ERROR: could not remove unsanitized leftover ${leftover}. Refusing to claim the collection is clean."
        echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
        exit 1
    fi
done < "${LEFTOVER_LIST_FILE}"
rm -f "${LEFTOVER_LIST_FILE}"

if [ "${SWEPT_COUNT}" -gt 0 ]; then
    echo "  WARNING: removed ${SWEPT_COUNT} unsanitized leftover file(s) (*.pre-sanitize/*.sanitizing)"
fi

# Finalize report
cat >> "${REPORT_FILE}" <<EOF

Summary:
--------
Total files processed: ${FILES_PROCESSED}
Files sanitized: ${SANITIZED_COUNT}
Files unchanged: $((FILES_PROCESSED - SANITIZED_COUNT))

Sanitization Patterns Applied:
-------------------------------
All passes are performed by mg-redact, the static Go redactor built
in-image from pkg/shared/sanitization/mustgather (DD-PLATFORM-013):

Structured documents (*.json, *.yaml, *.yml) -- structural redaction:
  1. Complete values under sensitive keys (password/passwd/pwd/secret ->
     ********, token/apiKey/authorization -> [REDACTED]), including
     nested objects, arrays and JSON-key forms
  2. Content patterns inside string values: connection strings with
     credentials (parsed with net/url -- host, path and query survive),
     secret key literals (sk-proj-*, aws-key-*), Authorization headers,
     password=/token= assignments, PII email addresses, TLS private keys
  3. Kubernetes Secret data:/stringData: values -> [REDACTED-BASE64]
  4. Preserved verbatim: automountServiceAccountToken,
     password_validation_failures, token_expiration_time
  5. Comments in YAML documents are preserved and masked in place (the
     PyYAML-based redactor dropped them)
  6. Unparseable files fall back to the free-text rules below
  7. Duplicate mapping members abort the run fail-closed

Free text (*.log, *.txt, unparseable files) -- the same content-pattern
engine plus the free-text-only gates:
  8. Kubernetes Secret-style base64 members (kind: Secret documents)
  9. value: members next to sensitive parameter names (Tekton params)

Unsanitized Originals:
----------------------
No .pre-sanitize backups of sanitized files are retained. Originals are
overwritten in place; the collection directory (and any archive built from
it) contains only sanitized content (Issue #2839).

Compliance:
-----------
✓ GDPR Article 17 (Right to erasure) - PII redacted
✓ CCPA § 1798.100 (Consumer data protection) - Personal data removed
✓ FedRAMP AU-9 (Protection of audit information) - Credentials and secrets
  sanitized before any bundle leaves the cluster

For questions or to report sanitization issues:
support@kubernaut.ai
EOF

echo ""
echo "✓ Sanitization complete!"
echo "  Files processed: ${FILES_PROCESSED}"
echo "  Files sanitized: ${SANITIZED_COUNT}"
echo "  Report: ${REPORT_FILE}"
echo ""
echo "✓ No unsanitized originals (.pre-sanitize) are retained in the collection."
