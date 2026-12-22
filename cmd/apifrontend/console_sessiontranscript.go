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

	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
)

// buildConsoleSessionTranscriptHandler constructs the #2903 Console
// session-transcript as-of read handler from the wired seams: the
// session-infra CRDSessionService (owner resolution + filtered transcript),
// the per-tool SAR authorizer (narrow kubernaut_get_session_transcript
// grant, AC-6) and the auditor.
//
// Fail-closed construction (the #2370 browser-safe cancel lineage): a
// session-infra-less deployment, and any construction error, return a nil
// handler — the route is not registered, never a local fallback. The error
// is logged, never swallowed silently (dimension 12: fail-open safety).
// The production SAR checker satisfies the capability seam directly
// (auditlifecycle lineage). Source is guarded above (the SessInfra nil
// check); the Authorizer type assertion is deliberately unguarded — a
// misconfigured Authorizer that does not implement the capability seam
// leaves a nil interface and NewService fails closed below, dropping the
// route with a log line rather than serving ungated reads.
func buildConsoleSessionTranscriptHandler(p routerBuildParams, logger logr.Logger) http.Handler {
	if p.HDeps.SessInfra == nil || p.HDeps.SessInfra.SessionService == nil {
		// A nil handler is the deliberate "route not registered" degradation
		// for a session-infra-less deployment (#2903), not an error.
		return nil
	}
	var authorizer sessiontranscript.Authorizer
	if capabilityAuthorizer, ok := p.HDeps.Authorizer.(sessiontranscript.Authorizer); ok {
		authorizer = capabilityAuthorizer
	}
	svc, err := sessiontranscript.NewService(sessiontranscript.Dependencies{
		Source:     sessiontranscript.NewCRDSessionSource(p.HDeps.SessInfra.SessionService),
		Authorizer: authorizer,
		Auditor:    p.HDeps.Auditor,
		Logger:     logger,
	})
	if err != nil {
		logger.Error(err, "Console session-transcript service construction failed; route not registered (fail closed)")
		return nil
	}
	return handler.NewConsoleSessionTranscriptHandler(svc, logger)
}
