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
	"github.com/jordigilh/kubernaut/test/shared/logschema"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
)

var _ = Describe("Controller logging", func() {
	It("UT-LOG-2820-020 [BR-LOG-001, BR-LOG-002] keeps Kubernetes metadata and a live level", func() {
		var out bytes.Buffer
		level := zap.NewAtomicLevel()
		logger := NewControllerLogger(Options{ServiceName: ServiceNotification, Output: &out}, level)
		pod := &corev1.Pod{}
		pod.Name = "worker"
		logger.V(1).Info("probe", "pod", pod)
		before := out.String()
		level.SetLevel(zap.DebugLevel)
		logger.V(1).Info("probe", "pod", pod)
		lines := logschema.Lines(out.String())
		Expect(logschema.FindByMessage(lines, "probe")).To(ConsistOf(HaveKeyWithValue("pod", Equal(map[string]any{"name": "worker"}))))
		Expect(before).To(BeEmpty())
		Expect(logschema.CheckLine(lines[0], ServiceNotification)).To(Succeed())
	})
	It("UT-LOG-2820-021 [BR-LOG-004] detects repeated reconcile fields", func() {
		var out bytes.Buffer
		logger := NewControllerLogger(Options{ServiceName: ServiceNotification, Output: &out}, zap.NewAtomicLevel()).WithValues("name", "r", "namespace", "ns", "reconcileID", "id")
		logger.Info("clean")
		logger.Info("collision", "name", "r", "namespace", "ns", "reconcileID", "id")
		lines := logschema.Lines(out.String())
		Expect(lines).To(HaveLen(2))
		Expect(logschema.CheckLine(lines[0], ServiceNotification)).To(Succeed())
		keys, err := logschema.DuplicateKeys([]byte(lines[1]))
		Expect(err).NotTo(HaveOccurred())
		Expect(keys).To(ConsistOf("name", "namespace", "reconcileID"))
	})
})
