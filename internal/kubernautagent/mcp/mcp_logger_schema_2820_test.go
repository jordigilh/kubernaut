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

package mcp_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"

	mcpinternal "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
)

// inlineLevelValuer2820 is an slog.LogValuer that resolves to a group
// carrying a reserved key.
type inlineLevelValuer2820 struct{}

func (inlineLevelValuer2820) LogValue() slog.Value {
	return slog.GroupValue(slog.String("level", "v"))
}

type mcpLogBuffer2820 struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *mcpLogBuffer2820) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *mcpLogBuffer2820) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Issue #2820 (DD-METRICS-002, BR-LOG-001, BR-LOG-004): the MCP SDK logs
// through the *slog.Logger WithMCPLogger installs (production wiring:
// BootstrapMCP from cmd/kubernautagent/routes.go with logger.WithName("mcp-sdk")).
// Those records go through logr's slog handler into KA's pkg/log logger, so
// they carry the same schema as every other KA line.
var _ = Describe("KA MCP SDK slog adapter writes the JSONL schema [Issue #2820]", func() {
	It("UT-KA-2820-001 [BR-LOG-001, BR-LOG-004]: records logged through ServerOptions.Logger decode to the five fields with service kubernautagent", func() {
		buf := &mcpLogBuffer2820{}
		logger := kubelog.NewLoggerWithAtomicLevel(kubelog.Options{
			ServiceName: kubelog.ServiceKubernautAgent,
			Output:      buf,
		}, zap.NewAtomicLevelAt(zap.InfoLevel))

		opts := &mcpsdk.ServerOptions{}
		mcpinternal.WithMCPLogger(logger.WithName("mcp-sdk"))(opts)
		Expect(opts.Logger).NotTo(BeNil())

		opts.Logger.Info("session connected", "session_id", "s-2820")
		opts.Logger.Error("jsonrpc2 internal error", "error", errors.New("simulated write failure"))
		kubelog.Sync(logger)

		lines := logschema.Lines(buf.String())
		info := logschema.FindByMessage(lines, "session connected")
		Expect(info).To(HaveLen(1), "got:\n%s", buf.String())
		Expect(info[0]).To(HaveKeyWithValue("logger", "kubernautagent.mcp-sdk"))
		errLines := logschema.FindByMessage(lines, "jsonrpc2 internal error")
		Expect(errLines).To(HaveLen(1), "got:\n%s", buf.String())
		Expect(errLines[0]).To(HaveKeyWithValue("level", "error"))
		Expect(errLines[0]).To(HaveKeyWithValue("error", "simulated write failure"))
		for _, line := range lines {
			Expect(logschema.CheckLine(line, kubelog.ServiceKubernautAgent)).To(Succeed())
		}
	})

	It("UT-KA-2820-001 [BR-LOG-004]: the SDK's own records keep one value per key (logging/setLevel through a real client session)", func() {
		buf := &mcpLogBuffer2820{}
		logger := kubelog.NewLoggerWithAtomicLevel(kubelog.Options{
			ServiceName: kubelog.ServiceKubernautAgent,
			Output:      buf,
		}, zap.NewAtomicLevelAt(zap.InfoLevel))
		server := mcpinternal.NewMCPServer(0, mcpinternal.WithMCPLogger(logger.WithName("mcp-sdk")))

		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)
		serverTransport, clientTransport := mcpsdk.NewInMemoryTransports()
		serverSession, err := server.Server().Connect(ctx, serverTransport, nil)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(serverSession.Close()).To(Succeed()) })
		client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "it-2820-client", Version: "0.0.1"}, nil)
		clientSession, err := client.Connect(ctx, clientTransport, nil)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(clientSession.Close()).To(Succeed()) })

		// The SDK logs "client log level set" with its own "level" attribute
		// (go-sdk v1.9.1 mcp/server.go setLevel), any client can send it.
		Expect(clientSession.SetLoggingLevel(ctx, &mcpsdk.SetLoggingLevelParams{Level: "debug"})).To(Succeed())
		kubelog.Sync(logger)

		lines := logschema.Lines(buf.String())
		set := logschema.FindByMessage(lines, "client log level set")
		Expect(set).To(HaveLen(1), "got:\n%s", buf.String())
		Expect(set[0]).To(HaveKeyWithValue("level", "info"), "the schema level stays the record's level")
		Expect(set[0]).To(HaveKeyWithValue("mcp_log_level", "debug"))
		for _, line := range lines {
			Expect(logschema.CheckLine(line, kubelog.ServiceKubernautAgent)).To(Succeed())
		}
	})

	It("UT-KA-2820-001 [BR-LOG-004]: every reserved key an SDK record carries is renamed, top level and via With", func() {
		buf := &mcpLogBuffer2820{}
		logger := kubelog.NewLoggerWithAtomicLevel(kubelog.Options{
			ServiceName: kubelog.ServiceKubernautAgent,
			Output:      buf,
		}, zap.NewAtomicLevelAt(zap.InfoLevel))
		opts := &mcpsdk.ServerOptions{}
		mcpinternal.WithMCPLogger(logger.WithName("mcp-sdk"))(opts)

		reserved := []any{"timestamp", "t", "level", "l", "message", "m", "service", "s",
			"schema_version", "v", "logger", "g", "caller", "c", "correlation_id", "x", "request_id", 7}
		opts.Logger.Info("all reserved keys", reserved...)
		opts.Logger.With("request_id", 8).Info("reserved via With")
		opts.Logger.WithGroup("grp").Info("grouped", "level", "nested")
		kubelog.Sync(logger)

		lines := logschema.Lines(buf.String())
		all := logschema.FindByMessage(lines, "all reserved keys")
		Expect(all).To(HaveLen(1), "got:\n%s", buf.String())
		for _, key := range []string{"mcp_timestamp", "mcp_log_level", "mcp_message", "mcp_service",
			"mcp_schema_version", "mcp_logger", "mcp_caller", "mcp_correlation_id", "mcp_request_id"} {
			Expect(all[0]).To(HaveKey(key))
		}
		Expect(all[0]).NotTo(HaveKey("correlation_id"))
		Expect(all[0]).NotTo(HaveKey("request_id"))
		with := logschema.FindByMessage(lines, "reserved via With")
		Expect(with).To(HaveLen(1))
		Expect(with[0]).To(HaveKeyWithValue("mcp_request_id", BeNumerically("==", 8)))
		Expect(logschema.FindByMessage(lines, "grouped")).To(HaveLen(1))

		// zapr writes the members of an empty-key group (and of an empty-key
		// LogValuer that resolves to a group) at the top level, so reserved
		// keys inside them must be renamed too.
		opts.Logger.Info("inline group", slog.Group("", slog.String("level", "x"), slog.String("request_id", "r")))
		opts.Logger.Info("inline valuer", slog.Any("", inlineLevelValuer2820{}))
		opts.Logger.With(slog.Group("", slog.String("service", "s"))).Info("inline With")
		kubelog.Sync(logger)
		lines = logschema.Lines(buf.String())
		inline := logschema.FindByMessage(lines, "inline group")
		Expect(inline).To(HaveLen(1), "got:\n%s", buf.String())
		Expect(inline[0]).To(HaveKeyWithValue("mcp_log_level", "x"))
		Expect(inline[0]).To(HaveKeyWithValue("mcp_request_id", "r"))
		valuer := logschema.FindByMessage(lines, "inline valuer")
		Expect(valuer).To(HaveLen(1), "got:\n%s", buf.String())
		Expect(valuer[0]).To(HaveKeyWithValue("mcp_log_level", "v"))
		inlineWith := logschema.FindByMessage(lines, "inline With")
		Expect(inlineWith).To(HaveLen(1), "got:\n%s", buf.String())
		Expect(inlineWith[0]).To(HaveKeyWithValue("mcp_service", "s"))
		for _, line := range lines {
			Expect(logschema.CheckLine(line, kubelog.ServiceKubernautAgent)).To(Succeed())
		}
	})
})
