/*
Copyright 2026 Jordi Gil.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package mustgather implements the must-gather support-bundle redaction
// rule set (BR-PLATFORM-001.9, DD-PLATFORM-013, Issue #2878).
//
// It is the single pattern owner for the diagnostic-bundle sanitizer that
// ships as the static `mg-redact` binary inside the must-gather image,
// replacing the #2839/#2876/#2880 hand-rolled sed/ERE and python/PyYAML
// redactors. The masking semantics are ported from redact_struct.py (the
// documented, adversarially-reviewed implementation) with one structural
// improvement: connection strings are parsed with net/url, which fixes the
// query-@ over-masking residual (CodeRabbit r4989011464 --
// postgresql://demo:pw@db/app?owner=a@b must keep host, path and query).
//
// Compliance: FedRAMP AU-9 (protection of audit information carried in the
// bundle), SI-10 (input validation -- parser-supplied value boundaries),
// SOC2 CC7.2 (sanitization must preserve forensic reconstruction value),
// OWASP ASVS V5/V8.3.
//
// Exit-code contract (mirrors redact_struct.py so sanitize-all.sh branches
// unchanged): 0 ok, 2 parse failure (caller falls back to free-text rules),
// 3 unexpected error after successful parse (caller fails closed),
// 4 duplicate mapping members (caller fails closed).
package mustgather

import "errors"

// ParseOutcome distinguishes the caller-visible exit-code contract.
type ParseOutcome int

const (
	// OutcomeOK is exit 0: the (possibly unchanged) document was produced.
	OutcomeOK ParseOutcome = iota
	// OutcomeParseFailure is exit 2: the input is not valid JSON/YAML; the
	// caller falls back to the free-text rules.
	OutcomeParseFailure
	// OutcomeDuplicateMembers is exit 4: duplicate mapping members; the
	// caller fails closed because the free-text fallback cannot guarantee
	// complete masking of what the parser decodes.
	OutcomeDuplicateMembers
)

// ErrDuplicateMembers reports duplicate mapping members (exit code 4).
var ErrDuplicateMembers = errors.New("duplicate mapping members")

// Masks pinned by the bats suite and the #2839 review history. Masked
// output must be idempotent under re-masking: mask literals never rematch
// any content pattern.
const (
	MaskPassword   = "********"
	MaskToken      = "[REDACTED]"
	MaskBase64     = "[REDACTED-BASE64]"
	MaskPrivateKey = "[REDACTED-PRIVATE-KEY]"
)
