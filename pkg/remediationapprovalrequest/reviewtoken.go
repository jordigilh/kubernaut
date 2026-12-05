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

package remediationapprovalrequest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
)

// Reviewed-content binding for approval decisions (issue #2760, DD-AF-018).
//
// A reviewer reads a RemediationApprovalRequest through the API Frontend and
// then decides on it. The RAR name alone is not enough to bind those two
// steps: a delete/recreate between the read and the write resolves the same
// name to a different instance, and the decision would apply to content the
// reviewer never saw. ReviewToken derives an opaque value from the reviewed
// instance identity and spec, and VerifyReviewToken rejects a decision that
// does not name exactly that instance and content.
//
// The token is derived, never stored: no CRD, webhook, RBAC or audit schema
// changes are required. It excludes status on purpose, so a status update
// between review and decision (time remaining, conditions) does not
// invalidate a legitimate review.

// ErrStaleReview indicates that the presented review token does not name the
// instance and reviewed content the decision resolved to. Callers must treat
// it as a fail-closed denial and must not write a decision.
var ErrStaleReview = errors.New("reviewed content is stale")

// reviewTokenVersion is both the wire prefix and a hashed field. Bump it
// whenever the hashed field set or its canonicalization changes: the token is
// derived independently by the read and the decision, so a rolling deploy of
// two different field sets under one version would produce unexplainable
// stale-review denials instead of a clean incompatibility.
const reviewTokenVersion = "v1"

// reviewTokenPattern is the strict wire shape of a derived token. It is an
// allowlist: anything else is rejected before any Kubernetes read (SI-10,
// OWASP ASVS 5.0 2.2.1).
var reviewTokenPattern = regexp.MustCompile(`^` + reviewTokenVersion + `:[0-9a-f]{64}$`)

// reviewedContent is the canonical input of the binding digest. Only the
// instance identity and the immutable RAR spec are reviewed content.
type reviewedContent struct {
	Version string                                       `json:"version"`
	UID     string                                       `json:"uid"`
	Spec    remediationv1.RemediationApprovalRequestSpec `json:"spec"`
}

// ReviewToken derives the binding token for rar. The same instance and spec
// always produce the same token, including across JSON map iteration order,
// because encoding/json sorts map keys.
func ReviewToken(rar *remediationv1.RemediationApprovalRequest) (string, error) {
	if rar == nil {
		return "", fmt.Errorf("%w: approval request is nil", ErrStaleReview)
	}
	raw, err := json.Marshal(reviewedContent{
		Version: reviewTokenVersion,
		UID:     string(rar.UID),
		Spec:    rar.Spec,
	})
	if err != nil {
		return "", fmt.Errorf("derive review token: %w", err)
	}
	sum := sha256.Sum256(raw)
	return reviewTokenVersion + ":" + hex.EncodeToString(sum[:]), nil
}

// IsWellFormedReviewToken reports whether token has the derived wire shape.
func IsWellFormedReviewToken(token string) bool {
	return reviewTokenPattern.MatchString(token)
}

// VerifyReviewToken proves that token names rar's instance and reviewed
// content. A malformed or mismatched token is ErrStaleReview; the token value
// is never echoed in the error.
func VerifyReviewToken(rar *remediationv1.RemediationApprovalRequest, token string) error {
	if !IsWellFormedReviewToken(token) {
		return fmt.Errorf("%w: review token is not a valid reviewed-content token", ErrStaleReview)
	}
	expected, err := ReviewToken(rar)
	if err != nil {
		return err
	}
	if token != expected {
		return fmt.Errorf("%w: the approval request changed since it was reviewed", ErrStaleReview)
	}
	return nil
}
