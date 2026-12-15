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
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	kubelog "github.com/jordigilh/kubernaut/pkg/log"
)

// kaLogs receives every line KA's production service logger (built in
// loadStartupConfig) writes in this test process, including the
// controller-runtime lines it registers with ctrl.SetLogger. ctrl.SetLogger
// only takes effect once per process (controller-runtime v0.25.3 pkg/log
// deleg.go), so TestMain runs the loader once, before any spec can log
// through ctrl.Log (Issue #2820 test plan §8.1).
var (
	kaLogs = &kaLogBuffer{}
	// kaStartupOutput is what loadStartupConfig itself wrote.
	kaStartupOutput string
)

type kaLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *kaLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *kaLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "kubernautagent-2820-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create temp dir: %v\n", err)
		os.Exit(1)
	}
	configPath := filepath.Join(dir, "config.yaml")
	llmRuntimePath := filepath.Join(dir, "llm-runtime.yaml")
	files := map[string]string{
		// The loader validates the config shape, not the provider name, and
		// never dials the endpoint.
		configPath:     "runtime:\n  logging:\n    level: INFO\n    format: json\nai:\n  llm:\n    provider: test-provider\n",
		llmRuntimePath: "model: test-model\nendpoint: http://127.0.0.1:1\n",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "write %s: %v\n", path, err)
			os.Exit(1)
		}
	}
	// The bootstrap logger writes to stderr (as in production) so a loader
	// exit shows its reason; only the configured logger's lines are asserted.
	bootstrap := kubelog.NewLogger(kubelog.Options{ServiceName: kubelog.ServiceKubernautAgent})
	_, _, _, _ = loadStartupConfig(configPath, llmRuntimePath, bootstrap, kaLogs)
	kaStartupOutput = kaLogs.String()

	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// TestKubernautAgentCmd is the Ginkgo bootstrap for package main's
// white-box test suite (unexported production functions such as
// buildLLMClientFromConfig, buildAnthropicNativeClient, and
// anthropicReasoningOptions require same-package test access, so this
// suite lives in `package main` rather than `main_test`). Per AGENTS.md
// ("Testing Requirements": Ginkgo/Gomega BDD is mandatory for business
// logic tests), this is the single RunSpecs entry point for every
// Describe/It block added under cmd/kubernautagent going forward.
func TestKubernautAgentCmd(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "KubernautAgent cmd Suite")
}
