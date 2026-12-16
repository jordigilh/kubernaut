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

// gatewayLogs receives every line the production gateway logger writes in
// this test process. loadGatewayConfig calls ctrl.SetLogger, which only
// takes effect once per process (controller-runtime v0.25.3 pkg/log
// deleg.go: Fulfill ignores later calls), so TestMain runs the loader once,
// before any test can log through ctrl.Log (Issue #2820 test plan §8.1).
var (
	gatewayLogs = &gatewayLogBuffer{}
	// gatewayStartupOutput is what loadGatewayConfig itself wrote.
	gatewayStartupOutput string
)

type gatewayLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *gatewayLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *gatewayLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "gateway-2820-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create temp dir: %v\n", err)
		os.Exit(1)
	}
	configPath := filepath.Join(dir, "gateway.yaml")
	if err := os.WriteFile(configPath, []byte("logging:\n  level: INFO\n"), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "write gateway config: %v\n", err)
		os.Exit(1)
	}
	// The bootstrap logger writes to stderr (as in production) so a loader
	// exit shows its reason; only the configured logger's lines are asserted.
	bootstrap := kubelog.NewLogger(kubelog.Options{ServiceName: kubelog.ServiceGateway})
	_, _, _ = loadGatewayConfig(configPath, bootstrap, gatewayLogs)
	gatewayStartupOutput = gatewayLogs.String()

	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// TestGatewayCmd is the Ginkgo bootstrap for package main's white-box specs.
func TestGatewayCmd(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Gateway cmd Suite")
}
