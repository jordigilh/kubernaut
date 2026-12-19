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
# Issue #2839 design notes:
# - No unsanitized <file>.pre-sanitize original is ever created or left
#   behind; originals are overwritten in place and any leftovers
#   (*.pre-sanitize, *.sanitizing) are swept fail-closed at the end of
#   the run (and again by gather.sh before checksums/archiving).
# - Structured documents (*.json, *.yaml, *.yml) are redacted
#   STRUCTURALLY by redact_struct.py (python3 + PyYAML, both in the
#   image): a real parser walks the document and replaces the complete
#   value under each sensitive key plus secret content patterns inside
#   string values. Value boundaries are exact by construction, so the
#   regex defect class (quoted-key YAML/JSON ambiguity, flow-member
#   separators, JSON punctuation corruption) cannot occur. Files that
#   do not parse (e.g. the clusterroles.yaml collector fallback can
#   emit grep-cut fragments) fall back to the free-text rules below.
#   A redaction failure after a successful parse fails closed: the run
#   aborts and gather.sh's gate prevents packaging.
# - The regex rules below therefore apply ONLY to free text
#   (*.log, *.txt, unparseable structured files), where "mask the
#   complete token" is always the correct boundary.

set -euo pipefail

# Configuration
COLLECTION_DIR="${1:-}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REDACTOR="${SCRIPT_DIR}/redact_struct.py"

if [[ -z "${COLLECTION_DIR}" ]]; then
    echo "Usage: $0 <collection-directory>"
    exit 1
fi

if [[ ! -d "${COLLECTION_DIR}" ]]; then
    echo "Error: Collection directory does not exist: ${COLLECTION_DIR}"
    exit 1
fi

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
    # The walker redacts by key and applies content patterns inside string
    # values, so parsed files never see the regex rules at all.
    local struct_fmt=""
    case "${file}" in
        *.json) struct_fmt="json" ;;
        *.yaml|*.yml) struct_fmt="yaml" ;;
    esac
    if [ -n "${struct_fmt}" ]; then
        local py_status=0 py_identity py_out
        py_identity=$(python3 "${REDACTOR}" --identity "${struct_fmt}" < "${temp_file}" 2>/dev/null) || py_status=$?
        if [ "${py_status}" -eq 0 ]; then
            # Parsed successfully: the walker owns this file completely
            # (key redaction + content patterns inside string values);
            # the free-text regex rules must NOT also run over it
            # (CodeRabbit r4985550058: gating them on changes_made let a
            # clean parsed file fall through to the file-wide value: rule
            # and mask non-secret members). Identity-vs-redacted decides
            # only whether the file is rewritten.
            structural_applied=true
            py_status=0
            py_out=$(python3 "${REDACTOR}" "${struct_fmt}" < "${temp_file}" 2>/dev/null) || py_status=$?
            if [ "${py_status}" -ne 0 ]; then
                rm -f "${temp_file}"
                echo "ERROR: structural redaction failed for ${file} (redact_struct.py exit ${py_status}) after successful parse. Refusing to claim the collection is sanitized."
                echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
                exit 1
            fi
            # Only rewrite when redaction changed the document (semantic
            # compare against the identity dump), so clean files keep
            # their original bytes.
            if [ "${py_identity}" != "${py_out}" ]; then
                printf '%s\n' "${py_out}" > "${temp_file}"
                changes_made=true
            elif [ "${struct_fmt}" = "yaml" ] \
                && grep -E '(^|[[:space:]])#' "${temp_file}" 2>/dev/null \
                    | sed -E 's/automountServiceAccountToken|password_validation_failures|token_expiration_time//g' \
                    | grep -iE \
                        -e "(password|passwd|pwd|secret|api[_-]?key|apikey|token|authorization)[\"'\\]*[[:space:]]*[=:]" \
                        -e "(postgresql|postgres|mysql|mongodb|redis|amqp)://[^:/@[:space:]]+:[^@[:space:]]+@" \
                        -e "(^|[^A-Za-z0-9])bearer[[:space:]]+[A-Za-z0-9._+'/=-]{20,}" \
                        -e "(sk-proj-|aws-key-|user-key-)[A-Za-z0-9_-]+" \
                        -e "[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}" > /dev/null; then
                # Note: no grep -q -- it exits at the first match and
                # SIGPIPEs the upstream grep/sed under pipefail, turning a
                # true match into a false "no match" on large manifests
                # (CodeRabbit r4988187739/r4988917101). The full stream is
                # consumed and the output discarded instead.
                # CodeRabbit r4985857299 + r4987802106/09/7812886: the
                # parser DROPS comments, so a credential-bearing comment
                # is invisible to both the walker and the identity dump,
                # and byte-preservation would ship it (Helm manifests
                # carry comments). Comment lines are checked against the
                # FULL content-pattern set (assignments, connection
                # strings, standalone bearer values, key literals, PII
                # emails); the protected field names are stripped as
                # TOKENS (sed), not line-scoped, so an inline comment on
                # a protected-field line is still checked. Rewrite with
                # the comment-stripped dump -- value content is unchanged
                # (identity == redacted); only comments go. Over-mask
                # direction: a comment merely mentioning a pattern also
                # drops comments.
                printf '%s\n' "${py_out}" > "${temp_file}"
                changes_made=true
            fi
        elif [ "${py_status}" -eq 2 ]; then
            : # Parse failure: the file is free text (or a grep-cut
              # fragment); fall through to the regex rules unchanged.
        elif [ "${py_status}" -eq 4 ]; then
            # Duplicate mapping members: the free-text fallback cannot
            # guarantee complete masking of what the parser decodes
            # (escaped keys like pass\u0077ord, block scalars) -- fail
            # closed (CodeRabbit r4987802096/r4987814291).
            rm -f "${temp_file}"
            echo "ERROR: duplicate mapping members in ${file} -- refusing to claim the collection is sanitized (the free-text fallback cannot guarantee complete masking of decoded keys)."
            echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
            exit 1
        else
            rm -f "${temp_file}"
            echo "ERROR: structural identity parse failed unexpectedly for ${file} (redact_struct.py exit ${py_status}). Refusing to claim the collection is sanitized."
            echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
            exit 1
        fi
    fi

    # ---- Free-text rules -------------------------------------------------
    # Applied to *.log/*.txt and unparseable structured files. Boundary
    # policy for free text: mask the COMPLETE value -- quoted values
    # mask through their own closing quote (escape-aware, so a JSON
    # string embedded in a log line masks whole), unterminated quotes
    # mask to end of token, unquoted values mask the whole non-space
    # run. A literal '\047' inside a POSIX ERE bracket expression is NOT
    # an octal escape (it matches backslash, 0, 4 and 7, silently
    # excluding digits 0/4/7 and leaking suffixes), so real quote
    # characters are used via double-quoted patterns.
    if [ "${structural_applied}" = "false" ]; then

    # 1. Redact passwords (password:, passwd:, pwd: -- any format)
    if grep -qiE "(password|passwd|pwd)[\"']?[[:space:]]*[:=][[:space:]]*(\"[^\"]*\"?|'[^']*'?|[^\"'[:space:]]+)" "${temp_file}" 2>/dev/null; then
        sed -i -E \
            -e "s/(password|passwd|pwd)([\"']?)([[:space:]]*[:=][[:space:]]*)\"(([^\"\\\\]|\\\\.)*)\"/\1\2\3\"********\"/gI" \
            -e "s/(password|passwd|pwd)([\"']?)([[:space:]]*[:=][[:space:]]*)'((''|[^'])*)'/\1\2\3'********'/gI" \
            -e "s/(password|passwd|pwd)([\"']?)([[:space:]]*[:=][[:space:]]*)\"([^\"[:space:]]*)/\1\2\3\"********/gI" \
            -e "s/(password|passwd|pwd)([\"']?)([[:space:]]*[:=][[:space:]]*)'([^'[:space:]]*)/\1\2\3'********/gI" \
            -e "s/(password|passwd|pwd)([\"']?)([[:space:]]*[:=][[:space:]]*)([^\"'[:space:]][^[:space:]]*)/\1\2\3********/gI" \
            "${temp_file}"
        changes_made=true
    fi

    # 2. Redact long API keys and tokens (20+ chars, gate and sed share
    #    the same escape-aware expression so a quoted value with escaped
    #    quotes before the 20th character is both detected and masked;
    #    value class includes . + / = for JWT/base64 forms; a
    #    backslash-escaped quoted value (\"...\" -- JSON serialized
    #    inside a log line) has its own alternatives so the free-text
    #    path never masks less than the structural path)
    if grep -qiE "(api[_-]?key|apikey|token|bearer)([\"']?[[:space:]:=]+)(\\\\\"([^\"\\\\]|\\\\.){20,}\\\\\"?|\"([^\"\\\\]|\\\\.){20,}\"?|[A-Za-z0-9_.'+/=-]{20,})" "${temp_file}" 2>/dev/null; then
        sed -i -E \
            -e "s/(api[_-]?key|apikey|token|bearer)([\"']?)([[:space:]:=]+)\\\\\"(([^\"\\\\]|\\\\.){20,})\\\\\"/\\1\\2\\3\\\\\"[REDACTED]\\\\\"/gI" \
            -e "s/(api[_-]?key|apikey|token|bearer)([\"']?)([[:space:]:=]+)\\\\\"(([^\"\\\\]|\\\\.){20,})/\\1\\2\\3\\\\\"[REDACTED]/gI" \
            -e "s/(api[_-]?key|apikey|token|bearer)([\"']?)([[:space:]:=]+)\"(([^\"\\\\]|\\\\.){20,})\"/\\1\\2\\3\"[REDACTED]\"/gI" \
            -e "s/(api[_-]?key|apikey|token|bearer)([\"']?)([[:space:]:=]+)\"([^\"[:space:]]{20,})/\\1\\2\\3\"[REDACTED]/gI" \
            -e "s/(api[_-]?key|apikey|token|bearer)([\"']?)([[:space:]:=]+)[A-Za-z0-9_.'+/=-]{20,}/\\1\\2\\3[REDACTED]/gI" \
            "${temp_file}"
        changes_made=true
    fi

    # 3. Redact Authorization headers (any length; value class includes
    #    + / = so base64 tokens mask whole). Handles BOTH forms: with a
    #    Bearer prefix (preserved verbatim) and without one (Basic and
    #    raw credentials), matching the structural path's AUTH_NONBEARER
    #    rule -- including backslash-escaped embedded-JSON keys/values
    #    (\" absorbed greedily on both sides of the separator). The
    #    value is a space-separated run bounded by quotes, so an
    #    embedded JSON member after the credential survives.
    if grep -qiE "Authorization[\"'\\\\]?[[:space:]]*[:=]" "${temp_file}" 2>/dev/null; then
        sed -i -E "s#([Aa][Uu][Tt][Hh][Oo][Rr][Ii][Zz][Aa][Tt][Ii][Oo][Nn])([\"'\\\\]*[[:space:]]*[:=][[:space:]]*[\"'\\\\]*)([Bb][Ee][Aa][Rr][Ee][Rr][[:space:]]+)?([^\"'[:space:]][^\"'[:space:]]*([[:space:]]+[^\"'[:space:]]+)*)#\1\2\3[REDACTED]#g" "${temp_file}"
        changes_made=true
    fi

    # 4. Redact secret key literals (sk-proj-*, aws-key-*, user-key-*)
    if grep -qE '(sk-proj-|aws-key-|user-key-)[A-Za-z0-9_-]+' "${temp_file}" 2>/dev/null; then
        sed -i -E 's/(sk-proj-|aws-key-|user-key-)[A-Za-z0-9_-]+/\1[REDACTED]/g' "${temp_file}"
        changes_made=true
    fi

    # 4b. Redact token= patterns in logs. Case-insensitive and
    #     boundary-free so compound keys carrying real secrets are
    #     masked regardless of value length -- csrftoken=,
    #     accesstoken=, accessToken=, service_token=, TOKEN=,
    #     "accessToken": "..." -- while the one non-secret field name,
    #     automountServiceAccountToken (a Kubernetes ServiceAccount
    #     boolean), is protected by renaming it to an improbable marker
    #     around the masking and restoring it after (ERE has no
    #     lookbehind; a word boundary left accessToken= unmasked).
    #     Residual: collected data containing the literal marker string
    #     would be renamed on restore.
    sed -i -E "s/automountServiceAccountToken/__KUBERNAUT_MG_PROTECTED_AUTOMOUNT_SA__/g" "${temp_file}"
    if grep -qiE "token[\"']?[[:space:]]*[=:][[:space:]]*(\"[^\"]*\"?|'[^']*'?|[^\"'[:space:]]+)" "${temp_file}" 2>/dev/null; then
        sed -i -E \
            -e "s/(token)([\"']?)([[:space:]]*[=:][[:space:]]*)\"(([^\"\\\\]|\\\\.)*)\"/\1\2\3\"[REDACTED]\"/gI" \
            -e "s/(token)([\"']?)([[:space:]]*[=:][[:space:]]*)'((''|[^'])*)'/\1\2\3'[REDACTED]'/gI" \
            -e "s/(token)([\"']?)([[:space:]]*[=:][[:space:]]*)\"([^\"[:space:]]*)/\1\2\3\"[REDACTED]/gI" \
            -e "s/(token)([\"']?)([[:space:]]*[=:][[:space:]]*)'([^'[:space:]]*)/\1\2\3'[REDACTED]/gI" \
            -e "s/(token)([\"']?)([[:space:]]*[=:][[:space:]]*)([^\"'[:space:]][^[:space:]]*)/\1\2\3[REDACTED]/gI" \
            "${temp_file}"
        changes_made=true
    fi
    sed -i -E "s/__KUBERNAUT_MG_PROTECTED_AUTOMOUNT_SA__/automountServiceAccountToken/g" "${temp_file}"

    # 5. Redact email addresses (PII) - replace entire email with @[REDACTED]
    if grep -qE '[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Z|a-z]{2,}' "${temp_file}" 2>/dev/null; then
        sed -i -E 's/[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Z|a-z]{2,}/@[REDACTED]/g' "${temp_file}"
        changes_made=true
    fi

    # 6. Redact connection strings with credentials. The password group
    #    matches @-containing passwords up to the FINAL @ delimiter
    #    (greedy repetition), and the scheme set matches the structural
    #    pass (redis/amqp included) so the free-text fallback never
    #    masks less than the path it replaced.
    if grep -qE '(postgresql|postgres|mysql|mongodb|redis|amqp)://[^:/@[:space:]]+:[^@[:space:]]+@' "${temp_file}" 2>/dev/null; then
        sed -i -E 's#(postgresql|postgres|mysql|mongodb|redis|amqp)://([^:/@[:space:]]+):([^@[:space:]]+(@[^@[:space:]]+)*)@#\1://[REDACTED]:[REDACTED]@#g' "${temp_file}"
        changes_made=true
    fi

    # 7. Redact base64 values in Kubernetes Secrets (data: field)
    if grep -q "kind: Secret" "${temp_file}" 2>/dev/null; then
        if grep -qE '^[[:space:]]+(username|password|token|api[_-]?(key|token)|tls\.(key|crt)):[[:space:]]+[A-Za-z0-9+/]' "${temp_file}" 2>/dev/null; then
            sed -i -E 's/^([[:space:]]+(username|password|token|api[_-]?(key|token)|tls\.(key|crt)):[[:space:]]+)[A-Za-z0-9+/=.]+$/\1[REDACTED-BASE64]/g' "${temp_file}"
            changes_made=true
        fi
    fi

    # 8. Redact TLS private keys
    if grep -q "BEGIN PRIVATE KEY" "${temp_file}" 2>/dev/null || grep -q "BEGIN RSA PRIVATE KEY" "${temp_file}" 2>/dev/null; then
        sed -i '/-----BEGIN.*PRIVATE KEY-----/,/-----END.*PRIVATE KEY-----/c\
-----BEGIN PRIVATE KEY-----\
[REDACTED-PRIVATE-KEY]\
-----END PRIVATE KEY-----' "${temp_file}"
        changes_made=true
    fi

    # 9. Redact environment variable secrets (DB_PASSWORD, etc.) --
    #    case-insensitive so lowercase variants are masked, not just detected
    if grep -qiE "(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)[\"']?[[:space:]]*[:=][[:space:]]*(\"[^\"]*\"?|'[^']*'?|[^\"'[:space:]]+)" "${temp_file}" 2>/dev/null; then
        sed -i -E \
            -e "s/(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)([\"']?)([[:space:]]*[:=][[:space:]]*)\"(([^\"\\\\]|\\\\.)*)\"/\1\2\3\"********\"/gI" \
            -e "s/(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)([\"']?)([[:space:]]*[:=][[:space:]]*)'((''|[^'])*)'/\1\2\3'********'/gI" \
            -e "s/(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)([\"']?)([[:space:]]*[:=][[:space:]]*)\"([^\"[:space:]]*)/\1\2\3\"********/gI" \
            -e "s/(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)([\"']?)([[:space:]]*[:=][[:space:]]*)'([^'[:space:]]*)/\1\2\3'********/gI" \
            -e "s/(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)([\"']?)([[:space:]]*[:=][[:space:]]*)([^\"'[:space:]][^[:space:]]*)/\1\2\3********/gI" \
            "${temp_file}"
        changes_made=true
    fi

    # 9b. Redact value: fields in YAML after password/secret parameter names
    if grep -qiE '(PASSWORD|SECRET|KEY|TOKEN)' "${temp_file}" 2>/dev/null; then
        sed -i -E \
            -e "s/(value:[[:space:]]*\")(([^\"\\\\]|\\\\.)*)(\")/\1********\4/g" \
            -e "s/(value:[[:space:]]*)'((''|[^'])*)'/\1'********'/g" \
            "${temp_file}"
        changes_made=true
    fi

    fi # end free-text rules (only when the structural pass did not run)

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
# CodeRabbit r4989011477: both temp list files are registered for EXIT
# cleanup at allocation time -- sanitize_file's fail-closed exits and
# sweep-removal failures previously leaked them into /tmp.
DISCOVERY_LIST_FILE=$(mktemp)
trap 'rm -f "${DISCOVERY_LIST_FILE:-}" "${LEFTOVER_LIST_FILE:-}"' EXIT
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
Structured documents (*.json, *.yaml, *.yml) -- structural redaction
(redact_struct.py: python3 + PyYAML parser):
  1. Complete values under sensitive keys (password/passwd/pwd/secret ->
     ********, token/apiKey/authorization -> [REDACTED]), including
     nested objects, arrays and JSON-key forms
  2. Content patterns inside string values: connection strings with
     credentials, secret key literals (sk-proj-*, aws-key-*),
     Authorization Bearer headers, password=/token= assignments, PII
     email addresses, TLS private keys
  3. Kubernetes Secret data:/stringData: values -> [REDACTED-BASE64]
  4. Preserved verbatim: automountServiceAccountToken,
     password_validation_failures, token_expiration_time
  5. Unparseable files fall back to the free-text rules below

Free text (*.log, *.txt, unparseable files) -- regex rules:
  6. Passwords (password:, passwd:, pwd:) -- including quoted and
     JSON-key forms; values mask through their closing quote
  7. API keys and tokens 20+ chars (apiKey:, token:, Bearer)
  8. Authorization: Bearer <token> (any length)
  9. Secret key literals (sk-proj-*, aws-key-*, user-key-*)
  10. token= / Token: log forms of ANY length, incl. compound keys
      (csrftoken=, accessToken=, service_token=);
      automountServiceAccountToken preserved
  11. Email addresses (PII - replaced with @[REDACTED])
  12. Database connection strings (credentials redacted)
  13. Kubernetes Secret base64 values (data: fields)
  14. TLS private keys (-----BEGIN PRIVATE KEY-----)
  15. Environment variable secrets (DB_PASSWORD, AWS_SECRET_KEY, etc.)
  16. value: fields in YAML after password/secret parameter names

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
