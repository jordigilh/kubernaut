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

package ka

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// toolErrorCodePattern matches KA's MCP wire error format
// "<code>: <message>" (internal/kubernautagent/mcp/tools/errors.go: every
// code is [a-z_]+). The parse target is the redacted tool-result text
// BEFORE the "kubernaut agent: %s" wrap, so the pattern is anchored at the
// start of the code (#2370 CodeRabbit F7).
var toolErrorCodePattern = regexp.MustCompile(`^([a-z_]+): (.*)$`)

// ToolError is a typed KA tool error: an MCP tool call that returned
// IsError with a parseable "<code>: <message>" wire text. Transport and
// unparseable errors are NOT ToolErrors, so callers can distinguish "KA
// answered with this code" from "we never got a KA answer" — the
// browser-safe cancel route relies on that distinction to map not_found to
// the idempotent success without ever classifying a transport failure as
// one (#2370 CodeRabbit F7).
type ToolError struct {
	Code    string
	Message string
}

// NewToolError constructs a ToolError. Message may include the trailing
// "(map[...])" details rendering KA appends.
func NewToolError(code, message string) *ToolError {
	return &ToolError{Code: code, Message: message}
}

// Error reproduces the exact wire text the pre-typed error carried
// ("kubernaut agent: <code>: <message>"), so text-based consumers (e.g.
// HandleReconnect's "not_driving" matching) are unchanged.
func (e *ToolError) Error() string {
	return fmt.Sprintf("kubernaut agent: %s: %s", e.Code, e.Message)
}

// ParseToolErrorText parses redacted KA tool-result text into a ToolError.
// Returns nil when the text does not carry a parseable code prefix — the
// caller then falls back to the generic error.
func ParseToolErrorText(redactedText string) *ToolError {
	m := toolErrorCodePattern.FindStringSubmatch(strings.TrimSpace(redactedText))
	if m == nil {
		return nil
	}
	return NewToolError(m[1], m[2])
}

// compile-time interface check.
var _ error = (*ToolError)(nil)

// AsToolError reports whether err is (or wraps) a *ToolError, returning it.
func AsToolError(err error) (*ToolError, bool) {
	var te *ToolError
	if errors.As(err, &te) {
		return te, true
	}
	return nil, false
}
