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

package controllerlogs

import (
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	"io"
	ctrl "sigs.k8s.io/controller-runtime"
	"sync"
	"time"
)

type Capture struct{ logschema.Capture }

// ControllerOutput tees only the active spec's records into a capture.
type ControllerOutput struct {
	mu      sync.Mutex
	capture *Capture
	once    sync.Once
}

func (o *ControllerOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.capture != nil {
		return o.capture.Write(p)
	}
	return len(p), nil
}

func (o *ControllerOutput) Install(service string) {
	o.once.Do(func() {
		ctrl.SetLogger(kubelog.NewControllerLogger(kubelog.Options{ServiceName: service, Output: io.MultiWriter(GinkgoWriter, o)}, zap.NewAtomicLevel()))
	})
}

func (o *ControllerOutput) Start() *Capture {
	c := &Capture{}
	o.mu.Lock()
	o.capture = c
	o.mu.Unlock()
	DeferCleanup(func() {
		o.mu.Lock()
		o.capture = nil
		o.mu.Unlock()
	})
	return c
}

// ExpectReconcile requires the framework context before checking duplicate keys.
func (c *Capture) ExpectReconcile(service, message, name, namespace string) {
	Eventually(func(g Gomega) {
		for _, line := range logschema.Lines(c.String()) {
			entry, err := logschema.Decode(line)
			g.Expect(err).NotTo(HaveOccurred())
			if entry["message"] == message && entry["name"] == name && entry["namespace"] == namespace {
				g.Expect(entry["reconcileID"]).NotTo(BeEmpty())
				if service == kubelog.ServiceEffectivenessMonitor {
					g.Expect(entry["ea"]).To(Equal(name))
				}
				g.Expect(logschema.CheckLine(line, service)).To(Succeed())
				return
			}
		}
		g.Expect(false).To(BeTrue(), "missing %s for %s", message, name)
	}, 30*time.Second, 100*time.Millisecond).Should(Succeed())
}
