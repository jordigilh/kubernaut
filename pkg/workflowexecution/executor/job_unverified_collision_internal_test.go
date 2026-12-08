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

package executor

import (
	"context"
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// UT-EXEC-2796-JOIN-001 pins the ErrUnverifiedCollision join's three
// predicates on both unverified branches (#2796, CodeRabbit 7A1GDJ
// rounds 5/6): a future refactor that breaks IsAlreadyExists routing or
// the marker must fail here, not in the controller's integration surface.
// Lives in the internal test package because verifyExistingJob is
// unexported.
var _ = Describe("JobExecutor unverified-collision error contract (#2796)", func() {
	joinCaseWFE := func() *workflowexecutionv1alpha1.WorkflowExecution {
		return &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "wfe-join-case", Namespace: "default"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web",
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
						ExecutionEngine: "job",
						ExecutionBundle: "ghcr.io/kubernaut/workflows/restart:v1.0.0",
					},
				},
			},
		}
	}

	assertJoinPredicates := func(err error, causeSubstring string) {
		ExpectWithOffset(1, err).To(HaveOccurred())
		ExpectWithOffset(1, apierrors.IsAlreadyExists(err)).To(BeTrue(),
			"the join must keep the AlreadyExists class so the controller routes to the collision lane")
		ExpectWithOffset(1, errors.Is(err, ErrUnverifiedCollision)).To(BeTrue(),
			"the join must carry the unverified marker")
		ExpectWithOffset(1, err.Error()).To(ContainSubstring(causeSubstring),
			"the failure cause stays visible for diagnostics")
	}

	It("a NotFound verification read joins the marker with the AlreadyExists", func() {
		ctx := context.Background()
		wfe := joinCaseWFE()
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "wfe-join-case-job", Namespace: "default"}}
		alreadyExists := apierrors.NewAlreadyExists(batchv1.Resource("jobs"), job.Name)
		je := &JobExecutor{}
		_, err := je.verifyExistingJob(ctx, emptyGetClient2796{}, job, "default", wfe, alreadyExists)
		assertJoinPredicates(err, "already exists")
	})

	It("a transient verification read error joins the marker, the cause, and the AlreadyExists", func() {
		ctx := context.Background()
		wfe := joinCaseWFE()
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "wfe-join-case-job", Namespace: "default"}}
		alreadyExists := apierrors.NewAlreadyExists(batchv1.Resource("jobs"), job.Name)
		je := &JobExecutor{}
		_, err := je.verifyExistingJob(ctx, unavailableGetClient2796{}, job, "default", wfe, alreadyExists)
		assertJoinPredicates(err, "ServiceUnavailable")
	})
})

type emptyGetClient2796 struct{}

func (emptyGetClient2796) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return apierrors.NewNotFound(batchv1.Resource("jobs"), key.Name)
}

func (emptyGetClient2796) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return nil
}

func (emptyGetClient2796) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	return apierrors.NewAlreadyExists(batchv1.Resource("jobs"), obj.GetName())
}

func (emptyGetClient2796) Delete(_ context.Context, _ client.Object, _ ...client.DeleteOption) error {
	return nil
}

// unavailableGetClient2796 fails every Get with a real apierrors
// ServiceUnavailable class. The message text deliberately carries the
// "ServiceUnavailable:" token — StatusError.Error() renders only the
// custom message, so without the token the class is invisible to the
// cause-substring assertion.
type unavailableGetClient2796 struct{}

func (unavailableGetClient2796) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return apierrors.NewServiceUnavailable(fmt.Sprintf("ServiceUnavailable: apiserver unreachable reading %s", key.Name))
}

func (unavailableGetClient2796) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return nil
}

func (unavailableGetClient2796) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	return apierrors.NewAlreadyExists(batchv1.Resource("jobs"), obj.GetName())
}

func (unavailableGetClient2796) Delete(_ context.Context, _ client.Object, _ ...client.DeleteOption) error {
	return nil
}
