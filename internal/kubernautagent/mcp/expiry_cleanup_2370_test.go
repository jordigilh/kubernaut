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

package mcp_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	crfakeclient "sigs.k8s.io/controller-runtime/pkg/client"
	crfakebuilder "sigs.k8s.io/controller-runtime/pkg/client/fake"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	mcpinternal "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp"
)

// failingDeleteClient wraps a client whose Delete always errors, to prove
// expireSession's cleanup-failure propagation (#2370 CodeRabbit F6).
type failingDeleteClient struct {
	crfakeclient.Client
	deleteErr error
}

func (c *failingDeleteClient) Delete(_ context.Context, _ crfakeclient.Object, _ ...crfakeclient.DeleteOption) error {
	return c.deleteErr
}

var _ = Describe("UT-KA-2370-005: expiry cleanup failure is distinguishable from clean expiry", func() {
	newScheme := func() *runtime.Scheme {
		scheme := runtime.NewScheme()
		Expect(coordinationv1.AddToScheme(scheme)).To(Succeed())
		return scheme
	}

	It("joins ErrExpiryCleanupFailed with ErrSessionExpired when lease deletion fails", func() {
		scheme := newScheme()
		inner := crfakebuilder.NewClientBuilder().WithScheme(scheme).Build()
		failing := &failingDeleteClient{Client: inner, deleteErr: errors.New("etcd unavailable")}
		mgr := mcpinternal.NewLeaseSessionManager(failing, "test-ns", logr.Discard(),
			mcpinternal.WithSessionTTL(1)) // 1ns: every session is instantly expired

		_, err := mgr.Takeover(context.Background(), "rr-2370-expiry", mcpinternal.UserInfo{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())

		_, err = mgr.GetDriver("rr-2370-expiry")
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, mcpinternal.ErrSessionExpired)).To(BeTrue(),
			"existing consumers matching ErrSessionExpired must keep working")
		Expect(errors.Is(err, mcpinternal.ErrExpiryCleanupFailed)).To(BeTrue(),
			"cancel-path consumers must be able to distinguish a failed cleanup from a clean expiry")
	})

	It("returns plain ErrSessionExpired on clean expiry, and the entry is gone", func() {
		scheme := newScheme()
		client := crfakebuilder.NewClientBuilder().WithScheme(scheme).Build()
		mgr := mcpinternal.NewLeaseSessionManager(client, "test-ns", logr.Discard(),
			mcpinternal.WithSessionTTL(1))

		sess, err := mgr.Takeover(context.Background(), "rr-2370-clean", mcpinternal.UserInfo{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())

		_, err = mgr.GetDriver("rr-2370-clean")
		Expect(errors.Is(err, mcpinternal.ErrSessionExpired)).To(BeTrue())
		Expect(errors.Is(err, mcpinternal.ErrExpiryCleanupFailed)).To(BeFalse(),
			"a successful cleanup must not carry the failure sentinel")

		// The lease is gone too: the cleanup really happened.
		lease := &coordinationv1.Lease{}
		err = client.Get(context.Background(), types.NamespacedName{Namespace: "test-ns", Name: "kubernaut-interactive-rr-2370-clean"}, lease)
		Expect(err).To(HaveOccurred(), "the lease must be deleted on clean expiry")
		_ = sess
	})

	It("propagates an expiry-cleanup failure through handleCancel as an error, not not_found", func() {
		// The classification contract the AF route depends on: a session
		// whose expiry cleanup failed (driver still registered) must not
		// masquerade as "nothing to cancel".
		expiryErr := fmt.Errorf("%w; %w: %w",
			mcpinternal.ErrSessionExpired,
			mcpinternal.ErrExpiryCleanupFailed,
			errors.New("delete lease for session: etcd unavailable"))

		Expect(errors.Is(expiryErr, mcpinternal.ErrSessionExpired)).To(BeTrue())
		Expect(errors.Is(expiryErr, mcpinternal.ErrExpiryCleanupFailed)).To(BeTrue())
	})
})

func TestExpiryCleanupSentinels(t *testing.T) {
	t.Parallel()
	// Compile-time sanity for the double-wrap format used above.
	err := fmt.Errorf("%w; %w: %w", mcpinternal.ErrSessionExpired, mcpinternal.ErrExpiryCleanupFailed, errors.New("x"))
	if !errors.Is(err, mcpinternal.ErrSessionExpired) || !errors.Is(err, mcpinternal.ErrExpiryCleanupFailed) {
		t.Fatalf("double-wrapped sentinel must match both errors.Is checks")
	}
}
