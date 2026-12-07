package executionread_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/executionread"
)

// Issue #2793: the execution-history reads have no cluster dimension in
// their contract, so their audit events must not fabricate one. A recorded
// cluster_id would assert a platform cluster identity that does not exist
// (cluster identities are gateway-MCP-CRD-derived; there is no "local"
// entity), misattributing hub-local traffic in the audit trail.
var _ = Describe("BR-AUDIT-005: dimension-less execution read audit events", func() {
	assertNoFabricatedCluster := func(recorder *recordingAuditor, eventType audit.EventType) {
		Expect(recorder.events).To(HaveLen(1))
		Expect(recorder.events[0].Type).To(Equal(eventType))
		// The read contract declares no cluster dimension: the audit event
		// must omit it entirely (FedRAMP AU-3 content-of-records accuracy;
		// SOC2 CC7.2 reconstruction must not see a fabricated identity).
		Expect(recorder.events[0].ClusterID).To(BeEmpty())
		Expect(recorder.events[0].Detail).NotTo(HaveKey("cluster_id"))
	}

	It("UT-AF-2793-003 [BR-AUDIT-005, FedRAMP AU-3, SOC2 CC7.2]: the list read audit records no cluster identity", func() {
		recorder := &recordingAuditor{}
		service, err := executionread.NewService(executionread.Dependencies{
			Executions:  &stubExecutionSource{},
			Authorizer:  &stubAuthorizer{allow: true},
			Auditor:     recorder,
			Namespace:   testNamespace,
		})
		Expect(err).NotTo(HaveOccurred())

		_, listErr := service.ListExecutions(context.Background(), &auth.UserIdentity{Username: "alice"}, executionread.Filters{})
		Expect(listErr).NotTo(HaveOccurred())

		assertNoFabricatedCluster(recorder, audit.EventConsoleExecutionListRead)
	})

	It("UT-AF-2793-004 [BR-AUDIT-005, FedRAMP AU-3, SOC2 CC7.2]: the exact read audit records no cluster identity", func() {
		recorder := &recordingAuditor{}
		service, err := executionread.NewService(executionread.Dependencies{
			Executions:  &stubExecutionSource{},
			Authorizer:  &stubAuthorizer{allow: true},
			Auditor:     recorder,
			Namespace:   testNamespace,
		})
		Expect(err).NotTo(HaveOccurred())

		_, _ = service.GetExecution(context.Background(), &auth.UserIdentity{Username: "alice"}, "we-0123456789abcdef0123456789abcdef")

		assertNoFabricatedCluster(recorder, audit.EventConsoleExecutionGetRead)
	})
})
