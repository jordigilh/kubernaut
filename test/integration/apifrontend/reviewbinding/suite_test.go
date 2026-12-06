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

// Package reviewbinding is a Podman-free envtest suite for the API Frontend
// approval reviewed-content binding (#2760, DD-AF-018, BR-ORCH-025/026). It starts a real API
// server and drives the production tool handlers, without the DataStorage or
// agent images the full apifrontend integration suite requires.
package reviewbinding_test

import (
	"path/filepath"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	remediationworkflowv1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
)

func TestReviewBinding(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "AF RAR Reviewed-Content Binding Envtest Suite")
}

// startReviewBindingEnvironment installs the Kubernaut CRDs and returns a
// client. Each spec owns its API server so the suite stays parallel-safe.
//
// The environment stop is registered as a DeferCleanup here, before any spec
// registers resource cleanup, so Ginkgo's LIFO cleanup order deletes fixtures
// while the API server is still running. A Go defer would run before every
// DeferCleanup node and silently fail the deletes against a stopped server.
func startReviewBindingEnvironment() client.Client {
	GinkgoHelper()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	// Register the stop before Start so a partially started control plane is
	// still torn down when Start fails. Registered before any fixture cleanup,
	// so Ginkgo's LIFO order deletes fixtures while the server is running.
	DeferCleanup(func() { Expect(env.Stop()).To(Succeed()) })
	cfg, err := env.Start()
	Expect(err).NotTo(HaveOccurred())
	s := runtime.NewScheme()
	Expect(scheme.AddToScheme(s)).To(Succeed())
	Expect(remediationv1.AddToScheme(s)).To(Succeed())
	Expect(remediationworkflowv1.AddToScheme(s)).To(Succeed())
	c, err := client.New(cfg, client.Options{Scheme: s})
	Expect(err).NotTo(HaveOccurred())
	return c
}
