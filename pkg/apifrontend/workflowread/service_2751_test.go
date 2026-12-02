package workflowread_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	atv1alpha1 "github.com/jordigilh/kubernaut/api/actiontype/v1alpha1"
	rwv1alpha1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/workflowread"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"time"
)

// rwv1alpha1CatalogStatus mirrors the shared catalog status type without
// exporting test scaffolding into the package under test.
type rwv1alpha1CatalogStatus = sharedtypes.CatalogStatus

func TestWorkflowRead(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Workflow Read Suite")
}

// --- test doubles -----------------------------------------------------------

type fakeSource struct {
	workflows      []rwv1alpha1.RemediationWorkflow
	actionTypes    []atv1alpha1.ActionType
	listErr        error
	actionTypesErr error
}

func (s *fakeSource) ListWorkflows(_ context.Context) ([]rwv1alpha1.RemediationWorkflow, error) {
	return s.workflows, s.listErr
}

func (s *fakeSource) ListActionTypes(_ context.Context) ([]atv1alpha1.ActionType, error) {
	if s.actionTypesErr != nil {
		return nil, s.actionTypesErr
	}
	return s.actionTypes, nil
}

type capabilityAuthorizer struct {
	allowed   bool
	err       error
	requested []string
}

func (a *capabilityAuthorizer) Check(_ context.Context, _ string, _ []string, capability string) (bool, error) {
	a.requested = append(a.requested, capability)
	if a.err != nil {
		return false, a.err
	}
	return a.allowed, nil
}

type auditRecorder struct {
	events []*audit.Event
}

func (r *auditRecorder) Emit(_ context.Context, event *audit.Event) {
	r.events = append(r.events, event)
}

func user(name string, serviceAccount bool) *auth.UserIdentity {
	return &auth.UserIdentity{Username: name, Groups: []string{"sre"}, IsServiceAccount: serviceAccount}
}

func workflow(id, version, name, actionType, status string) rwv1alpha1.RemediationWorkflow {
	return rwv1alpha1.RemediationWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(timeMustParse("2026-11-01T10:00:00Z"))},
		Spec: rwv1alpha1.RemediationWorkflowSpec{
			Version:    version,
			ActionType: actionType,
			Description: rwv1alpha1.RemediationWorkflowDescription{
				What:          "restarts the pod",
				WhenToUse:     "crash loops without OOM",
				WhenNotToUse:  "during maintenance windows",
				Preconditions: "pod is managed by a controller",
			},
		},
		Status: rwv1alpha1.RemediationWorkflowStatus{
			WorkflowID:    id,
			CatalogStatus: catalogStatusOf(status),
			RegisteredAt:  ptrTime("2026-11-01T10:05:00Z"),
		},
	}
}

// --- helpers -----------------------------------------------------------------

func catalogStatusOf(status string) rwv1alpha1CatalogStatus {
	return rwv1alpha1CatalogStatus(status)
}

func timeMustParse(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		panic(err)
	}
	return parsed
}

func ptrTime(value string) *metav1.Time {
	parsed := metav1.NewTime(timeMustParse(value))
	return &parsed
}

// workflowUUID returns a realistic 8-4-4-4-12 content-hash UUID for test
// identity, matching the DeterministicUUID shape stored in
// status.workflowId (fixture ground-truth fidelity).
func workflowUUID(suffix string) string {
	return "e68cd334-be72-507b-bb81-4ac21dd7bc0" + suffix
}

// --- scenarios --------------------------------------------------------------

var _ = Describe("BR-SECURITY-016 / BR-AUDIT-005: Console workflow catalog authorization (#2751)", func() {
	It("UT-AF-2751-AUTH-001 [BR-SECURITY-016, AC-6]: rejects a missing identity as forbidden", func() {
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: &fakeSource{}, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.ListWorkflows(context.Background(), nil, workflowread.Filters{})
		Expect(err).To(HaveOccurred())
		Expect(workflowread.StateOf(err)).To(Equal(inventory.StateForbidden))
		Expect(page.State).To(Equal(inventory.StateForbidden))
	})

	It("UT-AF-2751-AUTH-002 [BR-SECURITY-016, AC-6]: rejects service accounts on the console surface", func() {
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: &fakeSource{}, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		_, err = svc.ListWorkflows(context.Background(), user("system:sa", true), workflowread.Filters{})
		Expect(workflowread.StateOf(err)).To(Equal(inventory.StateForbidden))
		_, err = svc.GetWorkflow(context.Background(), user("system:sa", true), "id", "1.0.0")
		Expect(workflowread.StateOf(err)).To(Equal(inventory.StateForbidden))
	})

	It("UT-AF-2751-AUTH-003 [BR-SECURITY-016, AC-6]: denies a user without the named capability", func() {
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: &fakeSource{}, Authorizer: &capabilityAuthorizer{allowed: false}})
		Expect(err).NotTo(HaveOccurred())

		_, err = svc.ListWorkflows(context.Background(), user("mallory", false), workflowread.Filters{})
		Expect(workflowread.StateOf(err)).To(Equal(inventory.StateForbidden))
	})

	It("UT-AF-2751-AUTH-004 [BR-SECURITY-016]: fails closed unavailable when the authorizer errors", func() {
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: &fakeSource{}, Authorizer: &capabilityAuthorizer{err: errors.New("sar unreachable")}})
		Expect(err).NotTo(HaveOccurred())

		_, err = svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{})
		Expect(workflowread.StateOf(err)).To(Equal(inventory.StateUnavailable))
	})

	It("UT-AF-2751-AUTH-005 [BR-SECURITY-016, AC-6]: list and detail use distinct named capabilities", func() {
		authorizer := &capabilityAuthorizer{allowed: true}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: &fakeSource{}, Authorizer: authorizer})
		Expect(err).NotTo(HaveOccurred())

		_, _ = svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{})
		_, _ = svc.GetWorkflow(context.Background(), user("alice", false), "id", "1.0.0")
		Expect(authorizer.requested).To(ContainElement("kubernaut_list_workflows"))
		Expect(authorizer.requested).To(ContainElement("kubernaut_get_workflow"))
	})
})

var _ = Describe("BR-WORKFLOW-006 / BR-WORKFLOW-007: Console workflow catalog projection (#2751)", func() {
	It("UT-AF-2751-LIST-001 [BR-WORKFLOW-006]: projects only stored fields and omits absent optional fields", func() {
		source := &fakeSource{workflows: []rwv1alpha1.RemediationWorkflow{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "restart-pod"},
				Spec: rwv1alpha1.RemediationWorkflowSpec{
					Version:     "1.0.0",
					ActionType:  "RestartPod",
					Description: rwv1alpha1.RemediationWorkflowDescription{What: "restarts the pod", WhenToUse: "crash loops"},
				},
				Status: rwv1alpha1.RemediationWorkflowStatus{WorkflowID: workflowUUID("1"), CatalogStatus: catalogStatusOf("Active")},
			},
		}}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.State).To(Equal(inventory.StateSuccess))
		Expect(page.Completeness).To(Equal(inventory.CompletenessComplete))
		Expect(page.Items).To(HaveLen(1))
		item := page.Items[0]
		Expect(item.ID).To(Equal(workflowUUID("1")))
		Expect(item.Version).To(Equal("1.0.0"))
		Expect(item.Name).To(Equal("restart-pod"))
		Expect(item.Description).To(Equal("restarts the pod"))
		Expect(item.Applicability).To(Equal("crash loops"))
		Expect(item.ActionType.Name).To(Equal("RestartPod"))
		Expect(item.ActionType.Description).To(BeEmpty(), "absent action-type description must be omitted, never synthesized")
		Expect(item.Status).To(Equal("Active"))
		Expect(item.CreatedAt).To(BeNil(), "zero creation timestamp must be omitted")
		Expect(item.RegisteredAt).To(BeNil(), "absent registeredAt must be omitted")
	})

	It("UT-AF-2751-LIST-002 [BR-WORKFLOW-007]: resolves the action-type description from the ActionType CR", func() {
		source := &fakeSource{
			workflows: []rwv1alpha1.RemediationWorkflow{workflow(workflowUUID("1"), "1.0.0", "restart-pod", "RestartPod", "Active")},
			actionTypes: []atv1alpha1.ActionType{{
				ObjectMeta: metav1.ObjectMeta{Name: "restart-pod-at"},
				Spec:       atv1alpha1.ActionTypeSpec{Name: "RestartPod", Description: atv1alpha1.ActionTypeDescription{What: "restarts a workload pod"}},
			}},
		}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Items[0].ActionType.Description).To(Equal("restarts a workload pod"))
	})

	It("UT-AF-2751-LIST-003 [BR-WORKFLOW-006]: reports partial completeness when a source record has no resolvable identity", func() {
		noIdentity := workflow("", "1.0.0", "broken", "RestartPod", "Active")
		source := &fakeSource{workflows: []rwv1alpha1.RemediationWorkflow{workflow(workflowUUID("1"), "1.0.0", "restart-pod", "RestartPod", "Active"), noIdentity}}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Items).To(HaveLen(1))
		Expect(page.Completeness).To(Equal(inventory.CompletenessPartial), "a skipped record must not silently shrink the catalog")
	})

	It("UT-AF-2751-LIST-004 [BR-WORKFLOW-006]: applies server-side status and actionType filters and rejects invalid values", func() {
		source := &fakeSource{workflows: []rwv1alpha1.RemediationWorkflow{
			workflow(workflowUUID("1"), "1.0.0", "restart-pod", "RestartPod", "Active"),
			workflow(workflowUUID("2"), "1.0.0", "scale-replicas", "ScaleReplicas", "Deprecated"),
		}}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{Status: "Deprecated"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Items).To(HaveLen(1))
		Expect(page.Items[0].ID).To(Equal(workflowUUID("2")))

		page, err = svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{ActionType: "RestartPod"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Items).To(HaveLen(1))
		Expect(page.Items[0].ID).To(Equal(workflowUUID("1")))

		_, err = svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{Status: "Healthy"})
		Expect(errors.Is(err, workflowread.ErrInvalidFilter)).To(BeTrue(), "status must be the canonical CRD vocabulary")
		_, err = svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{ActionType: "restart_pod"})
		Expect(errors.Is(err, workflowread.ErrInvalidFilter)).To(BeTrue(), "actionType must match the PascalCase CRD contract")
	})

	It("UT-AF-2751-LIST-005 [BR-WORKFLOW-006]: pages deterministically with an opaque cursor and rejects cursors beyond the catalog", func() {
		source := &fakeSource{workflows: []rwv1alpha1.RemediationWorkflow{
			workflow(workflowUUID("1"), "1.0.0", "a", "RestartPod", "Active"),
			workflow(workflowUUID("2"), "1.0.0", "b", "RestartPod", "Active"),
			workflow(workflowUUID("3"), "1.0.0", "c", "RestartPod", "Active"),
		}}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{Limit: 2})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Items).To(HaveLen(2))
		Expect(page.NextCursor).NotTo(BeEmpty())

		next, err := svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{Limit: 2, Cursor: page.NextCursor})
		Expect(err).NotTo(HaveOccurred())
		Expect(next.Items).To(HaveLen(1))
		Expect(next.Items[0].ID).To(Equal(workflowUUID("3")))
		Expect(next.NextCursor).To(BeEmpty())

		drift, err := svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{Cursor: "v1:99"})
		Expect(err).NotTo(HaveOccurred(), "an offset past the catalog is paging drift, returned as an empty success page")
		Expect(drift.State).To(Equal(inventory.StateSuccess))
		Expect(drift.Items).To(BeEmpty())
		Expect(drift.NextCursor).To(BeEmpty())

		_, err = svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{Cursor: "garbage"})
		Expect(errors.Is(err, workflowread.ErrInvalidFilter)).To(BeTrue())
	})

	It("UT-AF-2751-LIST-006 [BR-WORKFLOW-006]: reports an empty complete page for an empty catalog", func() {
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: &fakeSource{}, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.State).To(Equal(inventory.StateEmpty))
		Expect(page.Completeness).To(Equal(inventory.CompletenessComplete))
	})

	It("UT-AF-2751-LIST-007 [BR-WORKFLOW-006]: fails closed unavailable when the source errors", func() {
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: &fakeSource{listErr: errors.New("etcd unreachable")}, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		_, err = svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{})
		Expect(workflowread.StateOf(err)).To(Equal(inventory.StateUnavailable))
	})

	It("UT-AF-2751-LIST-008 [BR-WORKFLOW-006]: omits action-type descriptions but keeps the page complete when the ActionType read fails", func() {
		source := &fakeSource{
			workflows:      []rwv1alpha1.RemediationWorkflow{workflow(workflowUUID("1"), "1.0.0", "restart-pod", "RestartPod", "Active")},
			actionTypesErr: errors.New("actiontypes forbidden"),
		}
		logBuffer := &bytes.Buffer{}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{
			Source: source, Authorizer: &capabilityAuthorizer{allowed: true},
			Logger: logr.FromSlogHandler(slog.NewTextHandler(logBuffer, nil)),
		})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Items).To(HaveLen(1))
		Expect(page.Items[0].ActionType.Name).To(Equal("RestartPod"))
		Expect(page.Items[0].ActionType.Description).To(BeEmpty(), "the failed ActionType dimension must degrade to omitted descriptions")
		Expect(page.Completeness).To(Equal(inventory.CompletenessComplete))
		// GA dimension 12 (no silent failures): the degradation must be
		// observable, not just behaviorally implied.
		Expect(logBuffer.String()).To(ContainSubstring("ActionType dimension unavailable for Console workflow catalog"))
	})

	It("UT-AF-2751-LIST-009 [BR-WORKFLOW-006]: a cursor at the exact end of the catalog returns a success empty page without a next cursor", func() {
		source := &fakeSource{workflows: []rwv1alpha1.RemediationWorkflow{
			workflow(workflowUUID("1"), "1.0.0", "a", "RestartPod", "Active"),
		}}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{Cursor: "v1:1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.State).To(Equal(inventory.StateSuccess))
		Expect(page.Items).To(BeEmpty())
		Expect(page.NextCursor).To(BeEmpty())
	})

	It("UT-AF-2751-LIST-010 [BR-WORKFLOW-006]: a filtered-empty page over skipped records stays success with partial completeness", func() {
		source := &fakeSource{workflows: []rwv1alpha1.RemediationWorkflow{
			workflow(workflowUUID("1"), "1.0.0", "restart-pod", "RestartPod", "Active"),
			workflow("", "1.0.0", "broken", "RestartPod", "Active"),
		}}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{Status: "Deprecated"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.State).To(Equal(inventory.StateSuccess), "a filtered-empty page is a successful empty result, not the empty catalog state")
		Expect(page.Items).To(BeEmpty())
		Expect(page.Completeness).To(Equal(inventory.CompletenessPartial), "skipped records keep the partial marker even when the filtered page is empty")
	})
})

var _ = Describe("BR-WORKFLOW-006: exact-version detail semantics (#2751)", func() {
	It("UT-AF-2751-GET-001 [BR-WORKFLOW-006]: resolves the exact id+version pair with stored detail fields", func() {
		source := &fakeSource{workflows: []rwv1alpha1.RemediationWorkflow{workflow(workflowUUID("1"), "1.0.0", "restart-pod", "RestartPod", "Active")}}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.GetWorkflow(context.Background(), user("alice", false), workflowUUID("1"), "1.0.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(page.State).To(Equal(inventory.StateSuccess))
		Expect(page.Workflow).NotTo(BeNil())
		Expect(page.Workflow.WhenNotToUse).To(Equal("during maintenance windows"))
		Expect(page.Workflow.Preconditions).To(Equal("pod is managed by a controller"))
		Expect(page.Workflow.RegisteredAt).NotTo(BeNil())
	})

	It("UT-AF-2751-GET-006 [BR-WORKFLOW-006]: resolves a legally stored semver pre-release version", func() {
		source := &fakeSource{workflows: []rwv1alpha1.RemediationWorkflow{workflow(workflowUUID("1"), "1.0.0-rc1+build.2", "restart-pod", "RestartPod", "Active")}}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.GetWorkflow(context.Background(), user("alice", false), workflowUUID("1"), "1.0.0-rc1+build.2")
		Expect(err).NotTo(HaveOccurred())
		Expect(page.State).To(Equal(inventory.StateSuccess))
		Expect(page.Workflow.Version).To(Equal("1.0.0-rc1+build.2"))
	})

	It("UT-AF-2751-GET-002 [BR-WORKFLOW-006]: an unknown version is not_found, never latest or first record", func() {
		source := &fakeSource{workflows: []rwv1alpha1.RemediationWorkflow{workflow(workflowUUID("1"), "1.0.0", "restart-pod", "RestartPod", "Active")}}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.GetWorkflow(context.Background(), user("alice", false), workflowUUID("1"), "2.0.0")
		Expect(workflowread.StateOf(err)).To(Equal(inventory.StateNotFound))
		Expect(page.Workflow).To(BeNil())
	})

	It("UT-AF-2751-GET-003 [BR-WORKFLOW-006]: an absent version is not_found, not an implicit latest read", func() {
		source := &fakeSource{workflows: []rwv1alpha1.RemediationWorkflow{workflow(workflowUUID("1"), "1.0.0", "restart-pod", "RestartPod", "Active")}}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		_, err = svc.GetWorkflow(context.Background(), user("alice", false), workflowUUID("1"), "")
		Expect(workflowread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2751-GET-004 [BR-WORKFLOW-006]: a known id with a different stored version never broadens", func() {
		source := &fakeSource{workflows: []rwv1alpha1.RemediationWorkflow{
			workflow(workflowUUID("1"), "1.0.0", "restart-pod", "RestartPod", "Active"),
			workflow(workflowUUID("1"), "1.1.0", "restart-pod", "RestartPod", "Active"),
		}}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.GetWorkflow(context.Background(), user("alice", false), workflowUUID("1"), "1.1.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Workflow.Version).To(Equal("1.1.0"))

		_, err = svc.GetWorkflow(context.Background(), user("alice", false), workflowUUID("1"), "9.9.9")
		Expect(workflowread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2751-GET-005 [BR-WORKFLOW-006]: malformed ids and versions fail closed as not_found", func() {
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: &fakeSource{}, Authorizer: &capabilityAuthorizer{allowed: true}})
		Expect(err).NotTo(HaveOccurred())

		for _, tc := range [][2]string{{"../../etc", "1.0.0"}, {workflowUUID("1"), "latest"}, {"", "1.0.0"}} {
			_, err = svc.GetWorkflow(context.Background(), user("alice", false), tc[0], tc[1])
			Expect(workflowread.StateOf(err)).To(Equal(inventory.StateNotFound), "id=%q version=%q", tc[0], tc[1])
		}
	})

	It("UT-AF-2751-AUDIT-003 [BR-AUDIT-005, AU-3]: an invalid exact pair audits as not_found, matching the returned state", func() {
		recorder := &auditRecorder{}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: &fakeSource{}, Authorizer: &capabilityAuthorizer{allowed: true}, Auditor: recorder})
		Expect(err).NotTo(HaveOccurred())

		_, _ = svc.GetWorkflow(context.Background(), user("alice", false), workflowUUID("1"), "")
		_, _ = svc.GetWorkflow(context.Background(), user("bob", false), "not-a-uuid", "1.0.0")
		Expect(recorder.events).To(HaveLen(2))
		Expect(recorder.events[0].Detail["result_state"]).To(Equal("not_found"), "absent version must audit as not_found, not the fail-safe unavailable default")
		Expect(recorder.events[1].Detail["result_state"]).To(Equal("not_found"))
	})
})

var _ = Describe("BR-AUDIT-005 / AU-2 / AU-3: typed audit for every authenticated catalog read (#2751)", func() {
	It("UT-AF-2751-AUDIT-001 [BR-AUDIT-005, AU-2, AU-3]: emits one typed event per read with actor and bounded state", func() {
		recorder := &auditRecorder{}
		source := &fakeSource{workflows: []rwv1alpha1.RemediationWorkflow{workflow(workflowUUID("1"), "1.0.0", "restart-pod", "RestartPod", "Active")}}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: true}, Auditor: recorder})
		Expect(err).NotTo(HaveOccurred())

		_, _ = svc.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{Status: "Active"})
		_, _ = svc.GetWorkflow(context.Background(), user("alice", false), workflowUUID("1"), "2.0.0")

		deniedSvc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: false}, Auditor: recorder})
		Expect(err).NotTo(HaveOccurred())
		_, _ = deniedSvc.ListWorkflows(context.Background(), user("mallory", false), workflowread.Filters{})

		Expect(recorder.events).To(HaveLen(3))
		Expect(recorder.events[0].Type).To(Equal(audit.EventType("console.workflow_list_read")))
		Expect(recorder.events[0].UserID).To(Equal("alice"))
		Expect(recorder.events[0].Detail["result_state"]).To(Equal("success"))
		Expect(recorder.events[0].Detail["filter_fingerprint"]).To(HavePrefix("sha256:"))
		Expect(recorder.events[1].Type).To(Equal(audit.EventType("console.workflow_get_read")))
		Expect(recorder.events[1].Detail["result_state"]).To(Equal("not_found"))
		Expect(recorder.events[1].Detail["resource_fingerprint"]).To(HavePrefix("sha256:"))
		Expect(recorder.events[2].Detail["result_state"]).To(Equal("forbidden"))
	})

	It("UT-AF-2751-AUDIT-002 [BR-AUDIT-005, AU-2]: the handler audit boundary suppresses duplicate service emission", func() {
		recorder := &auditRecorder{}
		source := &fakeSource{workflows: []rwv1alpha1.RemediationWorkflow{workflow(workflowUUID("1"), "1.0.0", "restart-pod", "RestartPod", "Active")}}
		svc, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{Source: source, Authorizer: &capabilityAuthorizer{allowed: true}, Auditor: recorder})
		Expect(err).NotTo(HaveOccurred())

		ctx := workflowread.WithAuditBoundary(context.Background())
		_, _ = svc.ListWorkflows(ctx, user("alice", false), workflowread.Filters{})
		Expect(recorder.events).To(BeEmpty(), "handler-level EmitReadAudit owns the single event")

		svc.EmitReadAudit(ctx, user("alice", false), audit.EventConsoleWorkflowListRead, workflowread.Filters{}, "", "", inventory.StateSuccess)
		Expect(recorder.events).To(HaveLen(1))
		Expect(recorder.events[0].Detail["result_state"]).To(Equal("success"))
	})
})
