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
    assert_file_contains "${MOCK_COLLECTION_DIR}/cluster-scoped/configmap.yaml" "password: '********'"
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


# =================================
# Issue #2839: structural redaction + no unsanitized originals
# ========================================

@test "UT-MG-2839-001 [BR-PLATFORM-001.9]: structural YAML redaction masks complete values with exact boundaries" {
    # Business Outcome: parsed YAML is redacted by redact_struct.py, so
    # value boundaries are exact by construction -- a comma inside a
    # secret is never confused with a flow-member separator and vice
    # versa (the regex defect class cannot occur). FedRAMP AU-9.
    mkdir -p "${MOCK_COLLECTION_DIR}/crds"
    cat > "${MOCK_COLLECTION_DIR}/crds/workflow-execution.yaml" <<'EOF'
apiVersion: kubernaut.ai/v1alpha1
kind: WorkflowExecution
metadata:
  name: wf-exec-001
  admin_email: admin@kubernaut.ai
spec:
  database:
    password: PlainYamlSecret321!
    pwd_quoted: "EmbApos'407Secret!"
    passwd_single: 'Yaml''Quote47!'
    secret_comma: Alpha47,RemainingSecret
    secret_midbrace: Alpha}RemainingSecret
    password_scalar: 3600,tail
  flow: {password: sample, user: bob}
  token_struct: {kind: opaque}
  automountServiceAccountToken: false
  aws_secret_key: LowercaseRuleNine99!
  db_password: EnvStyleSecret55!
  token_expiration_time: 3600
  password_validation_failures: 42
  api_key_rotations: 5
  connection_string: "postgresql://admin:MyP@ssw0rd@postgres:5432/db"
  bearer_header: "Authorization: Bearer abc+def/ghi=="
  tls_key: |
    -----BEGIN RSA PRIVATE KEY-----
    MIIEowSecretKeyMaterial47
    -----END RSA PRIVATE KEY-----
---
"password": sample,tail
params:
  - name: REDIS_PASSWORD
    value: redis-secret-456
  - name: PLAIN_PARAM
    value: not-a-secret-value
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    local wf="${MOCK_COLLECTION_DIR}/crds/workflow-execution.yaml"
    # Secrets are gone -- completely, including comma/brace-bearing values
    # that the regex path could only handle with accepted residuals
    assert_file_not_contains "${wf}" "PlainYamlSecret321!"
    assert_file_not_contains "${wf}" "EmbApos'407Secret"
    assert_file_not_contains "${wf}" "Quote47"
    assert_file_not_contains "${wf}" "RemainingSecret"
    assert_file_not_contains "${wf}" "LowercaseRuleNine99!"
    assert_file_not_contains "${wf}" "EnvStyleSecret55!"
    assert_file_not_contains "${wf}" "MyP@ssw0rd"
    assert_file_not_contains "${wf}" "redis-secret-456"
    assert_file_not_contains "${wf}" "admin@kubernaut.ai"
    assert_file_not_contains "${wf}" "MIIEowSecretKeyMaterial47"

    # Masked values pinned; PyYAML quotes the * mask (alias indicator)
    assert_file_contains "${wf}" "password: '********'"
    assert_file_contains "${wf}" "token_struct: '[REDACTED]'"
    assert_file_contains "${wf}" "postgresql://[REDACTED]:[REDACTED]@postgres:5432/db"
    assert_file_contains "${wf}" "Bearer [REDACTED]"
    assert_file_contains "${wf}" "[REDACTED-PRIVATE-KEY]"
    assert_file_contains "${wf}" "@[REDACTED]"
    # Flow-mapping members BOTH survive with their separator (the
    # accepted ERE residual is gone structurally)
    assert_file_contains "${wf}" "user: bob"
    # Non-secret context survives verbatim
    assert_file_contains "${wf}" "automountServiceAccountToken: false"
    assert_file_contains "${wf}" "token_expiration_time: 3600"
    assert_file_contains "${wf}" "password_validation_failures: 42"
    assert_file_contains "${wf}" "api_key_rotations: 5"
    assert_file_contains "${wf}" "value: not-a-secret-value"
    assert_file_contains "${wf}" "kind: WorkflowExecution"
    # Multi-document file: both documents were redacted
    run grep -c "'\*\*\*\*\*\*\*\*'" "${wf}"
    [ "$output" -ge 9 ]
}

@test "UT-MG-2839-002 [BR-PLATFORM-001.9]: sanitized collection contains zero .pre-sanitize or .sanitizing files, even when files changed" {
    # Business Outcome: every file the sanitizer changes used to leave an
    # unsanitized <file>.pre-sanitize original in the collection
    # directory, which gather.sh tars into the support bundle -- the
    # exact leak #2839 fixes.
    mkdir -p "${MOCK_COLLECTION_DIR}/cluster-scoped"
    cat > "${MOCK_COLLECTION_DIR}/cluster-scoped/configmap.yaml" <<EOF
database:
  password: CompanySecret2026!
EOF
    cat > "${MOCK_COLLECTION_DIR}/cluster-scoped/configmap.yaml.pre-sanitize" <<EOF
database:
  password: StaleBackupSecret123!
EOF
    cat > "${MOCK_COLLECTION_DIR}/cluster-scoped/configmap.yaml.sanitizing" <<EOF
database:
  password: LeftoverTempSecret456!
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    assert_file_not_contains "${MOCK_COLLECTION_DIR}/cluster-scoped/configmap.yaml" "CompanySecret2026!"
    [ "$(count_files "${MOCK_COLLECTION_DIR}" "*.pre-sanitize")" -eq 0 ]
    [ "$(count_files "${MOCK_COLLECTION_DIR}" "*.sanitizing")" -eq 0 ]
    run grep -rqF "StaleBackupSecret123!" "${MOCK_COLLECTION_DIR}"
    assert_failure
    run grep -rqF "LeftoverTempSecret456!" "${MOCK_COLLECTION_DIR}"
    assert_failure
}

@test "UT-MG-2839-003 [BR-PLATFORM-001.9]: structural JSON redaction masks complete values and keeps documents parseable" {
    # Business Outcome: parsed JSON is redacted by redact_struct.py --
    # key-based masks replace complete values (nested objects included)
    # and content patterns run inside string values, so the masked
    # document stays valid JSON. FedRAMP AU-9.
    mkdir -p "${MOCK_COLLECTION_DIR}/datastorage"
    cat > "${MOCK_COLLECTION_DIR}/datastorage/config.json" <<'EOF'
{"password": "SpacedJsonSecret789!", "pwd":"CompactJsonSecret456!"}
{"password" : "SpacedColonSecret12!"}
{"DB_PASSWORD": "DbJsonSecret654!", "REDIS_PASSWORD" : "SpacedDbSecret42!"}
{"token": "shorttok123", "TOKEN": "UpperToken789", "accessToken" : "SpacedToken99"}
{"accessToken": "CamelCase'Secret47"}
{"automountServiceAccountToken": false}
{"automountServiceAccountToken": "true"}
{"refresh_token": 3600, "token_expiration_time": 3600}
{"password":"Sec\"Tail47!"}
{"password": true,"u":"v"}
{"token":{"kind":"opaque"}}
{"apiKey":"a\"bcdefghijklmnopqrst"}
{"Authorization": "Bearer xyz"}
{"password_validation_failures": 42}
{"password":"OuterSecret99!","message":"bearer AbCdEfGhIjKlMnOpQrStUv standalone"}
{"message":"short bearer abc123 stays"}
{"message":"{\"password\":\"InnerSecret789!\"}"}
{"message":"password=Alpha,RemainingSecret"}
{"message":"password=\"sec\\\"TailLeak47\""}
{"message":"service_token=CredentialAbc"}
{"message":"accessToken=CamelTok99"}
{"message":"automountServiceAccountToken: false"}
{"message":"token_expiration_time=3600 ok"}
{"message":"bearer \"QuotedBearerTok1234567890\""}
{"message":"{\"authorization\":\"Basic abc\",\"b\":2,\"user\":\"bob\"}"}
{"message":"check {\\\"Authorization\\\": \\\"Bearer abc123\\\"} tail"}
{"message":"password:'It''sSecret'"}
{"message":"aws_secret_key=AKIAIOSFODNN7EXAMPLE"}
{"message":"AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfi"}
{"message":"authorization: Basic dXNlcjpwYXNz"}
{"message":"token:abcautomountServiceAccountToken"}
{"message":"service_token=automountServiceAccountTokenCredentialAbc"}
{"message":"service_token=automountServiceAccountToken-CredentialAbc"}
{"message":"password=AlphaautomountServiceAccountTokenTailLeak"}
{"message":"token=Alphatoken_expiration_timeTailLeak"}
{"message":"service_token=automountServiceAccountToken!token_expiration_time!CredentialAbc"}
{"message":"service_token=abc automountServiceAccountToken: false"}
{"message":"bearer \\\"QuotedBearerTok1234567890\\\""}
{"message":"password=\"abc def!automountServiceAccountToken!Tail\""}
{"message":"password: 'It''s!automountServiceAccountToken!Tail'"}
{"message":"password=\"a b\\\"c!automountServiceAccountToken!Tail\""}
{"message":"password=\"abc token=x y!automountServiceAccountToken!Tail\""}
{"message":"-----BEGIN RSA PRIVATE KEY-----\\nMIIEowSecretKeyMaterial47"}
EOF
    cat > "${MOCK_COLLECTION_DIR}/datastorage/values.yaml" <<EOF
password_hint: present-anywhere
value: "Apos'407Val"
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    local cfg="${MOCK_COLLECTION_DIR}/datastorage/config.json"
    for secret in SpacedJsonSecret789 CompactJsonSecret456 SpacedColonSecret12 \
                  DbJsonSecret654 SpacedDbSecret42 shorttok123 UpperToken789 \
                  SpacedToken99 "CamelCase'Secret47" "Tail47" opaque \
                  bcdefghijklmnopqrst; do
        assert_file_not_contains "${cfg}" "${secret}"
    done

    # Masked shapes pinned exactly (compact JSON output)
    run grep -Fx '{"password":"********","pwd":"********"}' "${cfg}"
    assert_success
    run grep -Fx '{"DB_PASSWORD":"********","REDIS_PASSWORD":"********"}' "${cfg}"
    assert_success
    run grep -Fx '{"token":"[REDACTED]","TOKEN":"[REDACTED]","accessToken":"[REDACTED]"}' "${cfg}"
    assert_success
    run grep -Fx '{"accessToken":"[REDACTED]"}' "${cfg}"
    assert_success
    run grep -Fx '{"automountServiceAccountToken":false}' "${cfg}"
    assert_success
    run grep -Fx '{"automountServiceAccountToken":"true"}' "${cfg}"
    assert_success
    run grep -Fx '{"refresh_token":"[REDACTED]","token_expiration_time":3600}' "${cfg}"
    assert_success
    run grep -Fx '{"password":"********"}' "${cfg}"
    assert_success
    run grep -Fx '{"password":"********","u":"v"}' "${cfg}"
    assert_success
    run grep -Fx '{"token":"[REDACTED]"}' "${cfg}"
    assert_success
    run grep -Fx '{"apiKey":"[REDACTED]"}' "${cfg}"
    assert_success
    run grep -Fx '{"Authorization":"[REDACTED]"}' "${cfg}"
    assert_success
    run grep -Fx '{"password_validation_failures":42}' "${cfg}"
    assert_success

    # The masked file is still parseable JSON (jq consumes the stream)
    run jq -c '.' "${cfg}"
    assert_success

    # Content rules inside string values (CodeRabbit r4985550044/51/53/56):
    # standalone bearer 20+ masked, short bearer preserved; embedded-JSON
    # quoted keys masked whole with quotes preserved; kv values mask the
    # complete non-space run (commas included) and escaped quotes;
    # compound token names match without a word boundary; the protected
    # literals survive inside strings
    run grep -Fx '{"password":"********","message":"bearer [REDACTED] standalone"}' "${cfg}"
    assert_success
    run grep -Fx '{"message":"short bearer abc123 stays"}' "${cfg}"
    assert_success
    run grep -Fx '{"message":"{\"password\":\"********\"}"}' "${cfg}"
    assert_success
    run grep -Fx '{"message":"password=********"}' "${cfg}"
    assert_success
    run grep -Fx '{"message":"password=\"********\""}' "${cfg}"
    assert_success
    run grep -Fx '{"message":"service_token=[REDACTED]"}' "${cfg}"
    assert_success
    run grep -Fx '{"message":"accessToken=[REDACTED]"}' "${cfg}"
    assert_success
    run grep -Fx '{"message":"automountServiceAccountToken: false"}' "${cfg}"
    assert_success
    run grep -Fx '{"message":"token_expiration_time=3600 ok"}' "${cfg}"
    assert_success
    # Fresh-eyes round: quoted bearer values, YAML '' escapes inside
    # strings, compound aws secret-key assignments, authorization
    # without a bearer prefix, and the protected-literal split (a
    # literal glued to an assignment value is preserved, not swallowed).
    # DD-PLATFORM-013: the unified engine keeps the bearer value's
    # escaped-quote delimiters (the free-text rule's behavior); the
    # PyYAML structural path used to drop them.
    run grep -Fx '{"message":"bearer \\\"[REDACTED]\\\""}' "${cfg}"
    assert_success
    run grep -Fx "{\"message\":\"password:'********'\"}" "${cfg}"
    assert_success
    run grep -Fx '{"message":"aws_secret_key=********"}' "${cfg}"
    assert_success
    run grep -Fx '{"message":"AWS_SECRET_ACCESS_KEY=********"}' "${cfg}"
    assert_success
    run grep -Fx '{"message":"authorization: [REDACTED]"}' "${cfg}"
    assert_success
    run grep -Fx '{"message":"token:[REDACTED]"}' "${cfg}"
    assert_success
    # Round-2 fresh-eyes: the non-bearer authorization value is bounded
    # (trailing embedded-JSON members survive), and the escaped-quote
    # bearer form keeps its Bearer keyword and delimiters
    run grep -Fx '{"message":"{\"authorization\":\"[REDACTED]\",\"b\":2,\"user\":\"bob\"}"}' "${cfg}"
    assert_success
    run grep -Fx '{"message":"check {\\\"Authorization\\\": \\\"Bearer [REDACTED]\\\"} tail"}' "${cfg}"
    assert_success
    # CodeRabbit r4985726122 + r4985740529: a credential value STARTING
    # with a protected literal is a value, not a field name -- the
    # literal is not split out (word-glued or hyphen-continued), so both
    # assignments mask whole; both fixtures produce this exact line
    run grep -c -Fx '{"message":"service_token=[REDACTED]"}' "${cfg}"
    [ "$output" -eq 4 ]
    # CodeRabbit r4985798483: a credential value containing TWO protected
    # literals stays one value -- the second literal is not shielded
    # mid-token (in_value persists until whitespace/quote ends the token)
    run grep -Fx '{"message":"service_token=[REDACTED] automountServiceAccountToken: false"}' "${cfg}"
    assert_success
    assert_file_not_contains "${cfg}" "CredentialAbc"
    # CodeRabbit r4985857293: escaped-quoted bearer at the source level
    # (value contains backslash-quote) masks at the 20+ threshold.
    # DD-PLATFORM-013: the unified engine keeps the value's quote
    # delimiters (free-text behavior), so each escaped level has its
    # own masked shape instead of collapsing to one.
    run grep -c -Fx '{"message":"bearer \"[REDACTED]\""}' "${cfg}"
    [ "$output" -eq 1 ]
    run grep -c -Fx '{"message":"bearer \\\"[REDACTED]\\\""}' "${cfg}"
    [ "$output" -eq 1 ]
    # CodeRabbit r4985857294: quoted values containing SPACES and a
    # protected literal mask whole -- the value-open scan holds across
    # the space inside the quotes, both quote types, '' escapes included
    run grep -Fx '{"message":"password=\"********\""}' "${cfg}"
    assert_success
    run grep -Fx '{"message":"password: '"'"'********'"'"'"}' "${cfg}"
    assert_success
    assert_file_not_contains "${cfg}" "Tail"
    # CodeRabbit r4985865363 (analyzed the pre-fix commit; verified at
    # head): escaped quotes before the literal inside a quoted value
    # keep the value OPEN -- whole value masks (three fixtures: the
    # escaped-quote KV fixture plus the space and escaped-quote literal
    # fixtures all produce this exact masked line)
    run grep -c -Fx '{"message":"password=\"********\""}' "${cfg}"
    [ "$output" -eq 4 ]
    # Architecture round (up to 22fd7): an INCOMPLETE private-key block
    # (header without END delimiter) masks through the end of the value
    # -- free-text rule-8 parity
    run grep -Fx '{"message":"[REDACTED-PRIVATE-KEY]"}' "${cfg}"
    assert_success
    assert_file_not_contains "${cfg}" "MIIEowSecretKeyMaterial47"
    # CodeRabbit r4985731979: a protected literal EMBEDDED mid-value
    # (word-glued on both sides) is also value position -- the complete
    # assignment masks whole, password and token rules alike
    run grep -Fx '{"message":"password=********"}' "${cfg}"
    assert_success
    run grep -Fx '{"message":"token=[REDACTED]"}' "${cfg}"
    assert_success
    assert_file_not_contains "${cfg}" "TailLeak"

    # YAML: value: fields after password-hint keys are masked whole
    assert_file_not_contains "${MOCK_COLLECTION_DIR}/datastorage/values.yaml" "Apos'407Val"
}

@test "UT-MG-2839-004 [BR-PLATFORM-001.9]: free-text log rules mask complete values of any length" {
    # Business Outcome: .log/.txt files have no parser; the regex rules
    # mask the COMPLETE value -- quoted values through their closing
    # quote, unquoted values as the whole non-space run (CodeRabbit
    # PR #2876 rounds 1-3 fixes retained).
    mkdir -p "${MOCK_COLLECTION_DIR}/logs"
    cat > "${MOCK_COLLECTION_DIR}/logs/secrets.log" <<EOF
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
2026-01-04T12:00:10Z DEBUG db password: UnquotedApos'407Secret
2026-01-04T12:00:11Z DEBUG db {"password": "JsonInLogSecret654!"}
2026-01-04T12:00:12Z DEBUG db redis://admin:RedisSecret99@host
2026-01-04T12:00:13Z DEBUG db postgresql://admin:P@ssContains@@host/db
2026-01-04T12:00:14Z DEBUG auth authorization: Basic dXNlcjpwYXNz
2026-01-04T12:00:15Z DEBUG api bearer \"QuotedBearerTok1234567890\"
2026-01-04T12:00:16Z DEBUG web {"authorization":"Basic abc","b":2}
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    local log="${MOCK_COLLECTION_DIR}/logs/secrets.log"
    for secret in 4070abc under_score123 CsrfSecret99 AccessSecret77 \
                  AbCdEfGhIjKlMnOpQrStUv ShortAccessTok9 "Quoted'AposSecret1" \
                  "abc+def/ghi" "uv/wxy" bcdefghijklmnopqrst "UnquotedApos" JsonInLogSecret654; do
        assert_file_not_contains "${log}" "${secret}"
    done

    run grep -Fx "2026-01-04T12:00:00Z DEBUG auth token=[REDACTED]" "${log}"
    assert_success
    run grep -Fx "2026-01-04T12:00:01Z DEBUG auth service_token=[REDACTED]" "${log}"
    assert_success
    run grep -Fx "2026-01-04T12:00:02Z DEBUG web csrftoken=[REDACTED]" "${log}"
    assert_success
    run grep -Fx "2026-01-04T12:00:03Z DEBUG auth accesstoken=[REDACTED]" "${log}"
    assert_success
    run grep -Fx "2026-01-04T12:00:04Z DEBUG long token [REDACTED]" "${log}"
    assert_success
    run grep -Fx "2026-01-04T12:00:05Z DEBUG api accessToken=[REDACTED]" "${log}"
    assert_success
    run grep -Fx '2026-01-04T12:00:06Z DEBUG api accessToken: "[REDACTED]"' "${log}"
    assert_success
    run grep -Fx "2026-01-04T12:00:07Z DEBUG auth Authorization: Bearer [REDACTED]" "${log}"
    assert_success
    run grep -Fx "2026-01-04T12:00:08Z DEBUG auth bearer [REDACTED]" "${log}"
    assert_success
    run grep -Fx '2026-01-04T12:00:09Z DEBUG api apiKey: "[REDACTED]"' "${log}"
    assert_success
    run grep -Fx "2026-01-04T12:00:10Z DEBUG db password: ********" "${log}"
    assert_success
    run grep -Fx '2026-01-04T12:00:11Z DEBUG db {"password": "********"}' "${log}"
    assert_success
    # Scheme set and @-bearing passwords match the structural pass
    # (fresh-eyes round: the free-text fallback never masks less than
    # the path it replaced)
    run grep -Fx "2026-01-04T12:00:12Z DEBUG db redis://[REDACTED]:[REDACTED]@host" "${log}"
    assert_success
    # DD-PLATFORM-013: net/url masks the RFC-3986 userinfo (up to the
    # LAST @ in the authority), so a password ending in @ masks whole
    # and the host starts clean -- the ERE used to leave a stray @
    # (it stopped at the first @ of the password's trailing run).
    run grep -Fx "2026-01-04T12:00:13Z DEBUG db postgresql://[REDACTED]:[REDACTED]@host/db" "${log}"
    assert_success
    assert_file_not_contains "${log}" "RedisSecret99"
    assert_file_not_contains "${log}" "ssContains"
    # Round-2 fresh-eyes: the free-text path matches the structural
    # path for non-bearer authorization values (bounded so embedded JSON
    # members survive) and backslash-escaped quoted bearer values
    run grep -Fx "2026-01-04T12:00:14Z DEBUG auth authorization: [REDACTED]" "${log}"
    assert_success
    run grep -Fx '2026-01-04T12:00:15Z DEBUG api bearer \"[REDACTED]\"' "${log}"
    assert_success
    run grep -Fx '2026-01-04T12:00:16Z DEBUG web {"authorization":"[REDACTED]","b":2}' "${log}"
    assert_success
}

@test "UT-MG-2839-005 [BR-PLATFORM-001.9]: structural redaction failure aborts the sanitize run (fail-closed)" {
    # Business Outcome: if a structured file PARSES but the redaction run
    # fails, the sanitizer must fail closed -- the previous behavior
    # (swallow the failure, let the free-text rules claim success over a
    # file whose structured values they cannot see) ships unsanitized
    # structured data. Fault injection (DD-PLATFORM-013): an mg-redact
    # shim via MG_REDACT_BIN that fails ONLY for the redaction invocation
    # (no --identity), execing the real binary otherwise. FedRAMP AU-9.
    mkdir -p "${MOCK_COLLECTION_DIR}/crds"
    cat > "${MOCK_COLLECTION_DIR}/crds/instance.yaml" <<EOF
spec:
  client_secret: StructuralSecret123!
EOF
    mkdir -p "${TEST_TEMP_DIR}/bin"
    cat > "${TEST_TEMP_DIR}/bin/mg-redact" <<'EOF'
#!/bin/bash
case "$*" in
    *--identity*) exec /usr/local/bin/mg-redact "$@" ;;
    *) exit 5 ;;
esac
EOF
    chmod +x "${TEST_TEMP_DIR}/bin/mg-redact"
    MG_REDACT_BIN="${TEST_TEMP_DIR}/bin/mg-redact" \
        run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    assert_failure
    [[ "${output}" == *"structural redaction failed"* ]]
    [ "$(count_files "${MOCK_COLLECTION_DIR}" "*.sanitizing")" -eq 0 ]
    assert_file_contains "${MOCK_COLLECTION_DIR}/crds/instance.yaml" "StructuralSecret123!"
}

@test "UT-MG-2839-006 [BR-PLATFORM-001.9]: sanitization is idempotent -- a second run changes nothing" {
    # Business Outcome: rerunning the sanitizer on already-sanitized data
    # must be a byte-identical no-op (masks are stable, the
    # automountServiceAccountToken marker round-trips, no rule churns
    # its own output).
    mkdir -p "${MOCK_COLLECTION_DIR}/datastorage"
    cat > "${MOCK_COLLECTION_DIR}/datastorage/config.yaml" <<EOF
password: "EmbApos'407Secret!"
automountServiceAccountToken: false
EOF
    cat > "${MOCK_COLLECTION_DIR}/datastorage/secrets.log" <<EOF
auth token=4070abc
auth accessToken=ShortAccessTok9
auth csrftoken=CsrfSecret99!
auth authorization: Basic dXNlcjpwYXNz
auth {\"authorization\": \"Basic abc\", \"b\": 2}
EOF
    cat > "${MOCK_COLLECTION_DIR}/datastorage/config.json" <<EOF
{"password":"Sec1","message":"bearer AbCdEfGhIjKlMnOpQrStUv x","nested":{"token":"t1"},"message2":"password=Alpha,RemainingSecret","message3":"authorization: Basic dXNlcjpwYXNz"}
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    cp -R "${MOCK_COLLECTION_DIR}/datastorage" "${TEST_TEMP_DIR}/snapshot"

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    # Byte-identical (the image has no diff(1); compare md5 manifests)
    run bash -c "cd '${TEST_TEMP_DIR}/snapshot' && find . -type f -exec md5sum {} + | sort"
    local snapshot_manifest="${output}"
    run bash -c "cd '${MOCK_COLLECTION_DIR}/datastorage' && find . -type f -exec md5sum {} + | sort"
    [ "${output}" = "${snapshot_manifest}" ]
    rm -rf "${TEST_TEMP_DIR}/snapshot"
}

@test "UT-MG-2839-007 [BR-PLATFORM-001.9]: unparseable YAML falls back to free-text redaction" {
    # Business Outcome: the clusterroles.yaml collector fallback pipes
    # kubectl output through grep and can emit unparseable fragments;
    # those files must still be redacted via the free-text rules.
    mkdir -p "${MOCK_COLLECTION_DIR}/rbac"
    cat > "${MOCK_COLLECTION_DIR}/rbac/clusterroles.yaml" <<EOF
  name: kubernaut-admin
  password: FragmentSecret99!
rules:
  token=FragmentToken88abc
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    local f="${MOCK_COLLECTION_DIR}/rbac/clusterroles.yaml"
    assert_file_not_contains "${f}" "FragmentSecret99!"
    assert_file_not_contains "${f}" "FragmentToken88abc"
    assert_file_contains "${f}" "kubernaut-admin"
    assert_file_contains "${f}" "password: ********"
}

@test "UT-MG-2839-008 [BR-PLATFORM-001.9]: a clean parsed file never enters the free-text rules" {
    # Business Outcome (CodeRabbit r4985550058): the free-text rules are
    # dispatched by PARSE SUCCESS, not by whether redaction changed the
    # file. An already-clean structured document (parse ok, no changes)
    # must skip them entirely -- otherwise the file-wide value: rule
    # masks non-secret members ('true' under PLAIN_PARAM) and breaks the
    # clean-file guarantee. The file must also keep its original bytes.
    mkdir -p "${MOCK_COLLECTION_DIR}/crds"
    cat > "${MOCK_COLLECTION_DIR}/crds/params.yaml" <<EOF
params:
  - name: REDIS_PASSWORD
    value: '********'
  - name: PLAIN_PARAM
    value: 'true'
EOF
    cp "${MOCK_COLLECTION_DIR}/crds/params.yaml" "${TEST_TEMP_DIR}/params-original.yaml"

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    # The non-secret member survives; the pre-masked member is untouched
    assert_file_contains "${MOCK_COLLECTION_DIR}/crds/params.yaml" "value: 'true'"
    assert_file_contains "${MOCK_COLLECTION_DIR}/crds/params.yaml" "value: '********'"
    # Clean file keeps its ORIGINAL bytes (identity == redacted -> no rewrite)
    run md5sum "${MOCK_COLLECTION_DIR}/crds/params.yaml"
    local after="${output%% *}"
    run md5sum "${TEST_TEMP_DIR}/params-original.yaml"
    [ "${output%% *}" = "${after}" ]
}

@test "UT-MG-2839-009 [BR-PLATFORM-001.9]: duplicate mapping members abort the run (fail-closed)" {
    # Business Outcome (CodeRabbit r4985857295 -> r4987802096/r4987814291):
    # parsers collapse duplicate members last-wins, and the free-text
    # fallback cannot guarantee complete masking of what the parser
    # decodes (escaped keys like pass\u0077ord, block scalars). Duplicate
    # members are rejected with a DISTINCT exit code and the run ABORTS
    # -- no archive, loud error (JSON object_pairs_hook; YAML custom
    # SafeLoader).
    mkdir -p "${MOCK_COLLECTION_DIR}/datastorage"
    cat > "${MOCK_COLLECTION_DIR}/datastorage/dup.json" <<EOF
{"password":"FirstSecret99!","password":"SecondSecret88!"}
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    assert_failure
    [[ "${output}" == *"duplicate mapping members"* ]]
    # Fail-closed: no rewrite happened -- the original bytes remain
    # (and gather.sh's gate prevents any archive over them)
    assert_file_contains "${MOCK_COLLECTION_DIR}/datastorage/dup.json" "FirstSecret99"
    [ "$(count_files "${MOCK_COLLECTION_DIR}" "*.sanitizing")" -eq 0 ]
}

@test "UT-MG-2839-009b [BR-PLATFORM-001.9]: escaped duplicate JSON keys abort the run independently" {
    # CodeRabbit r4988186890: the sanitizer aborts at the FIRST duplicate
    # file it finds, so each duplicate shape is tested in ISOLATION. This
    # is the escaped-key file alone: the decoder resolves pass\u0077ord to
    # password (a duplicate), and the free-text fallback could never
    # decode it -- fail closed.
    mkdir -p "${MOCK_COLLECTION_DIR}/datastorage"
    cat > "${MOCK_COLLECTION_DIR}/datastorage/esc.json" <<'EOF'
{"pass\u0077ord":"HiddenCredential99","password":"x"}
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    assert_failure
    [[ "${output}" == *"duplicate mapping members"* ]]
    assert_file_contains "${MOCK_COLLECTION_DIR}/datastorage/esc.json" "HiddenCredential99"
    [ "$(count_files "${MOCK_COLLECTION_DIR}" "*.sanitizing")" -eq 0 ]
}

@test "UT-MG-2839-009c [BR-PLATFORM-001.9]: duplicate YAML keys abort the run independently" {
    mkdir -p "${MOCK_COLLECTION_DIR}/datastorage"
    cat > "${MOCK_COLLECTION_DIR}/datastorage/dup.yaml" <<EOF
password: FirstYamlSecret77!
password: SecondYamlSecret66!
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    assert_failure
    [[ "${output}" == *"duplicate mapping members"* ]]
    assert_file_contains "${MOCK_COLLECTION_DIR}/datastorage/dup.yaml" "FirstYamlSecret77"
    [ "$(count_files "${MOCK_COLLECTION_DIR}" "*.sanitizing")" -eq 0 ]
}

@test "UT-MG-2839-012 [BR-PLATFORM-001.9]: secret literals in mapping keys are masked" {
    # Business Outcome (architecture review 6423493779): a ConfigMap data
    # member NAMED sk-proj-... carries the credential in the KEY --
    # value-only masking leaves it readable in an otherwise successful
    # bundle. Content patterns apply to mapping keys; masked keys are
    # idempotent.
    mkdir -p "${MOCK_COLLECTION_DIR}/config"
    cat > "${MOCK_COLLECTION_DIR}/config/cm.yaml" <<'EOF'
kind: ConfigMap
metadata:
  name: app-config
data:
  sk-proj-abc123def456ghi: api-key-material
  normal: postgresql://admin:KeyCred99@db/app
  password: normal-key
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    local f="${MOCK_COLLECTION_DIR}/config/cm.yaml"
    assert_file_not_contains "${f}" "abc123def456ghi"
    assert_file_not_contains "${f}" "KeyCred99"
    assert_file_contains "${f}" "sk-proj-[REDACTED]: api-key-material"
    assert_file_contains "${f}" "normal: postgresql://[REDACTED]:[REDACTED]@db/app"
    assert_file_contains "${f}" "password: '********'"
}

@test "UT-MG-2839-011 [BR-PLATFORM-001.9]: YAML merge keys keep structural redaction and explicit overrides" {
    # Business Outcome (CodeRabbit r4987802099): merge keys (<<) are
    # flattened by the parser, so merged Secret values MUST reach the
    # structural redactor (a broken loader would push them into the
    # fallback where an arbitrary key like `opaque` is never masked);
    # an explicit key overriding a merged key is valid YAML and must
    # not raise.
    mkdir -p "${MOCK_COLLECTION_DIR}/helm"
    cat > "${MOCK_COLLECTION_DIR}/helm/merged.yaml" <<'EOF'
kind: Secret
stringData:
  <<: {opaque: MergeCredential99}
---
tpl: &tpl {a: 1}
kind: ConfigMap
data:
  <<: *tpl
  a: 2
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    local f="${MOCK_COLLECTION_DIR}/helm/merged.yaml"
    assert_file_not_contains "${f}" "MergeCredential99"
    assert_file_contains "${f}" "'********'"
    # Explicit override of a merged key is valid -- not a duplicate
    assert_file_contains "${f}" "a: 2"
    assert_file_contains "${f}" "kind: ConfigMap"
}

@test "UT-MG-2839-010 [BR-PLATFORM-001.9]: credential-bearing YAML comments are stripped" {
    # Business Outcome (CodeRabbit r4985798483 sibling, r4985857299):
    # the parser drops comments, so a credential inside a comment is
    # invisible to the walker AND to the identity dump -- byte
    # preservation would ship it (Helm manifests carry comments). A
    # comment matching a credential pattern forces a rewrite with the
    # comment-stripped dump; clean comment-less files keep their bytes
    # (UT-MG-2839-008) and non-secret field names survive.
    mkdir -p "${MOCK_COLLECTION_DIR}/helm"
    cat > "${MOCK_COLLECTION_DIR}/helm/values.yaml" <<EOF
name: demo
# password=CommentSecret99
# postgresql://admin:ConnComment99@db/app
token_expiration_time: 3600
EOF
    cat > "${MOCK_COLLECTION_DIR}/helm/inline.yaml" <<EOF
automountServiceAccountToken: false # password=InlineSecret88
EOF
    mkdir -p "${MOCK_COLLECTION_DIR}/config"
    cat > "${MOCK_COLLECTION_DIR}/config/block.yaml" <<'EOF'
kind: ConfigMap
metadata:
  name: block-scalar
data:
  config: |
    token=abc
    automountServiceAccountToken: false
  quoted: |
    password="abc
    automountServiceAccountToken: false"
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    local f="${MOCK_COLLECTION_DIR}/helm/values.yaml"
    assert_file_not_contains "${f}" "CommentSecret99"
    assert_file_not_contains "${f}" "ConnComment99"
    # DD-PLATFORM-013: the Go walker PRESERVES comments and masks the
    # credential inside them in place (PyYAML dropped comments, forcing
    # the #2880 sweep to strip every comment from the file). The
    # comment lines survive, masked.
    assert_file_contains "${f}" "# password=********"
    assert_file_contains "${f}" "postgresql://[REDACTED]:[REDACTED]@db/app"
    assert_file_contains "${f}" "name: demo"
    assert_file_contains "${f}" "token_expiration_time: 3600"
    # Isolated inline-comment file (CodeRabbit r4988191033): the ONLY
    # credential is in the comment of a protected-field line, so the
    # test cannot pass via the other comments' rewrites -- the boolean
    # field must survive while the comment credential is masked in place
    local g="${MOCK_COLLECTION_DIR}/helm/inline.yaml"
    assert_file_not_contains "${g}" "InlineSecret88"
    assert_file_contains "${g}" "automountServiceAccountToken: false"
    assert_file_contains "${g}" "# password=********"
    # CodeRabbit r4988275197: an unquoted credential value ends at the
    # NEWLINE too (the forward walker initially only ended it at
    # space/tab, so a block scalar's next line got masked as part of the
    # value). Quoted values legitimately span newlines and mask whole.
    local b="${MOCK_COLLECTION_DIR}/config/block.yaml"
    assert_file_contains "${b}" "token=[REDACTED]"
    assert_file_contains "${b}" "automountServiceAccountToken: false"
    assert_file_not_contains "${b}" "token=abc"
    assert_file_contains "${b}" 'password="'
}

@test "UT-MG-2878-001 [BR-PLATFORM-001.9]: the mg-redact Go binary is wired into the sanitizer (DD-PLATFORM-013)" {
    # Wiring Manifest row: mg-redact is constructed by the Dockerfile's
    # builder stage (/usr/local/bin/mg-redact) and invoked by
    # sanitize-all.sh; the bats suite runs inside the real image, so this
    # proves the production dispatch path end-to-end.
    test -x /usr/local/bin/mg-redact
    run bash -c "echo 'token: probe' | /usr/local/bin/mg-redact text"
    assert_success
    [[ "${output}" == *"[REDACTED]"* ]]
}

@test "UT-MG-2878-002 [BR-PLATFORM-001.9]: connection strings with @ in the query keep host, path and query (r4989011464)" {
    # Business Outcome: net/url parsing masks ONLY the userinfo -- the
    # over-masking residual from #2880 (host/path/query lost when the
    # query contained an @) is fixed structurally; the diagnostic value
    # of the connection string survives for support engineers.
    mkdir -p "${MOCK_COLLECTION_DIR}/datastorage"
    cat > "${MOCK_COLLECTION_DIR}/datastorage/conn.yaml" <<'EOF'
db_url: postgresql://demo:pw@db/app?owner=a@b
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    local f="${MOCK_COLLECTION_DIR}/datastorage/conn.yaml"
    assert_file_not_contains "${f}" ":pw@"
    assert_file_contains "${f}" "postgresql://[REDACTED]:[REDACTED]@db/app?owner=a@b"
}

@test "UT-MG-2839-013 [BR-PLATFORM-001.9]: keys that redact to the same placeholder do not overwrite each other" {
    # Business Outcome (CodeRabbit r4989011468): two distinct input keys
    # can mask to the SAME placeholder (two email-named ConfigMap
    # members -> both '@[REDACTED]'; two token-named members -> both
    # '[REDACTED]'). A plain dict insertion would silently DROP the
    # first value -- a data-integrity loss in the shipped bundle.
    # Colliding keys get a deterministic '__N' suffix; masked output is
    # idempotent (the suffixed placeholder cannot rematch a pattern).
    mkdir -p "${MOCK_COLLECTION_DIR}/config"
    cat > "${MOCK_COLLECTION_DIR}/config/collide.yaml" <<'EOF'
kind: ConfigMap
metadata:
  name: collide
data:
  alice@example.com: first-value
  bob@example.org: second-value
  sk-proj-aaa111bbb222ccc: third-value
  sk-proj-ddd444eee555fff: fourth-value
  plain: survives
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    assert_success

    local f="${MOCK_COLLECTION_DIR}/config/collide.yaml"
    # Both members survive -- nothing silently dropped
    assert_file_contains "${f}" "first-value"
    assert_file_contains "${f}" "second-value"
    assert_file_contains "${f}" "third-value"
    assert_file_contains "${f}" "fourth-value"
    assert_file_contains "${f}" "plain: survives"
    # Placeholders disambiguated deterministically (PyYAML quotes keys
    # containing the @ / [ markers)
    assert_file_contains "${f}" "'@[REDACTED]'"
    assert_file_contains "${f}" "'@[REDACTED]__1'"
    assert_file_contains "${f}" "sk-proj-[REDACTED]:"
    assert_file_contains "${f}" "sk-proj-[REDACTED]__1:"
}

@test "UT-MG-2839-014 [BR-PLATFORM-001.9]: duplicate keys inside an inline merge source abort the run" {
    # Business Outcome (CodeRabbit r4989011472): the superclass flattens
    # an INLINE merge source (<<: {a: 1, a: 2}) without the dupe-reject
    # override, so the first member collapsed silently last-wins and a
    # fail-closed hole remained open (probe: exit 0, 'a: 2' only, pre-fix).
    # Each merge source is now checked for duplicates among its OWN
    # explicit keys; a legal explicit override of a merged key at the
    # outer level still passes (UT-MG-2839-011).
    mkdir -p "${MOCK_COLLECTION_DIR}/datastorage"
    cat > "${MOCK_COLLECTION_DIR}/datastorage/mergedup.yaml" <<'EOF'
kind: ConfigMap
metadata:
  name: merge-dup
data:
  <<: {opaque: MergeDupA, opaque: MergeDupB}
EOF

    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"

    assert_failure
    [[ "${output}" == *"duplicate mapping members"* ]]
    assert_file_contains "${MOCK_COLLECTION_DIR}/datastorage/mergedup.yaml" "MergeDupA"
    [ "$(count_files "${MOCK_COLLECTION_DIR}" "*.sanitizing")" -eq 0 ]
}

@test "UT-MG-2820-001 BR-PLATFORM-001.9: redaction preserves JSON log records" {
    local sample="${MOCK_COLLECTION_DIR}/sample.log"
    cat > "$sample" <<'JSON'
{"message":"connected","token":"abcdefghijklmnopqrstuv","dsn":"postgresql://test:secret@db:5432/events"}
{"message":"received","email":"engineer@example.com"}
JSON
    run bash "${SANITIZERS_DIR}/sanitize-all.sh" "${MOCK_COLLECTION_DIR}"
    [ "$status" -eq 0 ]
    jq -Rse 'split("\n") | if last == "" then .[:-1] else . end | map(fromjson) |
        length == 2 and
        .[0].message == "connected" and .[1].message == "received" and
        .[0].token == "[REDACTED]" and
        .[0].dsn == "postgresql://[REDACTED]:[REDACTED]@db:5432/events" and
        .[1].email == "@[REDACTED]"' "$sample"
}
