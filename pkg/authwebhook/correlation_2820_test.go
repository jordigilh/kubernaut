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

package authwebhook_test

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	admissionv1 "k8s.io/api/admission/v1"
	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	notificationv1 "github.com/jordigilh/kubernaut/api/notification/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	remediationworkflowv1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/authwebhook"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/test/shared/controllerlogs"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
)

var admissionLogs controllerlogs.ControllerOutput
var _ = BeforeSuite(func() {
	admissionLogs.Install(kubelog.ServiceAuthWebhook)
})

// A suite-wide zap sampler can drop required messages after unrelated specs.
// Keep the default admission fields and give each request its own sampler.
func captureAdmission(handler admission.Handler, req admission.Request) (*controllerlogs.Capture, admission.Response) {
	out := admissionLogs.Start()
	logger := kubelog.NewControllerLogger(kubelog.Options{ServiceName: kubelog.ServiceAuthWebhook, Output: out}, zap.NewAtomicLevel())
	wh := &admission.Webhook{
		Handler: handler,
		LogConstructor: func(_ logr.Logger, request *admission.Request) logr.Logger {
			return admission.DefaultLogConstructor(logger.WithName("admission"), request)
		},
	}
	return out, wh.Handle(context.Background(), req)
}

func checkAdmissionLogs(handler admission.Handler, req admission.Request, rr string, required ...string) {
	GinkgoHelper()
	out, response := captureAdmission(handler, req)
	Expect(response.Allowed).To(BeTrue(), "%v", response.Result)
	checkAdmissionLines(out, req, rr, required...)
}

func checkAdmissionLines(out *controllerlogs.Capture, req admission.Request, rr string, required ...string) {
	GinkgoHelper()
	var messages []any
	for _, line := range logschema.Lines(out.String()) {
		entry, err := logschema.Decode(line)
		Expect(err).NotTo(HaveOccurred())
		Expect(logschema.CheckLine(line, kubelog.ServiceAuthWebhook)).To(Succeed())
		// actiontype_handler.go and remediationworkflow_handler.go log async
		// catalog updates via ctrl.Log, outside the admission request logger.
		if entry["operation"] == "status-update" || entry["operation"] == "at-cross-update" {
			continue
		}
		messages = append(messages, entry["message"])
		Expect(entry).To(HaveKeyWithValue("name", req.Name))
		Expect(entry).To(HaveKeyWithValue("namespace", req.Namespace))
		Expect(entry).NotTo(HaveKey("correlationID"))
		Expect(entry).NotTo(HaveKey("parentRRName"))
		want := rr
		if req.Kind.Kind == "AgentSession" {
			Expect(entry).To(HaveKeyWithValue("requestID", string(req.UID)))
			if entry["message"] == "Audit event storage failed (non-blocking)" {
				want = string(req.UID)
			}
		}
		if want == "" {
			Expect(entry).NotTo(HaveKey("correlation_id"))
		} else {
			Expect(entry).To(HaveKeyWithValue("correlation_id", want))
		}
	}
	for _, msg := range required {
		Expect(messages).To(ContainElement(msg))
	}
}

func objectAdmission(kind, name string, old, current runtime.Object) admission.Request {
	GinkgoHelper()
	prev, err := json.Marshal(old)
	Expect(err).NotTo(HaveOccurred())
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		UID: types.UID("admit-" + name), Name: name, Namespace: "kubernaut-system",
		Kind:      metav1.GroupVersionKind{Group: "kubernaut.ai", Version: "v1alpha1", Kind: kind},
		UserInfo:  authv1.UserInfo{Username: "operator@example.com", UID: "operator-id"},
		OldObject: runtime.RawExtension{Raw: prev}, Operation: admissionv1.Delete,
	}}
	if current != nil {
		raw, err := json.Marshal(current)
		Expect(err).NotTo(HaveOccurred())
		req.Operation = admissionv1.Update
		req.SubResource = "status"
		req.Object.Raw = raw
	}
	return req
}

var _ = Describe("UT-AW-2820-010 [BR-LOG-003] admission log correlation", func() {
	const ns = "kubernaut-system"
	const failed = "Audit event storage failed (non-blocking)"

	It("keeps the RR name on failed timeout and block-clearance audit writes", func() {
		store := &MockAuditStore{StoreError: errors.New("audit unavailable")}
		rr := buildRemediationRequestForAS("rr-timeout", ns)
		old := rr.DeepCopy()
		rr.Status.TimeoutConfig = &remediationv1.TimeoutConfig{Global: &metav1.Duration{Duration: time.Hour}}
		checkAdmissionLogs(authwebhook.NewRemediationRequestStatusHandler(store), objectAdmission("RemediationRequest", rr.Name, old, rr), rr.Name, failed)
		req := buildBlockClearanceRequestWithOldObject("we-clear", ns, "we-uid", "All blocking issues have been resolved and the operator approved retry", "operator@example.com", "operator-id", "")
		req.Kind.Group = "kubernaut.ai"
		req.SubResource = "status"
		checkAdmissionLogs(authwebhook.NewWorkflowExecutionAuthHandler(store), req, "rr-parent-we-clear", failed)
	})

	It("uses the parent across approval decoding, decision, audit and mutation", func() {
		scheme := runtime.NewScheme()
		Expect(remediationworkflowv1.AddToScheme(scheme)).To(Succeed())
		store := &MockAuditStore{}
		rar := safetyRAR(remediationv1.ApprovalDecisionApproved, "", time.Time{})
		req := objectAdmission("RemediationApprovalRequest", rar.Name, safetyPendingRAR(rar), rar)
		checkAdmissionLogs(authwebhook.NewRemediationApprovalRequestAuthHandler(store, completeSafetyWorkflowReader(scheme), ns), req, "rr-safety", "Webhook invoked", "Checking decision status", "Webhook audit event emitted", "RAR mutation complete")
		Expect(store.StoredEvents).To(HaveLen(1))
		Expect(store.StoredEvents[0].CorrelationID).To(Equal("rr-safety"))
	})

	It("rejects malformed approvals, tagging errors only after the current object decoded", func() {
		rar := safetyRAR(remediationv1.ApprovalDecisionApproved, "", time.Time{})
		req := objectAdmission("RemediationApprovalRequest", rar.Name, safetyPendingRAR(rar), rar)
		handler := authwebhook.NewRemediationApprovalRequestAuthHandler(nil, nil, ns)
		req.OldObject.Raw = []byte("{")
		out, resp := captureAdmission(handler, req)
		Expect(resp.Allowed).To(BeFalse())
		Expect(resp.Result.Code).To(Equal(int32(400)))
		checkAdmissionLines(out, req, "rr-safety", "Webhook invoked", "Failed to decode old RemediationApprovalRequest")

		req.Object.Raw = []byte("{")
		out, resp = captureAdmission(handler, req)
		Expect(resp.Allowed).To(BeFalse())
		Expect(resp.Result.Code).To(Equal(int32(400)))
		checkAdmissionLines(out, req, "", "Webhook invoked", "Failed to decode RemediationApprovalRequest")
	})

	It("uses the admission UID for failed AgentSession audit writes and the verified RR for admission", func() {
		store := &MockAuditStore{StoreError: errors.New("audit unavailable")}
		rr := buildRemediationRequestForAS("rr-session", ns)
		reader := fake.NewClientBuilder().WithScheme(newASScheme()).WithObjects(rr).Build()
		checkAdmissionLogs(authwebhook.NewAgentSessionHandler(store, reader), buildASCreateAdmissionRequest(buildAgentSession(rr.Name)), rr.Name, "AgentSession admitted", failed)
	})

	It("keeps an unverified AgentSession parent off the denial and echoes the denied audit ID", func() {
		store := &MockAuditStore{StoreError: errors.New("audit unavailable")}
		reader := fake.NewClientBuilder().WithScheme(newASScheme()).Build()
		req := buildASCreateAdmissionRequest(buildAgentSession("rr-missing"))
		out, resp := captureAdmission(authwebhook.NewAgentSessionHandler(store, reader), req)
		Expect(resp.Allowed).To(BeFalse())
		checkAdmissionLines(out, req, "", "RemediationRequest existence check failed", failed)
	})

	It("keeps catalog registrations unscoped", func() {
		checkAdmissionLogs(authwebhook.NewActionTypeHandler(nil, nil), buildATCreateAdmissionRequest(buildActionType("at-logs", "RestartPod", ns)), "", "ActionType registered locally")
		checkAdmissionLogs(authwebhook.NewRemediationWorkflowHandler(nil, nil), buildCreateAdmissionRequest(buildRemediationWorkflow("rw-logs", ns)), "", "Workflow registered locally")
	})

	It("reads the optional NR parent from the DELETE old object without changing the audit ID", func() {
		store := &MockAuditStore{}
		handler := authwebhook.NewNotificationRequestDeleteHandler(store)
		for i, rr := range []string{"rr-notify", ""} {
			nr := &notificationv1.NotificationRequest{}
			nr.Name = "nr-" + rr + "delete"
			nr.Namespace = ns
			nr.UID = types.UID("uid-" + nr.Name)
			nr.Spec.Type = notificationv1.NotificationTypeSimple
			nr.Spec.Priority = notificationv1.NotificationPriorityHigh
			if rr != "" {
				nr.Spec.RemediationRequestRef = &corev1.ObjectReference{Name: rr, Namespace: ns}
			}
			req := objectAdmission("NotificationRequest", nr.Name, nr, nil)
			checkAdmissionLogs(handler, req, rr, "Validating NotificationRequest deletion")
			Expect(store.StoredEvents).To(HaveLen(i + 1))
			Expect(store.StoredEvents[i].CorrelationID).To(Equal(nr.Name))
		}
	})
})
