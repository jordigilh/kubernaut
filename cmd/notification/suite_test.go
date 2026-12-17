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

// notificationLogs receives every line Notification's service-line logger
// (built in loadNotificationConfig) writes in this test process.
// loadNotificationConfig also calls ctrl.SetLogger, which only takes effect
// once per process (controller-runtime v0.25.3), so TestMain runs the loader
// once before any test can log through ctrl.Log (Issue #2820 test plan §8.1).
var (
	notificationLogs = &notificationLogBuffer{}
	// notificationStartupOutput is what loadNotificationConfig itself wrote.
	notificationStartupOutput string
	notificationReload        func(string) error
)

type notificationLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *notificationLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *notificationLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "notification-2820-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create temp dir: %v\n", err)
		os.Exit(1)
	}
	configPath := filepath.Join(dir, "notification.yaml")
	configYAML := `
datastorage:
  url: http://data-storage-service:8080
  healthUrl: http://data-storage-service:8080/health
  timeout: 10s
  buffer:
    bufferSize: 100
    batchSize: 10
    flushInterval: 1s
    maxRetries: 3
logging:
  level: INFO
`
	if err := os.WriteFile(configPath, []byte(configYAML), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "write notification config: %v\n", err)
		os.Exit(1)
	}
	// loadNotificationConfig exits the process without a controller
	// namespace (pkg/shared/scope); TestMain has no *testing.T, so os.Setenv.
	if err := os.Setenv("KUBERNAUT_CONTROLLER_NAMESPACE", "kubernaut-system"); err != nil {
		fmt.Fprintf(os.Stderr, "set controller namespace: %v\n", err)
		os.Exit(1)
	}
	// The bootstrap logger writes to stderr (as in production) so a loader
	// exit shows its reason; only the configured logger's lines are asserted.
	bootstrap := kubelog.NewLogger(kubelog.Options{ServiceName: kubelog.ServiceNotification})
	_, _, _, notificationReload = loadNotificationConfig(configPath, bootstrap, notificationLogs)
	notificationStartupOutput = notificationLogs.String()

	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// TestNotificationCmd is the Ginkgo bootstrap for package main's white-box specs.
func TestNotificationCmd(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Notification cmd Suite")
}
