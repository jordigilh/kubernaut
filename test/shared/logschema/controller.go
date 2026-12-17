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

package logschema

import (
	"bytes"
	"sync"

	. "github.com/onsi/gomega"
	ctrl "sigs.k8s.io/controller-runtime"
)

// Capture is safe for concurrent controller writes and test snapshots.
type Capture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *Capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *Capture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// CheckController exercises the installed process logger and its real watcher callback.
func CheckController(out interface{ String() string }, reload func(string) error, service, startup string) {
	logger := ctrl.Log.WithName("controllers").WithName("schema")
	logger.Info("controller ready")
	logger.V(1).Info("controller debug")
	before := Lines(out.String())
	Expect(reload("logging:\n  level: DEBUG")).To(Succeed())
	logger.V(1).Info("controller debug")
	Expect(reload("logging:\n  level: INFO")).To(Succeed())
	lines := Lines(out.String())
	Expect(FindByMessage(before, startup)).To(ContainElement(HaveKeyWithValue("log_level", "INFO")), out.String())
	Expect(FindByMessage(before, "controller ready")).To(ContainElement(HaveKeyWithValue("logger", "controllers.schema")))
	Expect(FindByMessage(lines, "controller debug")).To(ContainElement(HaveKeyWithValue("level", "debug")))
	Expect(FindByMessage(before, "controller debug")).To(BeEmpty())
	for _, line := range lines {
		Expect(CheckLine(line, service)).To(Succeed())
	}
}
