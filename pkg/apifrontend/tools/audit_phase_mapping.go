package tools

import "github.com/jordigilh/kubernaut/pkg/apifrontend/lifecyclephase"

// phaseOrder and resolvePhase delegate to the shared lifecyclephase package
// (see audit_phase_mapping.go's history): the agent tool layer and the Console
// correlation-ID lifecycle read (#2749) must group by the same vocabulary.

var phaseOrder = lifecyclephase.Order

func resolvePhase(eventType string) string {
	return lifecyclephase.Resolve(eventType)
}
