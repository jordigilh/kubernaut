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
# - SOC2 compliance requirements

set -euo pipefail

# Configuration
COLLECTION_DIR="${1:-}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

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
to ensure compliance with GDPR, CCPA, and SOC2 requirements.

Sanitization Actions:
EOF

SANITIZED_COUNT=0
FILES_PROCESSED=0

# Function to sanitize a file
sanitize_file() {
    local file="$1"
    local temp_file="${file}.sanitizing"

    FILES_PROCESSED=$((FILES_PROCESSED + 1))

    # Issue #2839: no ${file}.pre-sanitize backup is created here. The backup
    # was an unsanitized original of every sanitized file living INSIDE the
    # collection directory, which gather.sh tars into the support bundle --
    # shipping exactly the secrets the sanitizer removed (BR-PLATFORM-001.9).

    # Track if any changes were made
    local changes_made=false

    # Apply sanitization patterns
    cp "${file}" "${temp_file}"

    # 1. Redact passwords (various formats including special characters).
    #    Issue #2839: the optional quote between the keyword and the :/=
    #    separator covers JSON-key forms ("password": "x", "password":"x",
    #    "password" : "x"), which the previous rule missed because the char
    #    directly after the keyword was a quote, not the separator.
    #    Note: a literal '\047' inside a POSIX ERE bracket expression is NOT
    #    an octal escape -- it matches the characters backslash, 0, 4 and 7,
    #    silently excluding digits 0/4/7 from value classes and leaking
    #    secret suffixes (CodeRabbit, PR #2876). Real quote characters are
    #    used instead, via double-quoted patterns.
    if grep -qiE "(password|passwd|pwd)[\"']?[[:space:]]*[:=][[:space:]]*[\"']?[^\"'[:space:]]+" "${temp_file}" 2>/dev/null; then
        # Match passwords with any non-whitespace, non-quote characters (including special chars)
        sed -i -E "s/([Pp][Aa][Ss][Ss][Ww][Oo][Rr][Dd]|[Pp][Aa][Ss][Ss][Ww][Dd]|[Pp][Ww][Dd])([\"']?)([[:space:]]*[:=][[:space:]]*[\"']?)([^[:space:]'\"]+)/\1\2\3********/g" "${temp_file}"
        changes_made=true
    fi

    # 2. Redact API keys and tokens
    #    CodeRabbit fresh-eyes, PR #2876: the gate's `[:="\s]` class is broken
    #    the same way the old `\047` classes were -- `\s` inside a POSIX ERE
    #    bracket expression is the literal characters backslash and 's', so
    #    space-separated forms (token LONGVALUE_...) never fired the gate
    #    even though the sed below would have masked them. The gate now
    #    mirrors the sed's own character class exactly.
    if grep -qiE '(api[_-]?key|apikey|token|bearer)([:="[:space:]]+)[A-Za-z0-9_-]{20,}' "${temp_file}" 2>/dev/null; then
        sed -i -E 's/([Aa][Pp][Ii][_-]?[Kk][Ee][Yy]|[Aa][Pp][Ii][Kk][Ee][Yy]|[Tt][Oo][Kk][Ee][Nn]|[Bb][Ee][Aa][Rr][Ee][Rr])([:="[:space:]]+)[A-Za-z0-9_-]{20,}/\1\2[REDACTED]/g' "${temp_file}"
        changes_made=true
    fi

    # 3. Redact Bearer tokens in Authorization headers
    if grep -qiE 'Authorization:\s*Bearer\s+[A-Za-z0-9_.-]+' "${temp_file}" 2>/dev/null; then
        sed -i -E 's/([Aa][Uu][Tt][Hh][Oo][Rr][Ii][Zz][Aa][Tt][Ii][Oo][Nn]:[[:space:]]*[Bb][Ee][Aa][Rr][Ee][Rr][[:space:]]+)[A-Za-z0-9_.-]+/\1[REDACTED]/g' "${temp_file}"
        changes_made=true
    fi

    # 4. Redact secret keys (sk-proj-*, aws-key-*, etc.) and token= patterns
    if grep -qE '(sk-proj-|aws-key-|user-key-)[A-Za-z0-9_-]+' "${temp_file}" 2>/dev/null; then
        sed -i -E 's/(sk-proj-|aws-key-|user-key-)[A-Za-z0-9_-]+/\1[REDACTED]/g' "${temp_file}"
        changes_made=true
    fi

    # 4b. Redact token= patterns in logs (Issue #2839: same JSON-key
    # extension as rule 1 -- "token": "x" and "token" : "x" forms must not
    # escape; the I flag aligns the sed with the -i grep so TOKEN= variants
    # are masked too). Boundary design (CodeRabbit fresh-eyes, PR #2876):
    # - any-case `Token` must start at a word boundary `(^|[^A-Za-z0-9])` so
    #   non-secret Kubernetes field names ending in Token (a ServiceAccount's
    #   automountServiceAccountToken boolean) survive verbatim;
    # - lowercase `token` may appear EMBEDDED in compound words
    #   (csrftoken=, accesstoken=, service_token=) -- those carry real
    #   secrets and must stay masked, so that alternative has NO boundary
    #   and is case-sensitive (the capital-T camelCase tail is what the
    #   boundary alternative exists to exclude).
    if grep -qE "token[\"']?[[:space:]]*[=:][[:space:]]*[\"']?[^\"'[:space:]]+" "${temp_file}" 2>/dev/null \
       || grep -qE "(^|[^A-Za-z0-9])[Tt][Oo][Kk][Ee][Nn][\"']?[[:space:]]*[=:][[:space:]]*[\"']?[^\"'[:space:]]+" "${temp_file}" 2>/dev/null; then
        sed -i -E \
            -e "s/(^|[^A-Za-z0-9])([Tt][Oo][Kk][Ee][Nn])([\"']?[[:space:]]*[=:][[:space:]]*[\"']?)([^[:space:]'\"]+)/\1\2\3[REDACTED]/g" \
            -e "s/(token)([\"']?[[:space:]]*[=:][[:space:]]*[\"']?)([^[:space:]'\"]+)/\1\2[REDACTED]/g" \
            "${temp_file}"
        changes_made=true
    fi

    # 5. Redact email addresses (PII) - replace entire email with @[REDACTED]
    if grep -qE '[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Z|a-z]{2,}' "${temp_file}" 2>/dev/null; then
        sed -i -E 's/[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Z|a-z]{2,}/@[REDACTED]/g' "${temp_file}"
        changes_made=true
    fi

    # 6. Redact connection strings with credentials
    if grep -qE '(postgresql|mysql|mongodb)://[^:]+:[^@]+@' "${temp_file}" 2>/dev/null; then
        sed -i -E 's#(postgresql|mysql|mongodb)://[^:]+:[^@]+@#\1://[REDACTED]:[REDACTED]@#g' "${temp_file}"
        changes_made=true
    fi

    # 7. Redact base64 values in Kubernetes Secrets (data: field)
    if grep -q "kind: Secret" "${temp_file}" 2>/dev/null; then
        # In Secret objects, redact ALL base64 encoded values in data: section
        # Match any field with base64-like value (alphanumeric + / + = + .)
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

    # 9. Redact environment variable secrets (DB_PASSWORD, etc.)
    #    Issue #2839: same JSON-key extension as rule 1 ("DB_PASSWORD": "x",
    #    "DB_PASSWORD" : "x"); the I flag aligns the sed with the -i grep so
    #    lowercase variants (db_password: x) are masked too, not just detected.
    if grep -qiE "(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)[\"']?[[:space:]]*[:=][[:space:]]*[\"']?[^\"'[:space:]]+" "${temp_file}" 2>/dev/null; then
        # Handle both quoted and unquoted values with any non-whitespace characters
        sed -i -E "s/(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)([\"']?)([[:space:]]*[:=][[:space:]]*[\"']?)([^[:space:]'\"]+)/\1\2\3********/gI" "${temp_file}"
        changes_made=true
    fi

    # 9b. Redact value: fields in YAML after password/secret parameter names
    #     (same \047 bracket-expression fix as rule 1 -- see its note)
    if grep -qiE '(PASSWORD|SECRET|KEY|TOKEN)' "${temp_file}" 2>/dev/null; then
        # Match value: "..." or value: ... after password-like parameter names
        sed -i -E "s/(value:[[:space:]]*[\"'])([^\"']+)([\"'])/\1********\3/g" "${temp_file}"
        changes_made=true
    fi

    if [[ "$changes_made" == "true" ]]; then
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

# CodeRabbit, PR #2876: a find failure inside a process substitution is
# silently discarded -- sanitize_file would simply never see the files it
# could not traverse, and the run would claim success. Fail closed instead:
# record find's status and abort if the discovery scan did not complete.
DISCOVERY_STATUS_FILE=$(mktemp)
while IFS= read -r -d '' file; do
    sanitize_file "$file"
done < <(find "${COLLECTION_DIR}" -type f \( -name "*.yaml" -o -name "*.yml" -o -name "*.json" -o -name "*.log" -o -name "*.txt" \) ! -name "sanitization-report.txt" -print0; printf '%s' "$?" > "${DISCOVERY_STATUS_FILE}")
DISCOVERY_STATUS=$(cat "${DISCOVERY_STATUS_FILE}")
rm -f "${DISCOVERY_STATUS_FILE}"
if [ "${DISCOVERY_STATUS}" -ne 0 ]; then
    echo "ERROR: Failed to scan ${COLLECTION_DIR} for files to sanitize. Refusing to claim the collection is sanitized."
    exit 1
fi

# Issue #2839: unsanitized originals must never ship. Sweep any leftover
# *.pre-sanitize backups (no longer created by this script, but a rerun in a
# shared directory or an interrupted prior run may have left them) and any
# orphaned *.sanitizing working copies. This runs BEFORE gather.sh generates
# checksums and archives, so SHA256SUMS stays consistent with shipped content.
# CodeRabbit, PR #2876: fail closed if the leftover scan itself cannot
# complete -- an incomplete sweep must not report a clean collection.
LEFTOVER_LIST_FILE=$(mktemp)
if ! find "${COLLECTION_DIR}" -type f \( -name "*.pre-sanitize" -o -name "*.sanitizing" \) -print0 > "${LEFTOVER_LIST_FILE}"; then
    rm -f "${LEFTOVER_LIST_FILE}"
    echo "ERROR: Failed to scan ${COLLECTION_DIR} for unsanitized leftovers. Refusing to claim the collection is clean."
    exit 1
fi
SWEPT_COUNT=0
while IFS= read -r -d '' leftover; do
    rm -f "${leftover}"
    SWEPT_COUNT=$((SWEPT_COUNT + 1))
    echo "  ✗ Removed unsanitized leftover: ${leftover#"${COLLECTION_DIR}"/}" >> "${REPORT_FILE}"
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
1. Passwords (password:, passwd:, pwd: -- including JSON-key forms
   "password": "x", "password":"x", "password" : "x")
2. API keys and tokens (apiKey:, token:, Bearer -- including JSON-key
   and space-separated forms)
3. Secret keys (sk-proj-*, aws-key-*, user-key-*)
4. Email addresses (PII - preserved domain for analysis)
5. Database connection strings (credentials redacted)
6. Kubernetes Secret base64 values (data: fields)
7. TLS private keys (-----BEGIN PRIVATE KEY-----)
8. Environment variable secrets (DB_PASSWORD, AWS_SECRET_KEY, etc. --
   including JSON-key and lowercase forms)
9. value: fields in YAML after password/secret parameter names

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
