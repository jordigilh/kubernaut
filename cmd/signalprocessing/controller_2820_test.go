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
	internalconfig "github.com/jordigilh/kubernaut/internal/config"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"os"
	"path/filepath"
	"testing"
)

var (
	controllerLogs   logschema.Capture
	controllerLevel  = internalconfig.DefaultLoggingConfig().NewAtomicLevel()
	controllerReload func(string) error
)

// The delegating root logger can only be fulfilled once per process.
func TestMain(m *testing.M) {
	controllerReload = setupControllerLogger(controllerLevel, &controllerLogs)
	os.Exit(m.Run())
}
func TestControllerLogging(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "SignalProcessing command suite")
}

var _ = It("IT-SP-2820-001 [BR-LOG-001, BR-LOG-002] writes controller JSONL and reloads the level", func() {
	t := GinkgoT()
	t.Setenv("KUBERNAUT_CONTROLLER_NAMESPACE", "kubernaut-system")
	path := filepath.Join(t.TempDir(), "config.yaml")
	Expect(os.WriteFile(path, []byte("logging:\n  level: INFO\n"), 0600)).To(Succeed())
	loadSignalProcessingConfig(path, controllerLevel)
	logschema.CheckController(&controllerLogs, controllerReload, "signalprocessing", "Log level configured from config file")
})
