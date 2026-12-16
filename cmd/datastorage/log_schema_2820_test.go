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
	"os"
	"path/filepath"
	"sync"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
)

type dsLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *dsLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *dsLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Issue #2820 (DD-METRICS-002 v1.7, BR-LOG-001, BR-LOG-004): DataStorage's
// loadRunConfig builds the service logger at the configured level. The spec
// runs the real loader with a temp config + secret files (CONFIG_PATH, as in
// production) and a buffer as the logger's output.
var _ = Describe("DataStorage service logger writes the JSONL schema [Issue #2820]", func() {
	It("IT-DS-2820-001 [BR-LOG-001, BR-LOG-004]: loadRunConfig lines carry the schema with service datastorage", func() {
		dir := GinkgoT().TempDir()
		dbSecret := filepath.Join(dir, "db-secret.yaml")
		Expect(os.WriteFile(dbSecret, []byte("password: db-pass\n"), 0o600)).To(Succeed())
		redisSecret := filepath.Join(dir, "redis-secret.yaml")
		Expect(os.WriteFile(redisSecret, []byte("password: redis-pass\n"), 0o600)).To(Succeed())
		configPath := filepath.Join(dir, "config.yaml")
		Expect(os.WriteFile(configPath, []byte(`
server:
  port: 8080
  host: "0.0.0.0"
  readTimeout: 30s
  writeTimeout: 30s
database:
  host: localhost
  port: 5432
  name: testdb
  user: testuser
  sslMode: disable
  maxOpenConns: 25
  maxIdleConns: 5
  connMaxLifetime: 5m
  connMaxIdleTime: 10m
  secretsFile: `+dbSecret+`
  passwordKey: password
redis:
  addr: localhost:6379
  db: 0
  secretsFile: `+redisSecret+`
  passwordKey: password
logging:
  level: info
  format: json
`), 0o600)).To(Succeed())
		GinkgoT().Setenv("CONFIG_PATH", configPath)

		buf := &dsLogBuffer{}
		cfg, _, _, logger, ok := loadRunConfig(logr.Discard(), buf)
		Expect(ok).To(BeTrue())
		Expect(cfg).NotTo(BeNil())
		kubelog.Sync(logger)

		lines := logschema.Lines(buf.String())
		// Emitted first: this line passed its own "service","data-storage"
		// pair before #2820.
		loaded := logschema.FindByMessage(lines, "Configuration loaded successfully (ADR-030)")
		Expect(loaded).To(HaveLen(1), "loadRunConfig output:\n%s", buf.String())
		Expect(loaded[0]).To(HaveKeyWithValue("log_level", "info"))
		for _, line := range lines {
			Expect(logschema.CheckLine(line, kubelog.ServiceDataStorage)).To(Succeed())
		}
		Expect(buf.String()).NotTo(ContainSubstring(`"msg":`))
		Expect(buf.String()).NotTo(ContainSubstring(`"ts":`))
	})
})
