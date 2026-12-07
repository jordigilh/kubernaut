package workflowread_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/workflowread"
)

// Issue #2793: the workflow catalog read has no cluster dimension in its
// contract, so its audit events must not fabricate one. A recorded
// cluster_id would assert a platform cluster identity that does not exist
// (cluster identities are gateway-MCP-CRD-derived; there is no "local"
// entity), misattributing hub-local traffic in the audit trail.
var _ = Describe("BR-AUDIT-005: dimension-less workflow read audit events", func() {
	newService := func(recorder *auditRecorder) *workflowread.Service {
		service, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{
			Source:     &fakeSource{},
			Authorizer: &capabilityAuthorizer{allowed: true},
			Auditor:    recorder,
		})
		Expect(err).NotTo(HaveOccurred())
		return service
	}

	assertNoFabricatedCluster := func(recorder *auditRecorder, eventType audit.EventType) {
		Expect(recorder.events).To(HaveLen(1))
		Expect(recorder.events[0].Type).To(Equal(eventType))
		// The read contract declares no cluster dimension: the audit event
		// must omit it entirely (FedRAMP AU-3 content-of-records accuracy;
		// SOC2 CC7.2 reconstruction must not see a fabricated identity).
		Expect(recorder.events[0].ClusterID).To(BeEmpty())
		Expect(recorder.events[0].Detail).NotTo(HaveKey("cluster_id"))
	}

	It("UT-AF-2793-001 [BR-AUDIT-005, FedRAMP AU-3, SOC2 CC7.2]: the list read audit records no cluster identity", func() {
		recorder := &auditRecorder{}
		service := newService(recorder)

		_, err := service.ListWorkflows(context.Background(), user("alice", false), workflowread.Filters{})
		Expect(err).NotTo(HaveOccurred())

		assertNoFabricatedCluster(recorder, audit.EventConsoleWorkflowListRead)
	})

	It("UT-AF-2793-002 [BR-AUDIT-005, FedRAMP AU-3, SOC2 CC7.2]: the exact read audit records no cluster identity", func() {
		recorder := &auditRecorder{}
		service := newService(recorder)

		_, _ = service.GetWorkflow(context.Background(), user("alice", false), "e68cd334-be72-507b-bb81-4ac21dd7bc01")

		assertNoFabricatedCluster(recorder, audit.EventConsoleWorkflowGetRead)
	})
})
