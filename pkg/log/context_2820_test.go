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

	"github.com/jordigilh/kubernaut/test/shared/logschema"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

var _ = Describe("Request and remediation log fields", func() {
	var out bytes.Buffer
	var base context.Context
	BeforeEach(func() {
		out.Reset()
		logger := NewControllerLogger(Options{ServiceName: ServiceSignalProcessing, Output: &out}, zap.NewAtomicLevel())
		base = ctrllog.IntoContext(context.Background(), logger.WithValues("reconcileID", "reconcile-1"))
	})
	It("UT-LOG-2820-060 [BR-LOG-003] keeps request and RR names separate across derived contexts", func() {
		req := WithRequestID(base, "http-1")
		a := WithCorrelationID(req, "rr-a")
		b := WithCorrelationID(base, "rr-b")
		ctrllog.FromContext(a).Info("both")
		ctrllog.FromContext(WithCorrelationID(req, "")).Info("request only")
		ctrllog.FromContext(WithRequestID(b, "")).Info("RR only")
		ctrllog.FromContext(base).Info("background")
		lines := logschema.Lines(out.String())
		Expect(lines).To(HaveLen(4))
		for _, line := range lines {
			Expect(logschema.CheckLine(line, ServiceSignalProcessing)).To(Succeed())
			entry, err := logschema.Decode(line)
			Expect(err).NotTo(HaveOccurred())
			Expect(entry).To(HaveKeyWithValue("reconcileID", "reconcile-1"))
		}
		Expect(logschema.FindByMessage(lines, "both")).To(ConsistOf(And(HaveKeyWithValue("correlation_id", "rr-a"), HaveKeyWithValue("request_id", "http-1"))))
		Expect(logschema.FindByMessage(lines, "request only")).To(ConsistOf(And(Not(HaveKey("correlation_id")), HaveKeyWithValue("request_id", "http-1"))))
		Expect(logschema.FindByMessage(lines, "RR only")).To(ConsistOf(And(HaveKeyWithValue("correlation_id", "rr-b"), Not(HaveKey("request_id")))))
		Expect(logschema.FindByMessage(lines, "background")).To(ConsistOf(And(Not(HaveKey("correlation_id")), Not(HaveKey("request_id")))))
	})
	It("UT-LOG-2820-060 [BR-LOG-003] keeps the first non-empty ID of each kind through nested calls", func() {
		ctx := WithCorrelationID(WithCorrelationID(base, ""), "rr-a")
		ctx = WithRequestID(WithRequestID(ctx, ""), "http-1")
		ctx = WithCorrelationID(WithCorrelationID(ctx, "rr-a"), "rr-b")
		ctx = WithRequestID(WithRequestID(ctx, "http-1"), "http-2")
		ctrllog.FromContext(ctx).Info("nested")

		lines := logschema.Lines(out.String())
		Expect(lines).To(HaveLen(1))
		Expect(logschema.CheckLine(lines[0], ServiceSignalProcessing)).To(Succeed())
		Expect(logschema.FindByMessage(lines, "nested")).To(ConsistOf(And(
			HaveKeyWithValue("correlation_id", "rr-a"), HaveKeyWithValue("request_id", "http-1"),
		)))
	})
	It("UT-LOG-2820-061 [BR-LOG-004] detects the same correlation key passed again at the call site", func() {
		ctx := WithCorrelationID(base, "rr-a")
		ctrllog.FromContext(ctx).Info("collision", "correlation_id", "rr-a")
		lines := logschema.Lines(out.String())
		Expect(lines).To(HaveLen(1))
		keys, err := logschema.DuplicateKeys([]byte(lines[0]))
		Expect(err).NotTo(HaveOccurred())
		Expect(keys).To(ConsistOf("correlation_id"))
	})
})
