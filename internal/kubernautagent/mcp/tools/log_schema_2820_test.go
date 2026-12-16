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

package tools_test

import (
	"bytes"
	"context"
	"errors"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/audit"
	mcpinternal "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp"
	mcptools "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp/tools"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
)

// failingSignalResolver2820 makes resolveDiscoverySignal take its error path.
type failingSignalResolver2820 struct{}

func (failingSignalResolver2820) ResolveSignalContext(context.Context, string) (*katypes.SignalContext, error) {
	return nil, errors.New("datastorage unavailable")
}

type logBuffer2820 struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer2820) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer2820) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Issue #2820 (DD-METRICS-002 key rules, BR-LOG-004): zapr already writes
// `error` on Error(err, ...) with a non-nil err, so passing "error" again
// makes the line carry the key twice and DuckDB rejects the whole file.
var _ = Describe("KA discover_workflows signal-resolution failure line [Issue #2820, BR-LOG-004]", func() {
	It("UT-KA-2820-002: 'signal context resolution failed' carries one error key", func() {
		buf := &logBuffer2820{}
		logger := kubelog.NewLoggerWithAtomicLevel(kubelog.Options{
			ServiceName: kubelog.ServiceKubernautAgent,
			Output:      buf,
		}, zap.NewAtomicLevelAt(zap.InfoLevel))

		const rrID = "rr-2820-signal"
		sess := &mcpinternal.InteractiveSession{SessionID: "session-2820", CorrelationID: rrID, ActingUser: mcpinternal.UserInfo{Username: "alice"}}
		sessions := &mockSessionManager{isActive: true, getDriverResult: sess}
		// The logger is only installed with a non-nil audit store
		// (investigate.go WithAuditStore), the same as production.
		tool := mcptools.NewInvestigateTool(sessions, nil, &mockContextReconstructor{}, &discoveryAutoMgr2439{},
			mcptools.WithWorkflowCatalog(workflowCatalog2439{}),
			mcptools.WithSignalContextResolver(failingSignalResolver2820{}),
			mcptools.WithAuditStore(audit.NopAuditStore{}, logger))

		_, err := tool.Handle(context.Background(), mcptools.InvestigateInput{RRID: rrID, Action: mcptools.ActionDiscoverWorkflows}, mcpinternal.UserInfo{Username: "alice"})
		Expect(err).To(MatchError(ContainSubstring("resolve signal context")))
		kubelog.Sync(logger)

		lines := logschema.Lines(buf.String())
		found := logschema.FindByMessage(lines, "signal context resolution failed")
		Expect(found).To(HaveLen(1), "the error path must have run and logged, got:\n%s", buf.String())
		Expect(found[0]).To(HaveKeyWithValue("error", "datastorage unavailable"))
		Expect(found[0]).To(HaveKeyWithValue("rr_id", rrID))
		for _, line := range lines {
			if bytes.Contains([]byte(line), []byte(`signal context resolution failed`)) {
				dups, dupErr := logschema.DuplicateKeys([]byte(line))
				Expect(dupErr).NotTo(HaveOccurred())
				Expect(dups).To(BeEmpty(), "line: %s", line)
				Expect(logschema.CheckLine(line, kubelog.ServiceKubernautAgent)).To(Succeed())
			}
		}
	})
})
