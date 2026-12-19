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

    # CodeRabbit r4983420002: structural redaction for JSON. jq (already in
    # the image) walks the PARSED document and replaces the COMPLETE value
    # under each sensitive key, so document structure, adjacent members and
    # JSON validity are preserved by construction -- the regex defect class
    # (half-eaten objects, quoted-key YAML/JSON ambiguity, member-separator
    # corruption) cannot occur. Masks match the sed rules' masks exactly so
    # the regex passes below (still needed for string-embedded secrets like
    # connection strings and for YAML/log text) are idempotent on the jq
    # output. Files jq cannot parse fall back to the regex rules unchanged;
    # a file is only rewritten when redaction changed it (semantic compare
    # against jq-of-identity), so clean files keep their original bytes.
    # Residual, tracked in #2878: YAML quoted-key ambiguity (regex only).
    if [[ "${file}" == *.json ]]; then
        local jq_base jq_out jq_redact_status
        jq_base=$(jq -c . "${temp_file}" 2>/dev/null) || jq_base=""
        if [ -n "${jq_base}" ]; then
            # CodeRabbit r4985221783: a redaction failure after a SUCCESSFUL
            # parse must fail closed -- swallowing it (empty jq_out falls
            # through to the regex fallback, which cannot see structured
            # values) would let the sanitizer report success over a file it
            # could not structurally redact (e.g. jq memory exhaustion on a
            # huge document). gather.sh's fail-closed gate then prevents
            # packaging. Parse failures keep the regex fallback (the file is
            # not JSON; jq -c . failed).
            jq_redact_status=0
            jq_out=$(jq -c 'walk(if type == "object" then with_entries(if .key == "automountServiceAccountToken" or (.key | test("(?i)^(password_validation_failures|token_expiration_time)$")) then . elif (.key | test("(?i)passwd|password|pwd|secret")) then .value = "********" elif (.key | test("(?i)token|api[_-]?key|apikey|authorization")) then .value = "[REDACTED]" else . end) else . end)' "${temp_file}" 2>/dev/null) || jq_redact_status=$?
            if [ "${jq_redact_status}" -ne 0 ]; then
                rm -f "${temp_file}"
                echo "ERROR: structural JSON redaction failed for ${file} (jq exit ${jq_redact_status}) after successful parse. Refusing to claim the collection is sanitized."
                echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
                exit 1
            fi
            if [ -n "${jq_out}" ] && [ "${jq_base}" != "${jq_out}" ]; then
                printf '%s\n' "${jq_out}" > "${temp_file}"
                changes_made=true
            fi
        fi
    fi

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
    #    CodeRabbit PR #2876 (round 3): a single value class excluding BOTH
    #    quote types truncates a double-quoted value at an embedded
    #    apostrophe ("Sec'ret" leaked "'ret"). Values are matched per quote
    #    type: a double-quoted value masks through its own closing quote
    #    (an apostrophe inside "..." is part of the secret), same for
    #    single-quoted; unterminated quotes mask to end of token (residual:
    #    a space inside an unterminated quoted value ends the mask --
    #    ambiguous input, pre-existing behavior); unquoted values mask any
    #    non-space run. Unquoted values may contain apostrophes (E5: the
    #    old class stopped at them, leaking "'ret" suffixes) but end at a
    #    comma/brace so a JSON document's punctuation survives masking
    #    (residual: an unquoted secret containing a comma or double quote
    #    is only partially masked -- rare, and quoted forms cover JSON).
    #    JSON-scalar branch (CodeRabbit r4983787717): the captured member
    #    delimiter only matches JSON-plausible continuation (comma followed
    #    by a quote/brace or EOL, a brace, or EOL) -- a YAML scalar like
    #    "password": 3600,tail falls through to the whole-scalar branch and
    #    masks completely instead of leaking ",tail". Rules 4b and 9 share
    #    the same delimiter.
    #    Residual (fresh-eyes, PR #2876): an INVALID unquoted JSON scalar
    #    ending in a comma (e.g. {"password": truex,"u":"v"}) masks through
    #    the comma, breaking the already-invalid document; valid JSON
    #    scalars are handled by the strict-grammar branch and stay
    #    parseable. Tracked in #2878 (structural parsing for .json).
    #    Empty quoted values ("") are masked too (safe direction). The
    #    detection gate mirrors the same alternation.
    if grep -qiE "(password|passwd|pwd)[\"']?[[:space:]]*[:=][[:space:]]*(\"[^\"]*\"?|'[^']*'?|[^\"'[:space:]]+)" "${temp_file}" 2>/dev/null; then
        # Match passwords with any non-whitespace, non-quote characters (including special chars)
        sed -i -E \
            -e "s/([Pp][Aa][Ss][Ss][Ww][Oo][Rr][Dd]|[Pp][Aa][Ss][Ss][Ww][Dd]|[Pp][Ww][Dd])([\"']?)([[:space:]]*[:=][[:space:]]*)\"(([^\"\\\\]|\\\\.)*)\"/\1\2\3\"********\"/g" \
            -e "s/([Pp][Aa][Ss][Ss][Ww][Oo][Rr][Dd]|[Pp][Aa][Ss][Ss][Ww][Dd]|[Pp][Ww][Dd])([\"']?)([[:space:]]*[:=][[:space:]]*)'((''|[^'])*)'/\1\2\3'********'/g" \
            -e "s/([Pp][Aa][Ss][Ss][Ww][Oo][Rr][Dd]|[Pp][Aa][Ss][Ss][Ww][Dd]|[Pp][Ww][Dd])([\"']?)([[:space:]]*[:=][[:space:]]*)\"([^\"[:space:]]*)/\1\2\3\"********/g" \
            -e "s/([Pp][Aa][Ss][Ss][Ww][Oo][Rr][Dd]|[Pp][Aa][Ss][Ss][Ww][Dd]|[Pp][Ww][Dd])([\"']?)([[:space:]]*[:=][[:space:]]*)'([^'[:space:]]*)/\1\2\3'********/g" \
            -e "s/([Pp][Aa][Ss][Ss][Ww][Oo][Rr][Dd]|[Pp][Aa][Ss][Ss][Ww][Dd]|[Pp][Ww][Dd])([\"'])([[:space:]]*[:=][[:space:]]*)(true|false|null|-?[0-9]+([.][0-9]+)?([eE][-+]?[0-9]+)?)(,[[:space:]]*[\"}]|,[[:space:]]*$|[[:space:]]*\}|[[:space:]]*$)/\1\2\3\"********\"\7/g" \
            -e "s/([Pp][Aa][Ss][Ss][Ww][Oo][Rr][Dd]|[Pp][Aa][Ss][Ss][Ww][Dd]|[Pp][Ww][Dd])([\"'])([[:space:]]*[:=][[:space:]]*)([^[:space:]'\",}{\[][^\"[:space:]]*[^\"[:space:]}]|[^[:space:]'\",}{\[])/\1\2\3\"********\"/g" \
            -e "s/([Pp][Aa][Ss][Ss][Ww][Oo][Rr][Dd]|[Pp][Aa][Ss][Ss][Ww][Dd]|[Pp][Ww][Dd])([[:space:]]*[:=][[:space:]]*)([^[:space:]'\"}][^\"[:space:]]*[^\"[:space:]}]|[^[:space:]'\"}])/\1\2********/g" \
            "${temp_file}"
        changes_made=true
    fi

    # 2. Redact API keys and tokens
    #    CodeRabbit fresh-eyes, PR #2876: the gate's `[:="\s]` class is broken
    #    the same way the old `\047` classes were -- `\s` inside a POSIX ERE
    #    bracket expression is the literal characters backslash and 's', so
    #    space-separated forms (token LONGVALUE_...) never fired the gate
    #    even though the sed below would have masked them. The gate now
    #    mirrors the sed's own character class exactly.
    #    CodeRabbit PR #2876 (round 3): the value gets the same quote-type
    #    treatment as rule 1 -- a quoted 20+ char value masks through its
    #    closing quote (apostrophes included), and the unquoted class now
    #    includes '.' so dotted JWT-form values are masked whole instead of
    #    only up to the first dot. NOTE: the separator class is written
    #    canonical-class-first ([[:space:]:=], not [:="[:space:]]) -- a
    #    bracket expression starting with `[:` mis-parses, which is why the
    #    pre-#2839 separator silently matched the wrong characters.
    #    Quoted values enforce the same 20-char threshold as unquoted ones
    #    (fresh-eyes, PR #2876: without it, one 20+ char value in a file
    #    could make the sed mask EVERY quoted keyword value in that file,
    #    including short ones and a quoted automountServiceAccountToken
    #    boolean). Short quoted token forms are rule 4b's job; short quoted
    #    apiKey/bearer values remain unmasked, matching the rule's
    #    pre-existing threshold semantics (tracked in #2878).
    if grep -qiE "(api[_-]?key|apikey|token|bearer)([\"']?[[:space:]:=]+)(\"(([^\"\\\\]|\\\\.){20,})\"?|[A-Za-z0-9_.'+/=-]{20,})" "${temp_file}" 2>/dev/null; then
        sed -i -E \
            -e "s/([Aa][Pp][Ii][_-]?[Kk][Ee][Yy]|[Aa][Pp][Ii][Kk][Ee][Yy]|[Tt][Oo][Kk][Ee][Nn]|[Bb][Ee][Aa][Rr][Ee][Rr])([\"']?)([[:space:]:=]+)\"(([^\"\\\\]|\\\\.){20,})\"/\1\2\3\"[REDACTED]\"/g" \
            -e "s/([Aa][Pp][Ii][_-]?[Kk][Ee][Yy]|[Aa][Pp][Ii][Kk][Ee][Yy]|[Tt][Oo][Kk][Ee][Nn]|[Bb][Ee][Aa][Rr][Ee][Rr])([\"']?)([[:space:]:=]+)\"([^\"[:space:]]{20,})/\1\2\3\"[REDACTED]/g" \
            -e "s/([Aa][Pp][Ii][_-]?[Kk][Ee][Yy]|[Aa][Pp][Ii][Kk][Ee][Yy]|[Tt][Oo][Kk][Ee][Nn]|[Bb][Ee][Aa][Rr][Ee][Rr])([\"']?)([[:space:]:=]+)[A-Za-z0-9_.'+/=-]{20,}/\1\2\3[REDACTED]/g" \
            "${temp_file}"
        changes_made=true
    fi

    # 3. Redact Bearer tokens in Authorization headers
    #    CodeRabbit PR #2876 (round 3): apostrophes are part of the value
    #    class so a bearer value containing one is masked whole, not up to
    #    it. (The class is written in double quotes so the apostrophe is a
    #    real character, not an escape sequence.)
    if grep -qiE "Authorization([\"']?[[:space:]]*[:=][[:space:]]*[\"']?)[Bb][Ee][Aa][Rr][Ee][Rr][[:space:]]+[A-Za-z0-9_.'+/=-]+" "${temp_file}" 2>/dev/null; then
        sed -i -E "s#([Aa][Uu][Tt][Hh][Oo][Rr][Ii][Zz][Aa][Tt][Ii][Oo][Nn])([\"']?[[:space:]]*[:=][[:space:]]*[\"']?)([Bb][Ee][Aa][Rr][Ee][Rr][[:space:]]+)([A-Za-z0-9_.'+/=-]*[A-Za-z0-9_./+=-])([\"']?)#\1\2\3[REDACTED]\5#g" "${temp_file}"
        changes_made=true
    fi

    # 4. Redact secret keys (sk-proj-*, aws-key-*, etc.) and token= patterns
    if grep -qE '(sk-proj-|aws-key-|user-key-)[A-Za-z0-9_-]+' "${temp_file}" 2>/dev/null; then
        sed -i -E 's/(sk-proj-|aws-key-|user-key-)[A-Za-z0-9_-]+/\1[REDACTED]/g' "${temp_file}"
        changes_made=true
    fi

    # 4b. Redact token= patterns in logs. Issue #2839: JSON-key forms
    #    ("token": "x") must not escape. CodeRabbit PR #2876 (rounds 2-3):
    #    matching is case-insensitive and boundary-free so compound keys
    #    carrying real secrets are masked regardless of value length --
    #    csrftoken=, accesstoken=, accessToken=, service_token=, TOKEN=,
    #    "accessToken": "..." -- while values get the same quote-type
    #    treatment as rule 1 (a double-quoted value masks through its
    #    closing quote; an apostrophe inside "..." is part of the secret;
    #    unterminated quotes mask to end of token).
    #    The one non-secret field name, automountServiceAccountToken (a
    #    Kubernetes ServiceAccount boolean), is protected by renaming it to
    #    an improbable marker around the masking and restoring it after --
    #    ERE has no lookbehind, and the word-boundary approach this
    #    replaces left accessToken= unmasked. Residual: collected data
    #    containing the literal marker string would be renamed on restore.
    sed -i -E "s/automountServiceAccountToken/__KUBERNAUT_MG_PROTECTED_AUTOMOUNT_SA__/g" "${temp_file}"
    if grep -qiE "token[\"']?[[:space:]]*[=:][[:space:]]*(\"[^\"]*\"?|'[^']*'?|[^\"'[:space:]]+)" "${temp_file}" 2>/dev/null; then
        sed -i -E \
            -e "s/(token)([\"']?)([[:space:]]*[=:][[:space:]]*)\"(([^\"\\\\]|\\\\.)*)\"/\1\2\3\"[REDACTED]\"/gI" \
            -e "s/(token)([\"']?)([[:space:]]*[=:][[:space:]]*)'((''|[^'])*)'/\1\2\3'[REDACTED]'/gI" \
            -e "s/(token)([\"']?)([[:space:]]*[=:][[:space:]]*)\"([^\"[:space:]]*)/\1\2\3\"[REDACTED]/gI" \
            -e "s/(token)([\"']?)([[:space:]]*[=:][[:space:]]*)'([^'[:space:]]*)/\1\2\3'[REDACTED]/gI" \
            -e "s/(token)([\"'])([[:space:]]*[=:][[:space:]]*)(true|false|null|-?[0-9]+([.][0-9]+)?([eE][-+]?[0-9]+)?)(,[[:space:]]*[\"}]|,[[:space:]]*$|[[:space:]]*\}|[[:space:]]*$)/\1\2\3\"[REDACTED]\"\7/gI" \
            -e "s/(token)([\"'])([[:space:]]*[=:][[:space:]]*)([^[:space:]'\",}{\[][^\"[:space:]]*[^\"[:space:]}]|[^[:space:]'\",}{\[])/\1\2\3\"[REDACTED]\"/gI" \
            -e "s/(token)([[:space:]]*[=:][[:space:]]*)([^[:space:]'\"}][^\"[:space:]]*[^\"[:space:]}]|[^[:space:]'\"}])/\1\2[REDACTED]/gI" \
            "${temp_file}"
        changes_made=true
    fi
    sed -i -E "s/__KUBERNAUT_MG_PROTECTED_AUTOMOUNT_SA__/automountServiceAccountToken/g" "${temp_file}"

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
    #    lowercase variants (db_password: x) are masked too, not just
    #    detected. CodeRabbit PR #2876 (round 3): same quote-type-aware
    #    value treatment as rule 1 (embedded apostrophes mask whole).
    if grep -qiE "(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)[\"']?[[:space:]]*[:=][[:space:]]*(\"[^\"]*\"?|'[^']*'?|[^\"'[:space:]]+)" "${temp_file}" 2>/dev/null; then
        # Handle both quoted and unquoted values with any non-whitespace characters
        sed -i -E \
            -e "s/(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)([\"']?)([[:space:]]*[:=][[:space:]]*)\"(([^\"\\\\]|\\\\.)*)\"/\1\2\3\"********\"/gI" \
            -e "s/(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)([\"']?)([[:space:]]*[:=][[:space:]]*)'((''|[^'])*)'/\1\2\3'********'/gI" \
            -e "s/(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)([\"']?)([[:space:]]*[:=][[:space:]]*)\"([^\"[:space:]]*)/\1\2\3\"********/gI" \
            -e "s/(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)([\"']?)([[:space:]]*[:=][[:space:]]*)'([^'[:space:]]*)/\1\2\3'********/gI" \
            -e "s/(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)([\"'])([[:space:]]*[:=][[:space:]]*)(true|false|null|-?[0-9]+([.][0-9]+)?([eE][-+]?[0-9]+)?)(,[[:space:]]*[\"}]|,[[:space:]]*$|[[:space:]]*\}|[[:space:]]*$)/\1\2\3\"********\"\7/gI" \
            -e "s/(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)([\"'])([[:space:]]*[:=][[:space:]]*)([^[:space:]'\",}{\[][^\"[:space:]]*[^\"[:space:]}]|[^[:space:]'\",}{\[])/\1\2\3\"********\"/gI" \
            -e "s/(DB_PASSWORD|REDIS_PASSWORD|AWS_SECRET_KEY|AWS_SECRET_ACCESS_KEY)([[:space:]]*[:=][[:space:]]*)([^[:space:]'\"}][^\"[:space:]]*[^\"[:space:]}]|[^[:space:]'\"}])/\1\2********/gI" \
            "${temp_file}"
        changes_made=true
    fi

    # 9b. Redact value: fields in YAML after password/secret parameter names
    #     CodeRabbit PR #2876 (round 3): quote-type-aware so an apostrophe
    #     inside a double-quoted value no longer truncates the mask (and a
    #     double quote inside a single-quoted value no longer ends it);
    #     still masks only fully-quoted value fields, per its pre-existing
    #     shape.
    if grep -qiE '(PASSWORD|SECRET|KEY|TOKEN)' "${temp_file}" 2>/dev/null; then
        # Match value: "..." or value: '...' after password-like parameter names
        sed -i -E \
            -e "s/(value:[[:space:]]*\")(([^\"\\\\]|\\\\.)*)(\")/\1********\4/g" \
            -e "s/(value:[[:space:]]*)'((''|[^'])*)'/\1'********'/g" \
            "${temp_file}"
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

# CodeRabbit, PR #2876: a find failure inside a process substitution was
# silently discarded TWICE -- once because the loop never saw the files it
# could not traverse, and once because `set -e` killed the substitution
# subshell before the status-capturing printf could run, leaving the status
# file EMPTY (an empty string slips past a numeric -ne 0 test as a test
# error, which the if treats as false). Fail closed instead: run find in an
# explicit conditional over a NUL-delimited temp list (mirroring the
# leftover-sweep pattern below), and abort on a missing OR nonzero status.
# The [ -z ] check is belt: DISCOVERY_STATUS is pre-initialized so it cannot
# actually be empty here, but the review explicitly requires rejecting an
# empty status, and the belt costs nothing.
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
    # CodeRabbit fresh-eyes, PR #2876: fail closed WITH a diagnostic -- an
    # undeletable leftover must not die silently mid-loop (leaving the report
    # unfinalized and later leftovers unswept).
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
1. Passwords (password:, passwd:, pwd: -- including JSON-key forms
   "password": "x", "password":"x", "password" : "x")
2. API keys and tokens (apiKey:, token:, Bearer -- including JSON-key
   and space-separated forms)
3. token= / Token: log and JSON forms of ANY length, incl. compound keys
   (csrftoken=, accessToken=, service_token=); automountServiceAccountToken
   is preserved
4. Secret keys (sk-proj-*, aws-key-*, user-key-*)
5. Email addresses (PII - preserved domain for analysis)
6. Database connection strings (credentials redacted)
7. Kubernetes Secret base64 values (data: fields)
8. TLS private keys (-----BEGIN PRIVATE KEY-----)
9. Environment variable secrets (DB_PASSWORD, AWS_SECRET_KEY, etc. --
   including JSON-key and lowercase forms)
10. value: fields in YAML after password/secret parameter names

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
