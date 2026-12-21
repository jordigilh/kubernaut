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

// #2815: cancelOnTimeout's summary log claimed "marked Failed" even when the
// status update was a no-op because the CR was already terminal (observed
// live: CR phase Cancelled, log said "marked Failed" -- it misled a real
// postmortem into chasing a "dispatch failed" theory). The log must tell the
// truth: "marked Failed" only when the Failed write actually landed, and an
// "already terminal" line carrying the observed phase otherwise.
//
// White-box (package agentsession) following cancel_on_timeout_2814_test.go:
// the summary log is dispatcher-internal and cannot be observed through the
// public flows with logr.Discard().
package agentsession

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/session"
)

// logEntry2815 captures one Info-level record with its structured keys/values.
type logEntry2815 struct {
	msg string
	kvs []interface{}
}

// capturingLogSink2815 follows the house pattern (see
// pkg/signalprocessing/controller_error_handling_test.go's capturingLogSink
// and docs/tests/451/TEST_PLAN.md's "logr/testr or custom sink" endorsement),
// extended to keep the structured kv pairs for phase assertions.
type capturingLogSink2815 struct {
	entries []logEntry2815
}

func (c *capturingLogSink2815) Init(_ logr.RuntimeInfo) {}

func (c *capturingLogSink2815) Enabled(_ int) bool { return true }

func (c *capturingLogSink2815) Info(_ int, msg string, kvs ...interface{}) {
	c.entries = append(c.entries, logEntry2815{msg: msg, kvs: kvs})
}

func (c *capturingLogSink2815) Error(_ error, _ string, _ ...interface{}) {}

func (c *capturingLogSink2815) WithValues(_ ...interface{}) logr.LogSink { return c }

func (c *capturingLogSink2815) WithName(_ string) logr.LogSink { return c }

func (c *capturingLogSink2815) messages() []string {
	msgs := make([]string, len(c.entries))
	for i, e := range c.entries {
		msgs[i] = e.msg
	}
	return msgs
}

func (c *capturingLogSink2815) entry(msg string) (logEntry2815, bool) {
	for _, e := range c.entries {
		if e.msg == msg {
			return e, true
		}
	}
	return logEntry2815{}, false
}

var _ = ginkgo.Describe("UT-AA-2815-001 / BR-AA-KA-065.9 (issue #2815): cancelOnTimeout's summary log reports the outcome that actually landed", func() {
	newLoggedDispatcher := func(sink *capturingLogSink2815) *Dispatcher {
		scheme := runtime.NewScheme()
		Expect(agentsessionv1.AddToScheme(scheme)).To(Succeed())
		cli := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&agentsessionv1.AgentSession{}).
			Build()
		store := session.NewStore(5 * time.Minute)
		mgr := session.NewManager(store, logr.Discard(), nil, nil)
		runner := &fakeRunner2814{}
		return NewDispatcher(cli, "test-ns", "replica-a", mgr, runner, logr.New(sink))
	}

	ginkgo.It("should log 'already terminal' with the observed phase when the CR was already Cancelled, not 'marked Failed'", func() {
		sink := &capturingLogSink2815{}
		d := newLoggedDispatcher(sink)
		ctx := context.Background()

		past := metav1.NewTime(time.Now().Add(-1 * time.Hour))
		as := &agentsessionv1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "as-2815-1", Namespace: "test-ns"},
			Spec: agentsessionv1.AgentSessionSpec{
				RemediationID: "rr-2815-001",
				TimesOutAt:    &past,
			},
		}
		// The #2814 interleaving: the force-cancel hook's Cancelled+reason
		// write already landed, so cancelOnTimeout's direct write is a no-op.
		as.Status.Phase = agentsessionv1.AgentSessionPhaseCancelled
		Expect(d.client.Create(ctx, as)).To(Succeed())

		d.cancelOnTimeout(ctx, as)

		Expect(sink.messages()).NotTo(ContainElement("AgentSession exceeded TimesOutAt, marked Failed"),
			"#2815: the log must not claim a Failed write that never landed (the CR is Cancelled)")
		entry, ok := sink.entry("AgentSession exceeded TimesOutAt, status already terminal")
		Expect(ok).To(BeTrue(),
			"#2815: a no-op terminal update must log the truth -- already terminal -- instead")
		// The kvs arrive flattened ("phase", value, ...): assert the PAIR by
		// position so a regression shuffling or renaming the key cannot pass.
		phaseIdx := -1
		for i, kv := range entry.kvs {
			if kv == "phase" {
				phaseIdx = i
				break
			}
		}
		Expect(phaseIdx).To(BeNumerically(">=", 0), "the observed phase must be a structured kv")
		Expect(entry.kvs[phaseIdx+1]).To(Equal(agentsessionv1.AgentSessionPhase("Cancelled")),
			"the phase kv must carry Cancelled so postmortems can correlate log and CR")
	})

	ginkgo.It("should log 'marked Failed' only when the Failed write actually applied", func() {
		sink := &capturingLogSink2815{}
		d := newLoggedDispatcher(sink)
		ctx := context.Background()

		past := metav1.NewTime(time.Now().Add(-1 * time.Hour))
		as := &agentsessionv1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "as-2815-2", Namespace: "test-ns"},
			Spec: agentsessionv1.AgentSessionSpec{
				RemediationID: "rr-2815-002",
				TimesOutAt:    &past,
			},
		}
		as.Status.Phase = agentsessionv1.AgentSessionPhaseInvestigating
		Expect(d.client.Create(ctx, as)).To(Succeed())

		d.cancelOnTimeout(ctx, as)

		_, ok := sink.entry("AgentSession exceeded TimesOutAt, marked Failed")
		Expect(ok).To(BeTrue(),
			"when the direct Failed write lands, the existing greppable 'marked Failed' message must be kept")
		_, already := sink.entry("AgentSession exceeded TimesOutAt, status already terminal")
		Expect(already).To(BeFalse(),
			"the already-terminal line is reserved for the no-op case")
	})
})
