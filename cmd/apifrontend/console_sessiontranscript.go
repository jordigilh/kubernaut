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

package main

import (
	"net/http"

	"github.com/go-logr/logr"
)

// buildConsoleSessionTranscriptHandler constructs the #2903 Console
// session-transcript as-of read handler from the wired seams (session
// service, per-tool SAR authorizer, auditor). A session-infra-less
// deployment is a valid construction — the route is not registered (the
// fail-closed family degradation), never a local fallback.
//
// RED PHASE SKELETON: returns a nil handler (route not registered) until
// the GREEN wiring lands in buildRouterConfig.
func buildConsoleSessionTranscriptHandler(p routerBuildParams, logger logr.Logger) (http.Handler, error) {
	return nil, nil //nolint:nilnil // RED skeleton: nil handler is a valid construction, see comment
}
