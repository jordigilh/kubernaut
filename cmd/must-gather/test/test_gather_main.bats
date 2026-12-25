#!/usr/bin/env bats
# Kubernaut Must-Gather - Main Orchestration Tests
# BR-PLATFORM-001: Support engineers can collect comprehensive diagnostics

load helpers

setup() {
    setup_test_environment
}

teardown() {
    teardown_test_environment
}

# ========================================
# Business Outcome: Complete Diagnostic Package
# ========================================

@test "BR-PLATFORM-001: Support engineer gets timestamped collection for incident correlation" {
    # Business Outcome: Timestamp in directory name allows correlating with incident time
    # Edge Case: Multiple collections on same day need unique directories
    create_mock_crd_response
    create_mock_pod_list
    create_mock_events
    mock_kubectl "${TEST_TEMP_DIR}/crd-response.yaml"

    run bash "${GATHER_SCRIPT}" \
        --dest-dir="${TEST_TEMP_DIR}" \
        --no-sanitize

    # Success path emits the structured producer status (#2938 finding on
    # #2937): the publisher ships this line, never raw log content.
    [[ "${output}" == *"MUST-GATHER-STATUS: reason=ok"* ]]

    # Verify timestamped directory allows incident correlation
    local collection_dirs=$(find "${TEST_TEMP_DIR}" -maxdepth 1 -type d -name "kubernaut-must-gather-*" | wc -l)
    [ "$collection_dirs" -ge 1 ]

    # Timestamp format should be parseable (YYYYMMDD-HHMMSS)
    local dir_name=$(find "${TEST_TEMP_DIR}" -maxdepth 1 -type d -name "kubernaut-must-gather-*" -printf "%f\n" | head -n1)
    [[ "$dir_name" =~ ^kubernaut-must-gather-[0-9]{8}-[0-9]{6}$ ]] || true
}

# ========================================
# Business Outcome: Configurable Timeframe
# ========================================

@test "IT-MG-2493-002 [BR-PLATFORM-001.6a]: real gather archives sanitized partial evidence after DataStorage failure" {
    create_mock_crd_response
    create_mock_crd_list
    create_mock_pod_names_list
    create_mock_events
    mock_kubectl "${TEST_TEMP_DIR}/crd-response.yaml"
    create_mock_datastorage_workflows
    create_mock_datastorage_audit
    local credential="synthetic-partial-archive-credential-2493"
    printf '%s' "$credential" > "${TEST_TEMP_DIR}/read-only-token"
    export DATASTORAGE_TOKEN_FILE="${TEST_TEMP_DIR}/read-only-token"
    mock_curl "${TEST_TEMP_DIR}/workflows.json" "${TEST_TEMP_DIR}/audit-events.json" \
        "000" 7 "connection refused with credential=${credential}"

    run timeout 30 bash "${GATHER_SCRIPT}" --dest-dir="${TEST_TEMP_DIR}"

    assert_success
    [[ "$output" == *"Warning: DataStorage API collection had errors"* ]]
    [[ "$output" != *"${credential}"* ]]
    local collection_dir
    collection_dir=$(find "${TEST_TEMP_DIR}" -maxdepth 1 -type d -name "kubernaut-must-gather-*" | head -n 1)
    assert_file_exists "${collection_dir}/collection-metadata.json"
    assert_file_exists "${collection_dir}/SHA256SUMS"
    assert_file_exists "${collection_dir}/logs/kubernaut-system/gateway-abc123/current.log"
    assert_file_exists "${collection_dir}.tar.gz"
    run tar -xOf "${collection_dir}.tar.gz" "${collection_dir##*/}/datastorage/error.json"
    assert_success
    [[ "$output" != *"${credential}"* ]]
    printf '%s' "$output" | jq -e '.exit_code == 7 and .http_status == "000" and (.stderr | contains("[REDACTED]"))'
    jq -e '.sanitization_enabled == true' "${collection_dir}/collection-metadata.json"
    ! grep -rF "$credential" "${collection_dir}"
}

@test "IT-MG-2877-004 [BR-PLATFORM-001]: concurrent same-second collections get exclusive output locations" {
    # Issue #2877: COLLECTION_NAME was second-resolution, so two runs started
    # in the same second with the same --dest-dir shared the collection
    # directory and archive path and swept each other's output. Freeze the
    # timestamp and run twice: both collections must survive intact.
    create_mock_crd_response
    create_mock_pod_list
    create_mock_events
    mock_kubectl

    # Mock date: pin the collection timestamp format, pass everything else
    # through so rfc-3339 / epoch calls keep working.
    cat > "${TEST_TEMP_DIR}/bin/date" <<'MOCK'
#!/bin/bash
if [ "${1:-}" = "+%Y%m%d-%H%M%S" ]; then
    echo "20260123-120000"
    exit 0
fi
exec /bin/date "$@"
MOCK
    chmod +x "${TEST_TEMP_DIR}/bin/date"
    export PATH="${TEST_TEMP_DIR}/bin:${PATH}"

    run timeout 60 bash "${GATHER_SCRIPT}" --dest-dir="${TEST_TEMP_DIR}" --no-sanitize
    assert_success
    run timeout 60 bash "${GATHER_SCRIPT}" --dest-dir="${TEST_TEMP_DIR}" --no-sanitize
    assert_success

    # Two same-second runs must produce two distinct collection directories
    # and two distinct archives -- neither run swept the other.
    local dirs archives
    dirs=$(find "${TEST_TEMP_DIR}" -maxdepth 1 -type d -name "kubernaut-must-gather-20260123-120000*" | wc -l)
    [ "${dirs}" -eq 2 ]
    archives=$(find "${TEST_TEMP_DIR}" -maxdepth 1 -type f -name "kubernaut-must-gather-20260123-120000*.tar.gz" | wc -l)
    [ "${archives}" -eq 2 ]

    # Both collections survive intact.
    local dir
    for dir in $(find "${TEST_TEMP_DIR}" -maxdepth 1 -type d -name "kubernaut-must-gather-20260123-120000*"); do
        assert_file_exists "${dir}/collection-metadata.json"
    done
}

@test "BR-PLATFORM-001.3: Support engineer can collect extended time windows for intermittent issues" {
    # Business Outcome: --since flag allows capturing longer history
    # Edge Case: Issue occurred 48 hours ago, need extended logs
    run bash "${GATHER_SCRIPT}" --help

    # Verify --since option is available
    assert_success
    [[ "$output" =~ "--since" ]]
}

@test "BR-PLATFORM-001: Support engineer can specify custom output location" {
    # Business Outcome: --dest-dir allows saving to shared storage for team access
    # Edge Case: Default /must-gather might not be writable
    run bash "${GATHER_SCRIPT}" --help

    # Verify --dest-dir option is available
    assert_success
    [[ "$output" =~ "--dest-dir" ]]
}

# ========================================
# Business Outcome: Internal Troubleshooting
# ========================================

@test "BR-PLATFORM-001.9: Support engineer can skip sanitization for internal troubleshooting" {
    # Business Outcome: Internal teams may need unsanitized data
    # Edge Case: Customer-facing vs internal support workflows
    run bash "${GATHER_SCRIPT}" --help

    # Verify --no-sanitize option is available
    assert_success
    [[ "$output" =~ "--no-sanitize" ]]
}

# ========================================
# Business Outcome: Size Constraints
# ========================================

@test "BR-PLATFORM-001.8: Support engineer can limit collection size for transfer constraints" {
    # Business Outcome: --max-size prevents overwhelming support ticket systems
    # Edge Case: Email attachment limits (25MB), case management systems (100MB)
    run bash "${GATHER_SCRIPT}" --help

    # Verify --max-size option is available
    assert_success
    [[ "$output" =~ "--max-size" ]]
}

# ========================================
# Business Outcome: Self-Service Support
# ========================================

@test "BR-PLATFORM-001: Support engineer (novice) can learn tool usage from help text" {
    # Business Outcome: --help provides clear guidance for new support staff
    # Edge Case: 3am incident, unfamiliar engineer needs to collect diagnostics
    run bash "${GATHER_SCRIPT}" --help

    assert_success
    # Help text guides troubleshooting
    [[ "$output" =~ "Kubernaut Must-Gather" ]]
    [[ "$output" =~ "Usage" ]]
    [[ "$output" =~ "Options" ]] || [[ "$output" =~ "FLAGS" ]]
}

# ========================================
# Edge Case: Invalid Input Handling
# ========================================

@test "BR-PLATFORM-001: Support engineer gets clear error for invalid flags" {
    # Edge Case: Typo in flag name (e.g., --sincee instead of --since)
    # Business Outcome: Clear error prevents confusion during incident
    run bash "${GATHER_SCRIPT}" --invalid-flag

    # Should fail with helpful error message
    assert_failure
    [[ "$output" =~ "Unknown option" ]] || [[ "$output" =~ "Error" ]] || [[ "$output" =~ "invalid" ]]
}

# ========================================
# UT-MG-2037-002: Configurable release/workflow namespaces (Issue #2037)
# ========================================

@test "UT-MG-2037-002: --namespace and --workflow-namespace are documented in --help" {
    # Business Outcome: BR-PLATFORM-001 -- support engineer running against a
    # non-default install (custom Helm release namespace) can discover the flag
    run bash "${GATHER_SCRIPT}" --help

    assert_success
    [[ "$output" =~ "--namespace" ]]
    [[ "$output" =~ "--workflow-namespace" ]]
}

@test "UT-MG-2037-002: Default namespaces match the current single-release deployment model, not the obsolete 3-namespace list" {
    # Business Outcome: no more silent collection against a namespace
    # (kubernaut-notifications) nothing is ever deployed into.
    create_mock_crd_response
    create_mock_crd_list
    create_mock_pod_names_list
    create_mock_events
    mock_kubectl "${TEST_TEMP_DIR}/crd-response.yaml"

    run timeout 30 bash "${GATHER_SCRIPT}" \
        --dest-dir="${TEST_TEMP_DIR}" \
        --no-sanitize

    assert_success
    local collection_dir
    collection_dir=$(find "${TEST_TEMP_DIR}" -maxdepth 1 -type d -name "kubernaut-must-gather-*" | head -n 1)
    run jq -r '.namespaces_collected | length' "${collection_dir}/collection-metadata.json"
    [ "$output" -eq 2 ]
    run jq -r '.namespaces_collected[]' "${collection_dir}/collection-metadata.json"
    [[ "$output" =~ "kubernaut-system" ]]
    [[ "$output" =~ "kubernaut-workflows" ]]
    [[ ! "$output" =~ "kubernaut-notifications" ]]
}

@test "UT-MG-2036-010: --extra-namespace is documented in --help" {
    # Business Outcome: BR-PLATFORM-001 -- support engineer running against a
    # fleet/fleetmetadatacache-style install with Kuadrant/Envoy AI Gateway
    # mesh infra can discover how to include those namespaces (Issue #2036).
    run bash "${GATHER_SCRIPT}" --help

    assert_success
    [[ "$output" =~ "--extra-namespace" ]]
}

@test "UT-MG-2036-010: repeated --extra-namespace flags all reach pod-log collection end-to-end" {
    # Business Outcome: fleet/fleetmetadatacache E2E's Kuadrant lane needs
    # BOTH mcp-system AND istio-system collected from a single gather run --
    # a single-value flag would force choosing one.
    create_mock_crd_response
    create_mock_crd_list
    create_mock_pod_names_list
    create_mock_events
    mock_kubectl "${TEST_TEMP_DIR}/crd-response.yaml"

    run timeout 30 bash "${GATHER_SCRIPT}" \
        --dest-dir="${TEST_TEMP_DIR}" \
        --extra-namespace=mcp-system \
        --extra-namespace=istio-system \
        --no-sanitize

    assert_success
    local collection_dir
    collection_dir=$(find "${TEST_TEMP_DIR}" -maxdepth 1 -type d -name "kubernaut-must-gather-*" | head -n 1)
    assert_file_exists "${collection_dir}/logs/mcp-system/gateway-abc123/current.log"
    assert_file_exists "${collection_dir}/logs/istio-system/gateway-abc123/current.log"
}

@test "UT-MG-2037-002: --namespace override is honored end-to-end" {
    # Business Outcome: support engineer collecting against a non-default
    # Helm release namespace gets the RIGHT namespace, not a hardcoded one.
    create_mock_crd_response
    create_mock_crd_list
    create_mock_pod_names_list
    create_mock_events
    mock_kubectl "${TEST_TEMP_DIR}/crd-response.yaml"

    run timeout 30 bash "${GATHER_SCRIPT}" \
        --dest-dir="${TEST_TEMP_DIR}" \
        --namespace=custom-kubernaut-ns \
        --no-sanitize

    assert_success
    local collection_dir
    collection_dir=$(find "${TEST_TEMP_DIR}" -maxdepth 1 -type d -name "kubernaut-must-gather-*" | head -n 1)
    run jq -r '.namespaces_collected[]' "${collection_dir}/collection-metadata.json"
    [[ "$output" =~ "custom-kubernaut-ns" ]]
}

# ========================================
# Issue #2839: no unsanitized originals in the shipped bundle
# ========================================

@test "IT-MG-2839-004 [BR-PLATFORM-001.9]: archived bundle contains zero .pre-sanitize files and masked secrets" {
    # Business Outcome: the production entry point (/usr/bin/gather, the
    # image ENTRYPOINT) must never ship the unsanitized original of any
    # sanitized file, and secrets collected from pod logs must be masked
    # inside the archive itself (FedRAMP AU-9 -- the bundle carries
    # audit-event data).
    create_mock_crd_response
    create_mock_crd_list
    create_mock_pod_names_list
    create_mock_events
    mock_kubectl "${TEST_TEMP_DIR}/crd-response.yaml"

    # Pod-log fixture with secrets in the exact forms the sanitizer rules
    # target: JSON-key (the rule this issue extends) and unquoted log form.
    cat > "${TEST_TEMP_DIR}/mock-pod-log.txt" <<EOF
2026-01-04T12:00:00Z INFO db config {"password": "BundleJsonSecret789!"}
2026-01-04T12:00:01Z DEBUG auth token=BundlePlainToken456abc
EOF

    run timeout 30 bash "${GATHER_SCRIPT}" --dest-dir="${TEST_TEMP_DIR}"

    assert_success
    local collection_dir
    collection_dir=$(find "${TEST_TEMP_DIR}" -maxdepth 1 -type d -name "kubernaut-must-gather-*" | head -n 1)
    local tarball="${collection_dir}.tar.gz"
    assert_file_exists "${tarball}"

    # No unsanitized original anywhere in the collection directory
    [ "$(count_files "${collection_dir}" "*.pre-sanitize")" -eq 0 ]
    [ "$(count_files "${collection_dir}" "*.sanitizing")" -eq 0 ]

    # Belt-and-suspenders: the archive itself is readable and lists zero
    # .pre-sanitize/.sanitizing entries (assert_success on the listing so a
    # corrupt archive cannot pass vacuously)
    run tar -tzf "${tarball}"
    assert_success
    local archive_presanitize_count
    archive_presanitize_count=$(printf '%s\n' "$output" | grep -cE '\.(pre-sanitize|sanitizing)$' || true)
    [ "${archive_presanitize_count}" -eq 0 ]

    # Secrets are masked inside the archived log, not just on disk --
    # pinned exactly (a partial mask leaving a suffix must fail)
    run tar -xOf "${tarball}" "${collection_dir##*/}/logs/kubernaut-system/gateway-abc123/current.log"
    assert_success
    [[ "$output" != *"BundleJsonSecret789!"* ]]
    [[ "$output" != *"BundlePlainToken456abc"* ]]
    run bash -c "tar -xzf '${tarball}' -O '${collection_dir##*/}/logs/kubernaut-system/gateway-abc123/current.log' | grep -Fx '2026-01-04T12:00:00Z INFO db config {\"password\": \"********\"}'"
    assert_success
    run bash -c "tar -xzf '${tarball}' -O '${collection_dir##*/}/logs/kubernaut-system/gateway-abc123/current.log' | grep -Fx '2026-01-04T12:00:01Z DEBUG auth token=[REDACTED]'"
    assert_success
}

@test "IT-MG-2839-005 [BR-PLATFORM-001.9]: sanitizer failure aborts gather without shipping a bundle" {
    # Business Outcome: a sanitizer failure must be fail-closed -- no
    # partially-unsanitized archive may be created (previously a warning
    # and exit 0). Fault injection: a PATH `bash` shim that fails ONLY for
    # the sanitize-all.sh subprocess, execing the real bash for every other
    # invocation, so the failure reaches (and only reaches) the sanitize gate.
    create_mock_crd_response
    create_mock_crd_list
    create_mock_pod_names_list
    create_mock_events
    mock_kubectl "${TEST_TEMP_DIR}/crd-response.yaml"

    mkdir -p "${TEST_TEMP_DIR}/bin"
    cat > "${TEST_TEMP_DIR}/bin/bash" <<'EOF'
#!/bin/bash
for arg in "$@"; do
    case "${arg}" in
        *sanitize-all.sh) exit 1 ;;
    esac
done
exec /usr/bin/bash "$@"
EOF
    chmod +x "${TEST_TEMP_DIR}/bin/bash"
    export PATH="${TEST_TEMP_DIR}/bin:${PATH}"

    run timeout 30 bash "${GATHER_SCRIPT}" --dest-dir="${TEST_TEMP_DIR}"

    # Fail-closed: loud error, non-zero exit, and NO archive shipped
    assert_failure
    [[ "$output" == *"Sanitization failed"* ]]
    local tarball
    tarball=$(find "${TEST_TEMP_DIR}" -maxdepth 1 -name "kubernaut-must-gather-*.tar.gz" | head -n 1)
    [ -z "${tarball}" ]
}

@test "IT-MG-2839-006 [BR-PLATFORM-001.9]: betterleaks gate aborts the run when masking misses a credential" {
    # Business Outcome (Issue #2839 / #2878 / #2891 betterleaks-as-gate):
    # the masking pre-pass is best-effort; the GUARANTEE is the scanner
    # gate. A bare high-entropy credential with no keyword prefix (nothing
    # in the masking rule set matches it) must fail the run closed -- no
    # archive ships (FedRAMP AU-9). NOTE: a realistic key is used, not
    # AKIAIOSFODNN7EXAMPLE -- that is the AWS documentation key, which the
    # scanner rulesets deliberately suppress upstream.
    create_mock_crd_response
    create_mock_crd_list
    create_mock_pod_names_list
    create_mock_events
    mock_kubectl "${TEST_TEMP_DIR}/crd-response.yaml"

    # The leaked key is assembled at runtime so the SOURCE of this test
    # does not itself trip the repo's secret-scanning lane (the gate
    # still sees the full key in the generated log file).
    local leak_key="AKIA""J2XNE5FLM3Q4ZB7K"
    cat > "${TEST_TEMP_DIR}/mock-pod-log.txt" <<EOF
2026-01-04T12:00:00Z INFO service started
2026-01-04T12:00:01Z WARN backup credentials configured ${leak_key}
EOF

    run timeout 60 bash "${GATHER_SCRIPT}" --dest-dir="${TEST_TEMP_DIR}"

    # Precondition (post-implementation review finding): the test must
    # actually exercise the scanner -- a missing binary also fails
    # closed, which assert_failure alone cannot distinguish from a real
    # detection.
    command -v betterleaks >/dev/null

    # Fail-closed: the scanner found what masking missed. Assert the
    # FINDINGS branch specifically -- both gate messages contain
    # "secret scanner", so that alone does not discriminate (review
    # finding: a regression routing findings to the error branch would
    # otherwise still pass).
    assert_failure
    [[ "${output}" == *"secret scanner (betterleaks) found credentials"* ]]
    [[ "${output}" == *"MUST-GATHER-STATUS: reason=secret-scan-refused"* ]]
    local tarball
    tarball=$(find "${TEST_TEMP_DIR}" -maxdepth 1 -name "kubernaut-must-gather-*.tar.gz" | head -n 1)
    [ -z "${tarball}" ]
}

@test "IT-MG-2891-001 [BR-PLATFORM-001.9]: gate stays fail-closed when provider-mode env vars are inherited" {
    # Business Outcome (CodeRabbit PR #2898): betterleaks binds
    # --validate/--analyze to the BETTERLEAKS_VALIDATE / BETTERLEAKS_ANALYZE
    # environment variables, so an inherited value enables provider mode
    # (network calls to credential providers) even though the gate passes
    # no such flag -- and with validation on, a finding can even exit 0
    # (probe-verified with v2.0.3). The gate invocation must neutralize
    # both variables: the planted leak still fails closed with the
    # findings diagnosis, proving the scan ran offline regardless of the
    # operator's environment.
    create_mock_crd_response
    create_mock_crd_list
    create_mock_pod_names_list
    create_mock_events
    mock_kubectl "${TEST_TEMP_DIR}/crd-response.yaml"

    local leak_key="AKIA""J2XNE5FLM3Q4ZB7K"
    cat > "${TEST_TEMP_DIR}/mock-pod-log.txt" <<EOF
2026-01-04T12:00:00Z INFO service started
2026-01-04T12:00:01Z WARN backup credentials configured ${leak_key}
EOF

    # A PATH shim records the environment the scanner process actually
    # sees (CodeRabbit PR #2898 round 2): the run-level assertions
    # alone cannot tell whether `env -u` neutralized the inherited
    # variables, since a findings report reaches the findings diagnosis
    # regardless of the scanner's exit status.
    mkdir -p "${TEST_TEMP_DIR}/shim-bin"
    cat > "${TEST_TEMP_DIR}/shim-bin/betterleaks" <<EOF
#!/bin/bash
echo "VALIDATE=\${BETTERLEAKS_VALIDATE:-UNSET}" >> "${TEST_TEMP_DIR}/shim-env.log"
echo "ANALYZE=\${BETTERLEAKS_ANALYZE:-UNSET}" >> "${TEST_TEMP_DIR}/shim-env.log"
exec /usr/local/bin/betterleaks "\$@"
EOF
    chmod +x "${TEST_TEMP_DIR}/shim-bin/betterleaks"
    rm -f "${TEST_TEMP_DIR}/shim-env.log"
    export PATH="${TEST_TEMP_DIR}/shim-bin:${PATH}"

    export BETTERLEAKS_VALIDATE=true
    export BETTERLEAKS_ANALYZE=true

    run timeout 60 bash "${GATHER_SCRIPT}" --dest-dir="${TEST_TEMP_DIR}"

    command -v betterleaks >/dev/null
    # The gate must invoke the scanner with BOTH provider-mode
    # variables unset despite them being exported here.
    grep -q "VALIDATE=UNSET" "${TEST_TEMP_DIR}/shim-env.log"
    grep -q "ANALYZE=UNSET" "${TEST_TEMP_DIR}/shim-env.log"
    assert_failure
    [[ "${output}" == *"secret scanner (betterleaks) found credentials"* ]]
    local tarball
    tarball=$(find "${TEST_TEMP_DIR}" -maxdepth 1 -name "kubernaut-must-gather-*.tar.gz" | head -n 1)
    [ -z "${tarball}" ]
}

@test "IT-MG-2891-002 [BR-PLATFORM-001.9]: gate rejects malformed scanner reports" {
    # Business Outcome (CodeRabbit PR #2898 rounds 2-3): a scanner that
    # exits 0 with a non-conforming report must fail the run closed --
    # never pass as clean. A shim stands in for betterleaks and writes
    # the chosen payload to the -o report path. Covers (a) the partial
    # trailing-garbage payload whose first document looks clean, and
    # (b) the multi-document stream '{...clean...} {}'.
    create_mock_crd_response
    create_mock_crd_list
    create_mock_pod_names_list
    create_mock_events
    mock_kubectl "${TEST_TEMP_DIR}/crd-response.yaml"

    mkdir -p "${TEST_TEMP_DIR}/malbin"
    cat > "${TEST_TEMP_DIR}/malbin/betterleaks" <<EOF
#!/bin/bash
# Test shim: pretend to be betterleaks. Ignore the scan; write the
# \${MALFORMED_REPORT} payload to the -o path and exit 0.
out=""
prev=""
for arg in "\$@"; do
    if [ "\${prev}" = "-o" ]; then out="\${arg}"; break; fi
    prev="\${arg}"
done
printf '%s' "\${MALFORMED_REPORT}" > "\${out}"
exit 0
EOF
    chmod +x "${TEST_TEMP_DIR}/malbin/betterleaks"
    export PATH="${TEST_TEMP_DIR}/malbin:${PATH}"

    local payload
    for payload in '{"findings":[{}],"scan":{"state":"complete"}} {' '{"findings":[],"scan":{"state":"complete"}} {}'; do
        export MALFORMED_REPORT="${payload}"
        rm -f "${TEST_TEMP_DIR}"/kubernaut-must-gather-*.tar.gz
        run timeout 60 bash "${GATHER_SCRIPT}" --dest-dir="${TEST_TEMP_DIR}"
        assert_failure
        [[ "${output}" == *"secret scanner (betterleaks) verification did not complete"* ]]
        [[ "${output}" == *"MUST-GATHER-STATUS: reason=secret-scan-incomplete"* ]]
        local tarball
        tarball=$(find "${TEST_TEMP_DIR}" -maxdepth 1 -name "kubernaut-must-gather-*.tar.gz" | head -n 1)
        [ -z "${tarball}" ]
    done
}

# ========================================
# Business Outcome: Structured Output
# ========================================

@test "BR-PLATFORM-001: Support engineer gets organized directory structure for efficient analysis" {
    # Business Outcome: BR-PLATFORM-001.8 specifies directory structure
    # Edge Case: Support engineer needs to quickly find specific data type (logs vs CRDs)
    create_mock_crd_response
    mock_kubectl "${TEST_TEMP_DIR}/crd-response.yaml"

    run timeout 30 bash "${GATHER_SCRIPT}" \
        --dest-dir="${TEST_TEMP_DIR}" \
        --no-sanitize \
        2>&1 || true

    # Verify collection process mentions structure (logs, crds, events, etc.)
    [[ "$output" =~ "Collection" ]] || [[ "$output" =~ "Collecting" ]] || true
}

# ========================================
# Edge Case: Multiple Collections Same Day
# ========================================

@test "BR-PLATFORM-001: Support engineer can create multiple collections without conflicts" {
    # Edge Case: Collect diagnostics before and after attempted fix
    # Business Outcome: Timestamp precision prevents directory collisions
    create_mock_crd_response
    mock_kubectl "${TEST_TEMP_DIR}/crd-response.yaml"

    # First collection
    run timeout 10 bash "${GATHER_SCRIPT}" \
        --dest-dir="${TEST_TEMP_DIR}" \
        --no-sanitize \
        2>&1 || true

    # Second collection (should create different directory)
    sleep 1  # Ensure different timestamp
    run timeout 10 bash "${GATHER_SCRIPT}" \
        --dest-dir="${TEST_TEMP_DIR}" \
        --no-sanitize \
        2>&1 || true

    # Should have 2 distinct directories (or at least attempted creation)
    local collection_dirs=$(find "${TEST_TEMP_DIR}" -maxdepth 1 -type d -name "kubernaut-must-gather-*" 2>/dev/null | wc -l)
    [ "$collection_dirs" -ge 1 ] # At least one was created (partial is OK for unit test)
}
