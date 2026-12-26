#!/usr/bin/env bash
# Copyright 2026 Jordi Gil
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

# Kubernaut CI must-gather failure-artifact publisher (Issue #2877)
# BR-PLATFORM-001.9; FedRAMP AU-9.
#
# Contract: a failed/cancelled CI job may ship ONLY must-gather bundles the
# producer (cmd/must-gather/gather.sh, fail-closed since #2839/#2876)
# validated end-to-end: sanitization passed, the secret-scanner gate passed,
# and the archive gate passed. A producer failure exits 1 AND deletes its
# archive, so an existing readable kubernaut-must-gather-*.tar.gz under the
# run's output root IS the producer's success receipt for that run (the
# invariant is "one job = one ephemeral runner = at most one producer per
# output dir" -- CI runners start empty, so no stale bundle from an earlier
# run can exist). This publisher re-runs the archive-gate check (readable
# listing + zero .pre-sanitize/.sanitizing entries) on every bundle before
# shipping it -- defense in depth against a bundle tampered with or replaced
# after the producer finished. The raw expanded collection tree (including a
# failed run's partially-sanitized leftovers) is NEVER archived or uploaded.
#
# If no bundle validates, a short text note is written instead, so artifact
# readers see an honest "no validated bundle" instead of a silently missing
# artifact. A bounded producer-status file (strict-format status lines
# extracted from run logs, never raw log content) is written whenever a
# run log exists -- see the status section below.
#
# Usage: publish_must_gather_bundles.sh LANE DEST_DIR [SEARCH_ROOT...]
#   LANE        label for artifact naming, e.g. "e2e-gateway" or
#               "integration-aianalysis"
#   DEST_DIR    workspace directory the upload step reads from (the files
#               land there as must-gather-${LANE}-<bundle-name>.tar.gz or
#               must-gather-unavailable-${LANE}.txt)
#   SEARCH_ROOT output roots to search for bundles, e.g.
#               /tmp/kubernaut-must-gather*
#
# Exit status: always 0. This script runs after the job has already failed
# (or been cancelled); a publisher crash must not mask that failure, so
# errors are logged, not propagated. No retries anywhere: the repo's stance
# is that retries mask flakes and destroy diagnostics.

set -uo pipefail

if [ $# -lt 2 ]; then
    echo "usage: publish_must_gather_bundles.sh LANE DEST_DIR [SEARCH_ROOT...]" >&2
    exit 0
fi

LANE="$1"
DEST_DIR="$2"
shift 2 || true

mkdir -p "${DEST_DIR}" || {
    echo "ERROR: cannot create destination directory ${DEST_DIR}; nothing will be uploaded." >&2
    exit 0
}

BUNDLE_GLOB='kubernaut-must-gather-*.tar.gz'
NOTE_FILE="${DEST_DIR}/must-gather-unavailable-${LANE}.txt"

# Collect candidate bundles AND producer run logs from the search roots.
# Roots that do not exist (e.g. an unexpanded glob when nothing was
# collected) are skipped, and both duplicate roots and duplicate candidate
# files are deduplicated, so overlapping/nested search globs never ship or
# count a bundle twice. Find errors are logged (naming the failed root) but
# do not abort the publisher.
declare -A seen_roots=()
declare -A seen_bundles=()
declare -a candidates=()
declare -A seen_runlogs=()
declare -a runlogs=()

# scan_root APPENDS root's candidate bundles to the candidates array,
# deduplicating. $2 is a stderr capture file; empty means pass find's
# errors straight through to the log (mktemp fallback). find errors never
# abort the publisher.
scan_root() {
    local root="$1" err_target="$2"
    while IFS= read -r -d '' bundle; do
        [ -n "${seen_bundles[${bundle}]:-}" ] && continue
        seen_bundles["${bundle}"]=1
        candidates+=("${bundle}")
    done < <(if [ -n "${err_target}" ]; then
                 find "${root}" -type f -name "${BUNDLE_GLOB}" -print0 2>"${err_target}" || true
             else
                 find "${root}" -type f -name "${BUNDLE_GLOB}" -print0 || true
             fi)
}

for root in "$@"; do
    [ -e "${root}" ] || continue
    [ -n "${seen_roots[${root}]:-}" ] && continue
    seen_roots["${root}"]=1
    # Capture find's stderr instead of discarding it: a skipped bundle is
    # a silent failure otherwise. If mktemp itself fails (e.g. /tmp full),
    # degrade to passing find's errors through inline -- still observable.
    find_err=$(mktemp 2>/dev/null) || find_err=""
    [ -n "${find_err}" ] || echo "⚠️  mktemp failed; find errors under ${root} (if any) appear inline." >&2
    scan_root "${root}" "${find_err}"
    if [ -n "${find_err}" ]; then
        if [ -s "${find_err}" ]; then
            echo "⚠️  find reported errors under search root ${root} (bundles there were NOT considered):" >&2
            cat "${find_err}" >&2
        fi
        rm -f "${find_err}"
    fi
    # Run logs (beside collections, written by RunMustGatherImage) carry
    # the producer's terminal status; extracted below, bounded by format.
    while IFS= read -r -d '' runlog; do
        [ -n "${seen_runlogs[${runlog}]:-}" ] && continue
        seen_runlogs["${runlog}"]=1
        runlogs+=("${runlog}")
    done < <(find "${root}" -type f -name "must-gather-run.log" -print0 || true)
done

# Archive-gate re-verification (mirrors gather.sh's final gate): the listing
# must be readable AND contain zero unsanitized leftovers. No grep -q: it
# exits on first match and SIGPIPEs the producer side under pipefail,
# turning a match into a false "clean" (see gather.sh's note on this).
verify_bundle() {
    local bundle="$1"
    local listing leftovers
    listing=$(env -u TAR_OPTIONS tar --quoting-style=literal -tzf "${bundle}" 2>/dev/null) || return 1
    leftovers=$(printf '%s\n' "${listing}" | grep -E '\.(pre-sanitize|sanitizing)$' || true)
    [ -z "${leftovers}" ] || return 1
    return 0
}

SHIPPED=0
declare -A seen_targets=()
for bundle in "${candidates[@]:-}"; do
    [ -n "${bundle}" ] || continue
    target="${DEST_DIR}/must-gather-${LANE}-$(basename "${bundle}")"
    # Two different bundles (different source dirs) can share a
    # basename; disambiguate with a hash of the FULL source path
    # (unique per candidate) before .tar.gz so the upload pattern
    # (must-gather-*.tar.gz) still matches. Loop-guarded so a hashed
    # target can itself never silently overwrite a prior one.
    if [ -n "${seen_targets[${target}]:-}" ] && [ "${seen_targets[${target}]}" != "${bundle}" ]; then
        target="${target%.tar.gz}-$(printf '%s' "${bundle}" | cksum | tr -d ' ' | cut -c1-8).tar.gz"
        while [ -n "${seen_targets[${target}]:-}" ] && [ "${seen_targets[${target}]}" != "${bundle}" ]; do
            target="${target%.tar.gz}-x.tar.gz"
        done
    fi
    seen_targets["${target}"]="${bundle}"
    # Copy-then-verify-then-rename: the bytes that ship are exactly the
    # bytes the gate re-check ran over (no verify/copy TOCTOU), and a
    # failed cp (e.g. disk full) leaves no truncated bundle behind.
    tmp="${target}.verifying"
    if cp "${bundle}" "${tmp}"; then
        if verify_bundle "${tmp}"; then
            if mv "${tmp}" "${target}"; then
                echo "✅ Shipped gate-verified bundle: ${target}"
                SHIPPED=$((SHIPPED + 1))
            else
                rm -f "${tmp}"
                echo "⚠️  Could not move the verified bundle into place at ${target}; skipping it." >&2
            fi
        else
            rm -f "${tmp}"
            echo "🚫 Rejected bundle ${bundle}: failed the archive-gate re-check (unreadable, or contains .pre-sanitize/.sanitizing leftovers)." >&2
        fi
    else
        rm -f "${tmp}"
        echo "⚠️  Could not copy bundle ${bundle}; skipping it." >&2
    fi
done

# Bounded producer-outcome publication (#2938-on-#2937 finding): a run log
# is the only record of why the producer failed closed (multi-proc Ginkgo
# output never reaches the job log), but it is raw container output -- so
# only strict-format status lines ship: ^MUST-GATHER-STATUS:
# reason=[a-z-]+$ (fixed strings emitted by gather.sh; any deviating line
# is dropped). A run log with no status line is recorded as an interrupted
# run, keeping it distinguishable from "must-gather never ran".
STATUS_FILE="${DEST_DIR}/must-gather-producer-status-${LANE}.txt"
STATUS_TEXT=""
for runlog in "${runlogs[@]:-}"; do
    [ -n "${runlog}" ] || continue
    dir=$(dirname "${runlog}")
    lines=$(LC_ALL=C grep -aE '^MUST-GATHER-STATUS: reason=[a-z-]+$' "${runlog}" 2>/dev/null || true)
    if [ -n "${lines}" ]; then
        # One entry per conforming line: gather.sh emits at most one per
        # exit, and any conforming line ships (format-bounded, not
        # enum-validated).
        while IFS= read -r line; do
            [ -n "${line}" ] || continue
            printf -v entry '%s: %s\n' "${dir}" "${line}"
            STATUS_TEXT+="${entry}"
        done <<< "${lines}"
    else
        printf -v entry '%s: no terminal status (run interrupted, killed, or pre-marker image)\n' "${dir}"
        STATUS_TEXT+="${entry}"
    fi
done
if [ -n "${STATUS_TEXT}" ]; then
    if printf '%s' "${STATUS_TEXT}" > "${STATUS_FILE}"; then
        echo "📋 Published bounded producer status: ${STATUS_FILE}"
    else
        echo "⚠️  Could not write the producer-status file ${STATUS_FILE}." >&2
    fi
fi

if [ "${SHIPPED}" -eq 0 ]; then
    # Producer-outcome block only when outcomes exist -- an empty block
    # would read as a truncated embed when must-gather never ran.
    NOTE_STATUS_BLOCK=""
    if [ -n "${STATUS_TEXT}" ]; then
        NOTE_STATUS_BLOCK="
Producer outcome(s) -- bounded status lines only; raw run logs are never
uploaded (must-gather-run.log is runner-local and does not survive
teardown):
${STATUS_TEXT}"
    fi
    if cat > "${NOTE_FILE}" <<EOF
No validated must-gather bundle was available for this run (lane: ${LANE}).

Possible reasons:
- The must-gather producer failed closed (sanitization or archive gate
  refusal) and deleted its archive -- its raw expanded tree is
  intentionally NOT uploaded (issue #2877, BR-PLATFORM-001.9).
- The job failed before must-gather ran (e.g. a BeforeSuite failure), or
  must-gather produced no bundle for this lane.
${NOTE_STATUS_BLOCK}
Raw expanded must-gather trees are never uploaded as CI artifacts.
EOF
    then
        echo "⚠️  No validated must-gather bundle found; wrote ${NOTE_FILE} instead."
    else
        echo "ERROR: could not write the unavailable note ${NOTE_FILE} -- nothing will explain the missing artifact." >&2
    fi
fi

echo "📋 Publisher summary: ${SHIPPED} gate-verified bundle(s) shipped for lane ${LANE}."
exit 0
