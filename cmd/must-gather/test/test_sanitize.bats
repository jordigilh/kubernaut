#!/usr/bin/env bats
# Kubernaut Must-Gather - Sanitization Tests
# BR-PLATFORM-001.9: Sensitive data is protected in diagnostic collections

load helpers

setup() {
    setup_test_environment
    export SCRIPT_DIR="${MUST_GATHER_ROOT}"
}

teardown() {
    teardown_test_environment
}

# ========================================
# Business Outcome: GDPR/CCPA Compliance
# ========================================

@test "BR-PLATFORM-001.9: Support engineer cannot extract database passwords from diagnostics" {
    # Business Outcome: Compliance with data protection regulations
    # Edge Case: Password in multiple formats (plain, env var, connection string)
    mkdir -p "${MOCK_COLLECTION_DIR}/cluster-scoped"
    cat > "${MOCK_COLLECTION_DIR}/cluster-scoped/configmap.yaml" <<EOF
database:
  password: CompanySecret2026!
  connection_string: "postgresql://admin:MyP@ssw0rd@postgres:5432/db"
  DB_PASSWORD: "AnotherSecret123"
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    # Verify NO actual passwords remain (GDPR requirement)
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/cluster-scoped/configmap.yaml" "CompanySecret2026!"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/cluster-scoped/configmap.yaml" "MyP@ssw0rd"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/cluster-scoped/configmap.yaml" "AnotherSecret123"

    # But troubleshooting context preserved
    assert_file_contains "${MOCK_COLLECTION_DIR}/cluster-scoped/configmap.yaml" "password: ********"
}

@test "BR-PLATFORM-001.9: Support engineer cannot extract API keys from service logs" {
    # Business Outcome: Prevent credential leakage from logs
    # Edge Case: API keys in various log contexts (headers, body, env)
    mkdir -p "${MOCK_COLLECTION_DIR}/logs/kubernaut-system/gateway"
    cat > "${MOCK_COLLECTION_DIR}/logs/kubernaut-system/gateway/current.log" <<EOF
2026-01-04T12:00:00Z INFO Authenticating with HolmesGPT
2026-01-04T12:00:01Z DEBUG Authorization: Bearer sk-proj-abc123def456ghi789xyz
2026-01-04T12:00:02Z DEBUG Request: {"apiKey":"user-key-789xyz", "endpoint":"https://api.holmes.ai"}
2026-01-04T12:00:03Z INFO Authentication successful
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    # Verify API keys are redacted
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/logs/kubernaut-system/gateway/current.log" "sk-proj-abc123def456ghi789xyz"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/logs/kubernaut-system/gateway/current.log" "user-key-789xyz"

    # But diagnostic context preserved
    assert_file_contains "${MOCK_COLLECTION_DIR}/logs/kubernaut-system/gateway/current.log" "Authentication successful"
}

@test "BR-PLATFORM-001.9: Support engineer cannot extract PII (emails, names) from audit events" {
    # Business Outcome: GDPR Article 17 - Right to erasure
    # Edge Case: PII in structured data (JSON, YAML) and logs
    mkdir -p "${MOCK_COLLECTION_DIR}/datastorage"
    cat > "${MOCK_COLLECTION_DIR}/datastorage/audit-events.json" <<EOF
{
  "data": [
    {"event_type": "user.login", "email": "john.doe@acme.com", "timestamp": "2026-01-04T12:00:00Z"},
    {"event_type": "alert.created", "created_by": "jane.smith@acme.com", "message": "High CPU on prod"}
  ]
}
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    # Verify emails are redacted (GDPR compliance)
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/audit-events.json" "john.doe@acme.com"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/audit-events.json" "jane.smith@acme.com"

    # Redacted format allows domain analysis without PII
    assert_file_contains "${MOCK_COLLECTION_DIR}/datastorage/audit-events.json" "@[REDACTED]"
}

# ========================================
# Edge Case: Kubernetes Secrets (base64)
# ========================================

@test "BR-PLATFORM-001.9: Support engineer cannot decode Kubernetes Secret values" {
    # Edge Case: Secrets in base64 encoding
    # Business Outcome: Base64 encoded secrets are also redacted
    mkdir -p "${MOCK_COLLECTION_DIR}/cluster-scoped"
    cat > "${MOCK_COLLECTION_DIR}/cluster-scoped/secrets.yaml" <<EOF
apiVersion: v1
kind: Secret
metadata:
  name: datastorage-db-creds
type: Opaque
data:
  username: YWRtaW4=
  password: c3VwZXJzZWNyZXRwYXNzd29yZA==
  api_token: dG9rZW4tYWJjMTIzZGVmNDU2
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    # Verify base64 values are redacted
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/cluster-scoped/secrets.yaml" "YWRtaW4="
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/cluster-scoped/secrets.yaml" "c3VwZXJzZWNyZXRwYXNzd29yZA=="
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/cluster-scoped/secrets.yaml" "dG9rZW4tYWJjMTIzZGVmNDU2"

    # But Secret metadata preserved for troubleshooting
    assert_file_contains "${MOCK_COLLECTION_DIR}/cluster-scoped/secrets.yaml" "kind: Secret"
    assert_file_contains "${MOCK_COLLECTION_DIR}/cluster-scoped/secrets.yaml" "datastorage-db-creds"
}

# ========================================
# Edge Case: TLS Certificates & Private Keys
# ========================================

@test "BR-PLATFORM-001.9: Support engineer cannot extract TLS private keys" {
    # Edge Case: Multi-line private keys in YAML
    # Business Outcome: Prevent certificate compromise
    mkdir -p "${MOCK_COLLECTION_DIR}/cluster-scoped"
    cat > "${MOCK_COLLECTION_DIR}/cluster-scoped/tls-secret.yaml" <<EOF
apiVersion: v1
kind: Secret
metadata:
  name: gateway-tls
type: kubernetes.io/tls
data:
  tls.crt: LS0tLS1CRUdJTi...
  tls.key: LS0tLS1CRUdJTiBQUklWQVRFIEtFWS0tLS0tCk1JSUV2UUlCQURBTkJna3Foa2lHOXcwQkFRRUZBQVNDQktjd2dnU2pBZ0VBQW9JQkFRQ...
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    # Verify private key is redacted
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/cluster-scoped/tls-secret.yaml" "LS0tLS1CRUdJTiBQUklWQVRFIEtFWS0tLS0t"

    # Certificate metadata preserved (support can see TLS is configured)
    assert_file_contains "${MOCK_COLLECTION_DIR}/cluster-scoped/tls-secret.yaml" "kubernetes.io/tls"
}

# ========================================
# Edge Case: Nested Sensitive Data
# ========================================

@test "BR-PLATFORM-001.9: Support engineer cannot extract credentials from nested JSON/YAML structures" {
    # Edge Case: Credentials deeply nested in complex structures
    # Business Outcome: Comprehensive sanitization across nesting levels
    mkdir -p "${MOCK_COLLECTION_DIR}/crds/workflowexecutions"
    cat > "${MOCK_COLLECTION_DIR}/crds/workflowexecutions/instance.yaml" <<EOF
apiVersion: kubernaut.ai/v1alpha1
kind: WorkflowExecution
spec:
  pipelineSpec:
    params:
      - name: DATABASE_URL
        value: "postgresql://user:SecretPass123@db:5432/prod"
      - name: REDIS_PASSWORD
        value: "redis-secret-456"
    tasks:
      - name: backup
        env:
          - name: AWS_SECRET_KEY
            value: "aws-key-789xyz"
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    # Verify nested secrets are redacted
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/crds/workflowexecutions/instance.yaml" "SecretPass123"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/crds/workflowexecutions/instance.yaml" "redis-secret-456"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/crds/workflowexecutions/instance.yaml" "aws-key-789xyz"
}

# ========================================
# Business Outcome: Audit Trail for Compliance
# ========================================

@test "BR-PLATFORM-001.9: Support engineer can prove sanitization occurred for compliance audit" {
    # Business Outcome: Generate audit trail for SOC2/ISO compliance
    mkdir -p "${MOCK_COLLECTION_DIR}/test"
    cat > "${MOCK_COLLECTION_DIR}/test/config.yaml" <<EOF
password: secret123
apiKey: key-456
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    # Sanitization report proves compliance
    assert_file_exists "${MOCK_COLLECTION_DIR}/sanitization-report.txt"
    assert_file_contains "${MOCK_COLLECTION_DIR}/sanitization-report.txt" "Sanitization Report"

    # Issue #2839: unsanitized originals MUST NOT survive inside the
    # collection directory -- they ship in the bundle and defeat sanitization
    [ "$(count_files "${MOCK_COLLECTION_DIR}" "*.pre-sanitize")" -eq 0 ]
    [ "$(count_files "${MOCK_COLLECTION_DIR}" "*.sanitizing")" -eq 0 ]
}

# ========================================
# Issue #2839: JSON-key secret forms + no unsanitized originals
# ========================================

@test "UT-MG-2839-001 [BR-PLATFORM-001.9]: JSON-key password/token forms are masked in sanitized files" {
    # Business Outcome: the closing quote of a JSON key must not let a
    # secret escape the redaction rule (FedRAMP AU-9 -- the bundle carries
    # audit-event data).
    # Edge Case: spaced JSON, unspaced JSON, unquoted YAML -- one fixture
    # password per form -- plus a same-shape metric key that must NOT match.
    mkdir -p "${MOCK_COLLECTION_DIR}/datastorage"
    cat > "${MOCK_COLLECTION_DIR}/datastorage/config.json" <<EOF
{"password": "SpacedJsonSecret789!", "pwd":"CompactJsonSecret456!"}
{"password" : "SpacedColonSecret12!"}
{"DB_PASSWORD": "DbJsonSecret654!", "REDIS_PASSWORD" : "SpacedDbSecret42!"}
{"token": "shorttok123", "TOKEN": "UpperToken789", "accessToken" : "SpacedToken99"}
{"accessToken": "CamelCase'Secret47"}
{"automountServiceAccountToken": false}
{"automountServiceAccountToken": "true"}
{"refresh_token": 3600, "token_expiration_time": 3600}
{"password":"Esc\"Tail47!"}
{"password": true,"u":"v"}
{"password": 3600, "next": "x"}
{"token":{"kind":"opaque"}}
{"apiKey":"a\"bcdefghijklmnopqrst"}
{"Authorization": "Bearer xyz"}
EOF
    cat > "${MOCK_COLLECTION_DIR}/datastorage/values.yaml" <<EOF
password_hint: present-anywhere
value: "Apos'407Val"
value: 'Mixed"407Quote'
EOF
    cat > "${MOCK_COLLECTION_DIR}/datastorage/config.yaml" <<EOF
password: PlainYamlSecret321!
password: 'SingleQuotedSecret77!'
password: "EmbApos'407Secret!"
passwd: UnquotedApos'407Secret
password: Alpha47,RemainingSecret
password: 'Yaml''Quote47!'
"password": sample,tail
"password": 3600,tail
"password": false,tail
config: {password: sample}
config2: {password: sample, user: bob}
password: Alpha}RemainingSecret
pwd: MidBrace}Secret407
aws_secret_key: LowercaseRuleNine99!
automountServiceAccountToken: false
automountServiceAccountToken: true
EOF
    cat > "${MOCK_COLLECTION_DIR}/datastorage/metrics.json" <<EOF
{"password_validation_failures": 42, "token_expiration_time": 3600}
EOF
    cat > "${MOCK_COLLECTION_DIR}/datastorage/secrets.log" <<EOF
2026-01-04T12:00:00Z DEBUG auth token=4070abc
2026-01-04T12:00:01Z DEBUG auth service_token=under_score123
2026-01-04T12:00:02Z DEBUG web csrftoken=CsrfSecret99!
2026-01-04T12:00:03Z DEBUG auth accesstoken=AccessSecret77
2026-01-04T12:00:04Z DEBUG long token AbCdEfGhIjKlMnOpQrStUv
2026-01-04T12:00:05Z DEBUG api accessToken=ShortAccessTok9
2026-01-04T12:00:06Z DEBUG api accessToken: "Quoted'AposSecret1"
2026-01-04T12:00:07Z DEBUG auth Authorization: Bearer abc+def/ghi==
2026-01-04T12:00:08Z DEBUG auth bearer AbCdEfGhIjKlMnOpQrSt+uv/wxy==
2026-01-04T12:00:09Z DEBUG api apiKey: "a\"bcdefghijklmnopqrst"
EOF
    cat > "${MOCK_COLLECTION_DIR}/datastorage/isolated-apikey.log" <<'EOF'
apiKey: "a\"bcdefghijklmnopqrst"
apiKey: "abcdefghijklmnopqrst\"a"
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    # Every secret form is masked, and masked COMPLETELY -- values containing
    # the digits 0/4/7 must not stop the mask early (the old \047 bracket
    # bug left suffixes like "026!" behind; CodeRabbit PR #2876)
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.json" "SpacedJsonSecret789!"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.json" "CompactJsonSecret456!"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.json" "SpacedColonSecret12!"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.json" "DbJsonSecret654!"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.json" "SpacedDbSecret42!"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.json" "shorttok123"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.json" "UpperToken789"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.json" "SpacedToken99"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.yaml" "PlainYamlSecret321!"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.yaml" "SingleQuotedSecret77!"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.yaml" "LowercaseRuleNine99!"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/secrets.log" "4070abc"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/secrets.log" "under_score123"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/secrets.log" "CsrfSecret99!"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/secrets.log" "AccessSecret77"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/secrets.log" "AbCdEfGhIjKlMnOpQrStUv"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/secrets.log" "ShortAccessTok9"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/secrets.log" "Quoted'AposSecret1"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.json" "CamelCase'Secret47"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.yaml" "EmbApos'407Secret!"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.yaml" "UnquotedApos'407Secret"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.yaml" "Alpha47,RemainingSecret"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.yaml" "Yaml''Quote47!"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/config.json" "Esc\\\"Tail47!"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/values.yaml" "Apos'407Val"
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/values.yaml" "Mixed\"407Quote"

    # Complete masked values, pinned EXACTLY (grep -Fx): a partial mask that
    # leaves any suffix behind must fail these lines (CodeRabbit fresh-eyes)
    run grep -Fx "2026-01-04T12:00:00Z DEBUG auth token=[REDACTED]" "${MOCK_COLLECTION_DIR}/datastorage/secrets.log"
    assert_success
    run grep -Fx "2026-01-04T12:00:01Z DEBUG auth service_token=[REDACTED]" "${MOCK_COLLECTION_DIR}/datastorage/secrets.log"
    assert_success
    run grep -Fx "2026-01-04T12:00:02Z DEBUG web csrftoken=[REDACTED]" "${MOCK_COLLECTION_DIR}/datastorage/secrets.log"
    assert_success
    run grep -Fx "2026-01-04T12:00:03Z DEBUG auth accesstoken=[REDACTED]" "${MOCK_COLLECTION_DIR}/datastorage/secrets.log"
    assert_success
    run grep -Fx "2026-01-04T12:00:04Z DEBUG long token [REDACTED]" "${MOCK_COLLECTION_DIR}/datastorage/secrets.log"
    assert_success
    run grep -Fx "2026-01-04T12:00:05Z DEBUG api accessToken=[REDACTED]" "${MOCK_COLLECTION_DIR}/datastorage/secrets.log"
    assert_success
    run grep -Fx "2026-01-04T12:00:06Z DEBUG api accessToken: \"[REDACTED]\"" "${MOCK_COLLECTION_DIR}/datastorage/secrets.log"
    assert_success
    run grep -Fx "password: ********" "${MOCK_COLLECTION_DIR}/datastorage/config.yaml"
    assert_success
    # Quoted values with embedded apostrophes mask through the closing
    # quote -- no suffix leaks (CodeRabbit round 3, Major)
    run grep -Fx "password: \"********\"" "${MOCK_COLLECTION_DIR}/datastorage/config.yaml"
    assert_success
    run grep -Fx '{"accessToken":"[REDACTED]"}' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success
    run grep -Fx 'value: "********"' "${MOCK_COLLECTION_DIR}/datastorage/values.yaml"
    assert_success
    run grep -Fx "value: '********'" "${MOCK_COLLECTION_DIR}/datastorage/values.yaml"
    assert_success
    # Masked JSON-key output shapes are pinned, not just the absence of secrets
    run grep -Fx '{"password":"********","pwd":"********"}' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success
    run grep -Fx '{"password":"********"}' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success
    run grep -Fx '{"DB_PASSWORD":"********","REDIS_PASSWORD":"********"}' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success
    run grep -Fx '{"token":"[REDACTED]","TOKEN":"[REDACTED]","accessToken":"[REDACTED]"}' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success

    # Non-secret Kubernetes field names ending in "Token" survive verbatim,
    # in both bare YAML and JSON-key form, for BOTH boolean values
    # (CodeRabbit PR #2876)
    run grep -Fx "automountServiceAccountToken: false" "${MOCK_COLLECTION_DIR}/datastorage/config.yaml"
    assert_success
    run grep -Fx "automountServiceAccountToken: true" "${MOCK_COLLECTION_DIR}/datastorage/config.yaml"
    assert_success
    run grep -Fx '{"automountServiceAccountToken":false}' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success
    # Quoted boolean also survives: rule 2's 20-char threshold keeps it out
    # of the apiKey/token masking (fresh-eyes E2 fix)
    run grep -Fx '{"automountServiceAccountToken":"true"}' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success
    # JSON punctuation survives masking in JSON context (quoted key): a short
    # unquoted numeric value ends at the comma AND the mask is a valid quoted
    # JSON string, so the document stays parseable (fresh-eyes E7 + CodeRabbit
    # backstop); the compound-key over-masking itself is accepted behavior
    run grep -Fx '{"refresh_token":"[REDACTED]","token_expiration_time":3600}' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success
    # Escape-aware masking: JSON \" inside a double-quoted value and YAML ''
    # inside a single-quoted value do not end the mask (CodeRabbit backstop)
    run grep -Fx '{"password":"********"}' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success
    run grep -Fx "password: '********'" "${MOCK_COLLECTION_DIR}/datastorage/config.yaml"
    assert_success
    # JSON-context scalars: strict grammar (true/false/null/number) keeps the
    # member delimiter and emits a valid quoted JSON string; quoted keys in
    # block YAML mask whole scalars; structured values are left intact;
    # flow-mapping braces survive (CodeRabbit round 5)
    run grep -Fx '{"password":"********","u":"v"}' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success
    run grep -Fx '{"password":"********","next":"x"}' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success
    # Structured values are replaced COMPLETELY (CodeRabbit r4983420002)
    run grep -Fx '{"token":"[REDACTED]"}' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success
    run grep -Fx '{"apiKey":"[REDACTED]"}' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success
    run grep -Fx '{"Authorization":"[REDACTED]"}' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success
    run grep -Fx '"password": "********"' "${MOCK_COLLECTION_DIR}/datastorage/config.yaml"
    assert_success
    # YAML scalars starting with a JSON-scalar shape mask WHOLE -- the
    # member-delimiter restore only fires on JSON-plausible continuation
    # (CodeRabbit r4983787717); two seeded lines, both must mask to this
    run grep -c -Fx '"password": "********"' "${MOCK_COLLECTION_DIR}/datastorage/config.yaml"
    [ "$output" -ge 3 ]
    run grep -Fx "config: {password: ********}" "${MOCK_COLLECTION_DIR}/datastorage/config.yaml"
    assert_success
    # Mid-value braces mask whole (no suffix leak: Alpha}RemainingSecret),
    # while a trailing flow brace survives -- CodeRabbit 4983420012 follow-up
    run grep -Fx "password: ********" "${MOCK_COLLECTION_DIR}/datastorage/config.yaml"
    assert_success
    run grep -Fx "pwd: ********" "${MOCK_COLLECTION_DIR}/datastorage/config.yaml"
    assert_success
    # Accepted residual (ERE has no lookahead, #2878): the flow-mapping
    # member comma is consumed into the mask -- over-mask, not a leak
    run grep -Fx "config2: {password: ******** user: bob}" "${MOCK_COLLECTION_DIR}/datastorage/config.yaml"
    assert_success
    # Bearer values mask whole incl. base64 + / = characters
    run grep -Fx "2026-01-04T12:00:07Z DEBUG auth Authorization: Bearer [REDACTED]" "${MOCK_COLLECTION_DIR}/datastorage/secrets.log"
    assert_success
    run grep -Fx "2026-01-04T12:00:08Z DEBUG auth bearer [REDACTED]" "${MOCK_COLLECTION_DIR}/datastorage/secrets.log"
    assert_success
    # Isolated escaped-quote apiKey in a .log file (no jq to help): the
    # escape-aware gate fires and the sed masks the complete value
    # (CodeRabbit follow-up on 4983420022)
    run grep -Fx '2026-01-04T12:00:09Z DEBUG api apiKey: "[REDACTED]"' "${MOCK_COLLECTION_DIR}/datastorage/secrets.log"
    assert_success
    # TRULY isolated escaped-quote apiKey cases (CodeRabbit r4983788314):
    # the file contains ONLY these two lines, so no other value can fire
    # the rule-2 gate -- the apiKey alternative must detect and mask each
    # from its own line (escape before and after the 20th character)
    run grep -c -Fx 'apiKey: "[REDACTED]"' "${MOCK_COLLECTION_DIR}/datastorage/isolated-apikey.log"
    [ "$output" -eq 2 ]
    run grep -F 'bcdefghijklmnopqrst' "${MOCK_COLLECTION_DIR}/datastorage/isolated-apikey.log"
    assert_failure
    # Unquoted YAML/log values mask whole, commas included (CodeRabbit backstop)
    run grep -Fx "password: ********" "${MOCK_COLLECTION_DIR}/datastorage/config.yaml"
    assert_success
    # The masked config.json is still parseable JSON (architecture ask)
    run jq -c '.' "${MOCK_COLLECTION_DIR}/datastorage/config.json"
    assert_success
    # Unquoted values with embedded apostrophes mask whole (fresh-eyes E5 fix)
    run grep -Fx "passwd: ********" "${MOCK_COLLECTION_DIR}/datastorage/config.yaml"
    assert_success

    # The run actually sanitized (guards the negative-control file below
    # from passing vacuously if the whole run no-ops; CodeRabbit fresh-eyes)
    assert_file_contains "${MOCK_COLLECTION_DIR}/sanitization-report.txt" "config.json"
    assert_file_contains "${MOCK_COLLECTION_DIR}/sanitization-report.txt" "secrets.log"

    # No false positives on same-shape metric keys (over-sanitization guard)
    assert_file_contains "${MOCK_COLLECTION_DIR}/datastorage/metrics.json" "password_validation_failures"
    assert_file_contains "${MOCK_COLLECTION_DIR}/datastorage/metrics.json" "42"
    assert_file_contains "${MOCK_COLLECTION_DIR}/datastorage/metrics.json" "token_expiration_time"
    assert_file_contains "${MOCK_COLLECTION_DIR}/datastorage/metrics.json" "3600"
}

@test "UT-MG-2839-002 [BR-PLATFORM-001.9]: sanitized collection contains zero .pre-sanitize or .sanitizing files, even when files changed" {
    # Business Outcome: every file the sanitizer changes today leaves an
    # unsanitized <file>.pre-sanitize original in the collection directory,
    # which gather.sh tars into the support bundle -- the exact leak #2839
    # fixes. This asserts the collection directory is clean for changed
    # files AND for a stale backup seeded before the run.
    mkdir -p "${MOCK_COLLECTION_DIR}/cluster-scoped"
    cat > "${MOCK_COLLECTION_DIR}/cluster-scoped/configmap.yaml" <<EOF
database:
  password: CompanySecret2026!
EOF
    # Stale backup from a prior sanitize run in the same directory
    cat > "${MOCK_COLLECTION_DIR}/cluster-scoped/configmap.yaml.pre-sanitize" <<EOF
database:
  password: StaleBackupSecret123!
EOF
    # Leftover in-flight temp file from an interrupted run
    cat > "${MOCK_COLLECTION_DIR}/cluster-scoped/configmap.yaml.sanitizing" <<EOF
database:
  password: LeftoverTempSecret456!
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    # The live file was sanitized
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/cluster-scoped/configmap.yaml" "CompanySecret2026!"

    # No unsanitized original survives anywhere in the collection
    [ "$(count_files "${MOCK_COLLECTION_DIR}" "*.pre-sanitize")" -eq 0 ]
    [ "$(count_files "${MOCK_COLLECTION_DIR}" "*.sanitizing")" -eq 0 ]
    run grep -rqF "StaleBackupSecret123!" "${MOCK_COLLECTION_DIR}"
    assert_failure
    run grep -rqF "LeftoverTempSecret456!" "${MOCK_COLLECTION_DIR}"
    assert_failure
}

@test "UT-MG-2839-006 [BR-PLATFORM-001.9]: sanitization is idempotent -- a second run changes nothing" {
    # Business Outcome: rerunning the sanitizer on already-sanitized data
    # must be a byte-identical no-op. This pins the round-3 design's central
    # claims: the unterminated-quote expressions do not re-mask their own
    # output, the automountServiceAccountToken marker round-trips, and no
    # rule churns already-masked values (CodeRabbit PR #2876).
    mkdir -p "${MOCK_COLLECTION_DIR}/datastorage"
    cat > "${MOCK_COLLECTION_DIR}/datastorage/config.yaml" <<EOF
password: "EmbApos'407Secret!"
automountServiceAccountToken: false
EOF
    cat > "${MOCK_COLLECTION_DIR}/datastorage/secrets.log" <<EOF
auth token=4070abc
auth accessToken=ShortAccessTok9
auth csrftoken=CsrfSecret99!
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    # Snapshot after the first run (outside the collection dir so run 2
    # does not process the copies)
    cp -R "${MOCK_COLLECTION_DIR}/datastorage" "${TEST_TEMP_DIR}/snapshot"

    # Second run over the already-sanitized tree
    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    # Byte-identical (the image has no diff(1); compare md5 manifests -- the
    # snapshot mirrors datastorage's file names, so identical hashes + names
    # prove byte identity)
    run bash -c "cd '${TEST_TEMP_DIR}/snapshot' && find . -type f -exec md5sum {} + | sort"
    local snapshot_manifest="${output}"
    run bash -c "cd '${MOCK_COLLECTION_DIR}/datastorage' && find . -type f -exec md5sum {} + | sort"
    [ "${output}" = "${snapshot_manifest}" ]
    rm -rf "${TEST_TEMP_DIR}/snapshot"
}

@test "UT-MG-2839-007 [BR-PLATFORM-001.9]: structural JSON redaction failure aborts the sanitize run (fail-closed)" {
    # Business Outcome (CodeRabbit r4985221783): if a .json file PARSES but
    # the structural redaction jq run fails (e.g. memory exhaustion on a
    # huge document), the sanitizer must fail closed -- the previous code
    # swallowed the failure and let the regex fallback claim success over a
    # file whose structured values it could not see (FedRAMP AU-9).
    # Fault injection: a PATH jq shim that fails ONLY for the redaction
    # filter (walk/with_entries), execing the real jq for the identity
    # parse (jq -c .), so the failure reaches exactly the redaction step.
    mkdir -p "${MOCK_COLLECTION_DIR}/datastorage"
    cat > "${MOCK_COLLECTION_DIR}/datastorage/config.json" <<EOF
{"client_secret": {"opaque": "StructuralSecret123!"}}
EOF
    mkdir -p "${TEST_TEMP_DIR}/bin"
    cat > "${TEST_TEMP_DIR}/bin/jq" <<'EOF'
#!/bin/bash
for arg in "$@"; do
    case "${arg}" in
        *walk*) exit 5 ;;
    esac
done
exec /usr/bin/jq "$@"
EOF
    chmod +x "${TEST_TEMP_DIR}/bin/jq"
    PATH="${TEST_TEMP_DIR}/bin:${PATH}" \
        run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    # Fail-closed: loud error, non-zero exit, no sanitized claim
    assert_failure
    [[ "${output}" == *"structural JSON redaction failed"* ]]
    # The working copy was cleaned up; the original still holds the secret
    # (unsanitized -- the warning says so), proving the failure was not
    # masked by the regex fallback reporting success
    [ "$(count_files "${MOCK_COLLECTION_DIR}" "*.sanitizing")" -eq 0 ]
    assert_file_contains "${MOCK_COLLECTION_DIR}/datastorage/config.json" "StructuralSecret123!"
}

# ========================================
# Edge Case: Preserve Troubleshooting Context
# ========================================

@test "BR-PLATFORM-001.9: Support engineer retains troubleshooting context after sanitization" {
    # Business Outcome: Sanitization doesn't destroy diagnostic value
    # Edge Case: Service names, ports, error messages must remain
    mkdir -p "${MOCK_COLLECTION_DIR}/logs/kubernaut-system/gateway"
    cat > "${MOCK_COLLECTION_DIR}/logs/kubernaut-system/gateway/current.log" <<EOF
2026-01-04T12:00:00Z ERROR Failed to connect to datastorage:8080
2026-01-04T12:00:01Z ERROR Authentication failed with token=abc123xyz
2026-01-04T12:00:02Z ERROR Retry attempt 3/3 failed
2026-01-04T12:00:03Z FATAL Service shutting down due to persistent errors
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    # Sensitive data redacted
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/logs/kubernaut-system/gateway/current.log" "abc123xyz"

    # But troubleshooting context preserved
    assert_file_contains "${MOCK_COLLECTION_DIR}/logs/kubernaut-system/gateway/current.log" "Failed to connect to datastorage:8080"
    assert_file_contains "${MOCK_COLLECTION_DIR}/logs/kubernaut-system/gateway/current.log" "Retry attempt 3/3 failed"
    assert_file_contains "${MOCK_COLLECTION_DIR}/logs/kubernaut-system/gateway/current.log" "Service shutting down"
}

# ========================================
# Edge Case: No False Positives
# ========================================

@test "BR-PLATFORM-001.9: Sanitization does not corrupt legitimate data that looks like secrets" {
    # Edge Case: Don't redact data that matches patterns but isn't sensitive
    # Business Outcome: Avoid over-sanitization that destroys diagnostics
    mkdir -p "${MOCK_COLLECTION_DIR}/test"
    cat > "${MOCK_COLLECTION_DIR}/test/metrics.yaml" <<EOF
metrics:
  password_validation_failures: 42
  api_key_rotations: 5
  token_expiration_time: 3600
  email_notifications_sent: 150
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    # Verify metric names containing "password", "api_key", "token", "email" are NOT redacted
    assert_file_contains "${MOCK_COLLECTION_DIR}/test/metrics.yaml" "password_validation_failures: 42"
    assert_file_contains "${MOCK_COLLECTION_DIR}/test/metrics.yaml" "api_key_rotations: 5"
    assert_file_contains "${MOCK_COLLECTION_DIR}/test/metrics.yaml" "token_expiration_time: 3600"
    assert_file_contains "${MOCK_COLLECTION_DIR}/test/metrics.yaml" "email_notifications_sent: 150"
}

