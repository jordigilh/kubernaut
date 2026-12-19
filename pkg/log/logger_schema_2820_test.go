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

package log

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/shared/k8s/ownerchain"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
)

// Issue #2820 (DD-METRICS-002 v1.7, BR-LOG-001, BR-LOG-004): every line a
// pkg/log logger writes carries the flat schema (timestamp, level, service,
// message, schema_version) and nothing else under the old ts/msg keys. Every
// spec here decodes bytes the production encoder wrote into Options.Output.

// schemaBuffer is a concurrency-safe writer for Options.Output.
type schemaBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *schemaBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *schemaBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *schemaBuffer) lines() []string {
	return logschema.Lines(b.String())
}

// expectSchemaLines checks every captured line against the schema.
func expectSchemaLines(lines []string, service string) {
	ExpectWithOffset(1, lines).NotTo(BeEmpty())
	for _, line := range lines {
		ExpectWithOffset(1, logschema.CheckLine(line, service)).To(Succeed())
	}
}

// singleByMessage returns the one decoded line with the given message,
// asserting it was emitted (§5.3 emitted-first).
func singleByMessage(lines []string, message string) map[string]any {
	found := logschema.FindByMessage(lines, message)
	ExpectWithOffset(1, found).To(HaveLen(1), "expected the %q line to be emitted once, got lines:\n%s", message, strings.Join(lines, "\n"))
	return found[0]
}

// fakeAuditClient stands in for the DataStorage HTTP client (external
// dependency); the audit store under test is the real BufferedStore.
type fakeAuditClient struct{}

func (fakeAuditClient) StoreBatch(context.Context, []*ogenclient.AuditEventRequest) error {
	return nil
}

var _ = Describe("pkg/log JSONL schema [Issue #2820, DD-METRICS-002]", func() {
	var buf *schemaBuffer

	BeforeEach(func() {
		buf = &schemaBuffer{}
	})

	It("UT-LOG-2820-001 [BR-LOG-001, BR-LOG-004]: NewLoggerWithAtomicLevel writes timestamp, lowercase level, service, message and schema_version, no ts/msg", func() {
		logger := NewLoggerWithAtomicLevel(Options{ServiceName: ServiceGateway, Output: buf}, zap.NewAtomicLevelAt(zap.InfoLevel))
		logger.Info("schema probe", "k", "v")
		logger.Error(errors.New("boom"), "schema probe failed")
		Sync(logger)

		lines := buf.lines()
		info := singleByMessage(lines, "schema probe")
		Expect(info).To(HaveKeyWithValue("level", "info"))
		Expect(info).To(HaveKeyWithValue("service", "gateway"))
		Expect(info).To(HaveKeyWithValue("schema_version", "1"))
		Expect(info).To(HaveKeyWithValue("k", "v"))
		Expect(info["timestamp"]).To(BeAssignableToTypeOf(""))
		Expect(info).NotTo(HaveKey("ts"))
		Expect(info).NotTo(HaveKey("msg"))

		errLine := singleByMessage(lines, "schema probe failed")
		Expect(errLine).To(HaveKeyWithValue("level", "error"))
		Expect(errLine).To(HaveKeyWithValue("error", "boom"))

		expectSchemaLines(lines, ServiceGateway)
		Expect(buf.String()).NotTo(ContainSubstring(`"ts":`))
		Expect(buf.String()).NotTo(ContainSubstring(`"msg":`))
	})

	It("UT-LOG-2820-002 [BR-LOG-004]: the time encoder writes fixed-width UTC RFC 3339 with 9 fractional digits and byte order equals time order", func() {
		encoder := zapcore.NewJSONEncoder(baseZapConfig(Options{}, zap.NewAtomicLevelAt(zap.InfoLevel)).EncoderConfig)
		encode := func(t time.Time) string {
			out, err := encoder.EncodeEntry(zapcore.Entry{Time: t, Message: "t"}, nil)
			Expect(err).NotTo(HaveOccurred())
			defer out.Free()
			var entry map[string]any
			Expect(json.Unmarshal(out.Bytes(), &entry)).To(Succeed())
			ts, ok := entry["timestamp"].(string)
			Expect(ok).To(BeTrue(), "timestamp must be a string: %s", out.String())
			return ts
		}

		utc := time.Date(2026, 12, 10, 9, 0, 0, 120000000, time.UTC)
		Expect(encode(utc)).To(Equal("2026-12-10T09:00:00.120000000Z"), "trailing zeros are kept")
		Expect(encode(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC))).To(Equal("2026-12-10T09:00:00.000000000Z"))
		Expect(encode(time.Date(2026, 12, 10, 9, 0, 0, 1, time.UTC))).To(Equal("2026-12-10T09:00:00.000000001Z"))
		ist := time.FixedZone("IST", 5*3600+30*60)
		Expect(encode(time.Date(2026, 12, 10, 14, 30, 0, 5000, ist))).To(Equal("2026-12-10T09:00:00.000005000Z"),
			"non-UTC input is converted to UTC")
		Expect(encode(time.Date(2026, 12, 10, 1, 0, 0, 999999999, time.FixedZone("PST", -8*3600)))).To(Equal("2026-12-10T09:00:00.999999999Z"))

		// Times whose RFC3339Nano rendering has a different width (trailing
		// zeros trimmed) still sort by bytes in time order.
		var stamps []time.Time
		base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
		for _, ns := range []int{0, 1, 10, 100000, 120000000, 120000001, 900000000} {
			stamps = append(stamps, base.Add(time.Duration(ns)))
		}
		var encoded []string
		for _, t := range stamps {
			encoded = append(encoded, encode(t))
		}
		Expect(sort.StringsAreSorted(encoded)).To(BeTrue(), "fixed width keeps byte order = time order: %v", encoded)

		// The same encoder formats time.Time field values (zap has one
		// EncodeTime per encoder config, zapcore/json_encoder.go AppendTime),
		// so a field time is UTC with 9 digits too, not the caller's zone.
		fieldBuf := &schemaBuffer{}
		fieldLogger := NewLoggerWithAtomicLevel(Options{ServiceName: ServiceDataStorage, Output: fieldBuf}, zap.NewAtomicLevelAt(zap.InfoLevel))
		fieldLogger.Info("field time", "when", time.Date(2026, 12, 10, 14, 30, 0, 5000, ist))
		Sync(fieldLogger)
		Expect(singleByMessage(fieldBuf.lines(), "field time")).To(HaveKeyWithValue("when", "2026-12-10T09:00:00.000005000Z"))

		// 1000 consecutive real lines: every timestamp has the fixed form,
		// byte order is non-decreasing and matches the parsed time order.
		logger := NewLoggerWithAtomicLevel(Options{ServiceName: ServiceDataStorage, Output: buf}, zap.NewAtomicLevelAt(zap.InfoLevel))
		// One message per line: the production sampler keys on message+level
		// and would thin out 1000 identical messages.
		for i := 0; i < 1000; i++ {
			logger.Info(fmt.Sprintf("ordered-%04d", i))
		}
		Sync(logger)
		lines := buf.lines()
		Expect(lines).To(HaveLen(1000))
		var previous string
		var previousTime time.Time
		for _, line := range lines {
			entry, err := logschema.Decode(line)
			Expect(err).NotTo(HaveOccurred())
			ts := entry["timestamp"].(string)
			Expect(ts).To(MatchRegexp(logschema.TimestampPattern.String()))
			parsed, err := time.Parse(time.RFC3339Nano, ts)
			Expect(err).NotTo(HaveOccurred())
			Expect(ts >= previous).To(BeTrue(), "byte order regressed: %s after %s", ts, previous)
			Expect(parsed.Before(previousTime)).To(BeFalse())
			previous, previousTime = ts, parsed
		}
	})

	It("UT-LOG-2820-003 [BR-LOG-004]: service is the Options.ServiceName constant and does not change with WithName chains", func() {
		logger := NewLoggerWithAtomicLevel(Options{ServiceName: ServiceNotification, Output: buf}, zap.NewAtomicLevelAt(zap.InfoLevel))
		logger.WithName("controllers").WithName("NotificationRequest").Info("chained")
		logger.WithValues("component", "delivery").Info("with values")
		Sync(logger)

		lines := buf.lines()
		chained := singleByMessage(lines, "chained")
		Expect(chained).To(HaveKeyWithValue("service", "notification"))
		Expect(chained).To(HaveKeyWithValue("logger", "notification.controllers.NotificationRequest"),
			"names stay in the logger key, they never leak into service")
		Expect(singleByMessage(lines, "with values")).To(HaveKeyWithValue("service", "notification"))
		expectSchemaLines(lines, ServiceNotification)
	})

	It("UT-LOG-2820-004 [BR-LOG-004]: the audit store's 'Audit store initialized' line has no duplicate service key", func() {
		logger := NewLoggerWithAtomicLevel(Options{ServiceName: ServiceRemediationOrchestrator, Output: buf}, zap.NewAtomicLevelAt(zap.InfoLevel))
		store, err := audit.NewBufferedStore(fakeAuditClient{}, audit.DefaultConfig(), "remediation-orchestrator", logger.WithName("audit"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(store.Close()).To(Succeed()) })
		Sync(logger)

		lines := buf.lines()
		initialized := singleByMessage(lines, "Audit store initialized")
		Expect(initialized).To(HaveKeyWithValue("service", "remediationorchestrator"))
		for _, line := range lines {
			if strings.Contains(line, `"message":"Audit store initialized"`) {
				Expect(logschema.CheckLine(line, ServiceRemediationOrchestrator)).To(Succeed())
			}
		}
	})

	It("UT-LOG-2820-004 [BR-LOG-004]: the owner-chain resolver's service and depth lines have no duplicate key", func() {
		scheme := runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
		controller := true
		objects := []runtime.Object{
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "prod"},
				Spec:       corev1.ServiceSpec{Selector: map[string]string{"app": "web"}},
			},
			&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "web-abc-1", Namespace: "prod", Labels: map[string]string{"app": "web"},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-abc", Controller: &controller}},
			}},
			&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
				Name: "web-abc", Namespace: "prod",
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "web", Controller: &controller}},
			}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "prod"}},
		}
		k8s := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objects...).Build()

		// DEBUG so the resolver's V(1) traversal lines are written.
		logger := NewLoggerWithAtomicLevel(Options{ServiceName: ServiceGateway, Output: buf}, zap.NewAtomicLevelAt(zap.DebugLevel))
		resolver := ownerchain.NewK8sOwnerResolver(k8s, logger, ownerchain.WithFallbackReader(k8s))
		resolved, err := resolver.ResolveTopLevelOwnerIdentity(context.Background(), sharedtypes.OwnerChainEntry{
			Namespace: "prod", Kind: "Service", Name: "web", APIVersion: "v1",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(resolved.Kind).To(Equal("Deployment"))
		Sync(logger)

		lines := buf.lines()
		// Emitted first: the Service lookup line and the per-depth traversal
		// lines are the ones that passed `service` / `level` before #2820.
		singleByMessage(lines, "Service-to-workload traversal: resolved to pod")
		Expect(len(logschema.FindByMessage(lines, "Owner chain step"))).To(BeNumerically(">=", 2))
		expectSchemaLines(lines, ServiceGateway)
	})

	It("UT-LOG-2820-005 [BR-SECURITY-016, BR-LOG-005]: the security_event logger writes the schema envelope, unsampled, fixed at Info", func() {
		outFile := filepath.Join(GinkgoT().TempDir(), "security-events.jsonl")
		sec, err := buildSecurityEventLogger(Options{ServiceName: ServiceDataStorage}, []string{outFile})
		Expect(err).NotTo(HaveOccurred())
		const burst = 250
		for i := 0; i < burst; i++ {
			sec.Info("security_event", "event_id", fmt.Sprintf("id-%03d", i), "request_id", "req-1")
		}
		Expect(GetZapLogger(sec).Sync()).To(Succeed())
		Expect(GetZapLogger(sec).Level()).To(Equal(zap.InfoLevel))

		data, err := os.ReadFile(outFile)
		Expect(err).NotTo(HaveOccurred())
		lines := logschema.Lines(string(data))
		Expect(logschema.FindByMessage(lines, "security_event")).To(HaveLen(burst),
			"AU-2: one record per decision, the sampler is off on the dedicated logger")
		expectSchemaLines(lines, ServiceDataStorage)
	})

	It("UT-LOG-2820-006 [BR-LOG-001]: Development true writes console output, false writes the schema", func() {
		// pkg/log's own half of DD mechanism 4. Which KA config value maps
		// to Development is checked through KA's real loader in IT-KA-2820-001.
		console := NewLoggerWithAtomicLevel(Options{
			ServiceName: ServiceKubernautAgent,
			Development: true,
			Output:      buf,
		}, zap.NewAtomicLevelAt(zap.InfoLevel))
		console.Info("console probe")
		Sync(console)
		consoleLines := buf.lines()
		Expect(consoleLines).To(HaveLen(1))
		Expect(consoleLines[0]).To(ContainSubstring("console probe"))
		_, err := logschema.Decode(consoleLines[0])
		Expect(err).To(HaveOccurred(), "console output is not JSON (DD mechanism 4: exempt from the schema)")

		jsonBuf := &schemaBuffer{}
		jsonLogger := NewLoggerWithAtomicLevel(Options{
			ServiceName: ServiceKubernautAgent,
			Output:      jsonBuf,
		}, zap.NewAtomicLevelAt(zap.InfoLevel))
		jsonLogger.Info("json probe")
		Sync(jsonLogger)
		singleByMessage(jsonBuf.lines(), "json probe")
		expectSchemaLines(jsonBuf.lines(), ServiceKubernautAgent)
	})

	It("UT-LOG-2820-007 [BR-LOG-004]: the canonical service constants are the 12 cmd/ service directory names", func() {
		entries, err := os.ReadDir(filepath.Join("..", "..", "cmd"))
		Expect(err).NotTo(HaveOccurred())
		var dirs []string
		for _, entry := range entries {
			if entry.IsDir() && entry.Name() != "must-gather" {
				dirs = append(dirs, entry.Name())
			}
		}
		Expect(dirs).To(HaveLen(12))
		Expect(CanonicalServiceNames()).To(Equal(dirs), "os.ReadDir returns names sorted, the constant list is kept sorted too")
	})

	DescribeTable("UT-LOG-2820-008 [BR-LOG-004]: loggers built with each PR 1 service constant write the five fields and no duplicate key",
		func(service string) {
			logger := NewLoggerWithAtomicLevel(Options{ServiceName: service, Output: buf}, zap.NewAtomicLevelAt(zap.InfoLevel))
			logger.Info("service probe", "component", "probe")
			Sync(logger)
			singleByMessage(buf.lines(), "service probe")
			expectSchemaLines(buf.lines(), service)
		},
		Entry("gateway", ServiceGateway),
		Entry("datastorage", ServiceDataStorage),
		Entry("notification", ServiceNotification),
		Entry("kubernautagent", ServiceKubernautAgent),
	)
})

var _ = DescribeTable("UT-LOG-2820-022 [BR-LOG-001, BR-LOG-004] reports logger initialization failure before falling back",
	func(service string, development bool, wantService string) {
		cfg := baseZapConfig(Options{ServiceName: service, Development: development}, zap.NewAtomicLevel())
		// A missing parent makes zap fail to open the sink even as root.
		path := filepath.Join(GinkgoT().TempDir(), "missing", "service.log")
		cfg.OutputPaths = []string{path}
		var stderr bytes.Buffer
		logger := buildZapLogger(cfg, &stderr)

		lines := logschema.Lines(stderr.String())
		Expect(lines).To(HaveLen(1))
		Expect(logschema.CheckLine(lines[0], wantService)).To(Succeed())
		entry, err := logschema.Decode(lines[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(entry).To(HaveKeyWithValue("level", "error"))
		Expect(entry).To(HaveKeyWithValue("message", "failed to initialize logger"))
		Expect(entry).To(HaveKeyWithValue("error", ContainSubstring(path)))
		Expect(logger.Core().Enabled(zap.ErrorLevel)).To(BeFalse())
	},
	Entry("production", ServiceAPIFrontend, false, "apifrontend"),
	Entry("development", ServiceFleetMetadataCache, true, "fleetmetadatacache"),
	Entry("unnamed caller", "", false, "unknown"),
)
