/*
Copyright 2025 Jordi Gil.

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

package infrastructure

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// DD-TESTING-003: E2E must-gather runs the production image as a local
// podman container joined to the cluster's "kind" podman network -- these
// tests cover the pure, exec-free pieces of that mechanism (arg-building,
// kubeconfig-output cleanup) per this package's convention of separating
// exec.Command wrappers from unit-testable logic (see checkKindVersionOutput
// vs. validateKindVersion in kind_cluster_helpers_test.go).
var _ = Describe("buildMustGatherPodmanArgs", func() {
	It("UT-INFRA-MUSTGATHER-001: joins the kind network and mounts kubeconfig + output read-write", func() {
		args := buildMustGatherPodmanArgs(RunMustGatherImageOptions{
			ClusterName: "gateway-e2e",
			Image:       "localhost/must-gather:e2e",
			OutputDir:   "/tmp/mg-output",
		}, "/tmp/mg-kubeconfig-internal.yaml")

		Expect(args).To(ContainElement("--network"))
		Expect(args).To(ContainElement(DefaultMustGatherKindNetwork))
		Expect(args).To(ContainElement("-v"))
		Expect(args).To(ContainElement("/tmp/mg-kubeconfig-internal.yaml:/kubeconfig/kubeconfig-internal.yaml:ro,Z"))
		Expect(args).To(ContainElement("/tmp/mg-output:/must-gather:Z"))
		Expect(args).To(ContainElement("localhost/must-gather:e2e"))
		Expect(args).To(ContainElement("--dest-dir=/must-gather"))
	})

	It("UT-INFRA-MUSTGATHER-002: defaults namespace/workflow-namespace/since/network when unset", func() {
		args := buildMustGatherPodmanArgs(RunMustGatherImageOptions{
			ClusterName: "gateway-e2e",
			Image:       "localhost/must-gather:e2e",
			OutputDir:   "/tmp/mg-output",
		}, "/tmp/mg-kubeconfig-internal.yaml")

		Expect(args).To(ContainElement("--namespace=kubernaut-system"))
		Expect(args).To(ContainElement("--workflow-namespace=kubernaut-workflows"))
		Expect(args).To(ContainElement("--since=24h"))
		Expect(args).To(ContainElement(DefaultMustGatherKindNetwork))
	})

	It("UT-INFRA-MUSTGATHER-003: honors caller-supplied namespace/workflow-namespace/since/network overrides", func() {
		args := buildMustGatherPodmanArgs(RunMustGatherImageOptions{
			ClusterName:       "fleet-e2e",
			Image:             "localhost/must-gather:e2e",
			OutputDir:         "/tmp/mg-output",
			Network:           "custom-net",
			Namespace:         "custom-kubernaut-ns",
			WorkflowNamespace: "custom-workflows-ns",
			Since:             "48h",
		}, "/tmp/mg-kubeconfig-internal.yaml")

		Expect(args).To(ContainElement("custom-net"))
		Expect(args).To(ContainElement("--namespace=custom-kubernaut-ns"))
		Expect(args).To(ContainElement("--workflow-namespace=custom-workflows-ns"))
		Expect(args).To(ContainElement("--since=48h"))
	})

	It("UT-INFRA-MUSTGATHER-004: --rm ensures the container never lingers after collection", func() {
		args := buildMustGatherPodmanArgs(RunMustGatherImageOptions{
			ClusterName: "gateway-e2e",
			Image:       "localhost/must-gather:e2e",
			OutputDir:   "/tmp/mg-output",
		}, "/tmp/mg-kubeconfig-internal.yaml")

		Expect(args).To(ContainElement("--rm"))
	})

	It("UT-INFRA-MUSTGATHER-011: passes each ExtraNamespaces entry as a repeated --extra-namespace flag (Issue #2036/#2194)", func() {
		// Fleet's Kuadrant/Envoy AI Gateway lanes deploy mesh/gateway infra
		// (mcp-system, istio-system, envoy-gateway-system, ...) outside the
		// Helm release namespace -- must-gather's --extra-namespace flag
		// (cmd/must-gather/gather.sh) is how a caller reaches those.
		args := buildMustGatherPodmanArgs(RunMustGatherImageOptions{
			ClusterName:     "fleet-e2e",
			Image:           "localhost/must-gather:e2e",
			OutputDir:       "/tmp/mg-output",
			ExtraNamespaces: []string{"mcp-system", "istio-system"},
		}, "/tmp/mg-kubeconfig-internal.yaml")

		Expect(args).To(ContainElement("--extra-namespace=mcp-system"))
		Expect(args).To(ContainElement("--extra-namespace=istio-system"))
	})

	It("UT-INFRA-MUSTGATHER-012: omits --extra-namespace entirely when ExtraNamespaces is unset (default, single-cluster suites)", func() {
		args := buildMustGatherPodmanArgs(RunMustGatherImageOptions{
			ClusterName: "gateway-e2e",
			Image:       "localhost/must-gather:e2e",
			OutputDir:   "/tmp/mg-output",
		}, "/tmp/mg-kubeconfig-internal.yaml")

		for _, arg := range args {
			Expect(arg).NotTo(HavePrefix("--extra-namespace"))
		}
	})
})

var _ = Describe("stripKindProviderBanner", func() {
	DescribeTable("removing kind's provider-selection banner ahead of the actual kubeconfig YAML",
		func(raw string, expectErr bool, expectedPrefix string) {
			cleaned, err := stripKindProviderBanner([]byte(raw))
			if expectErr {
				Expect(err).To(HaveOccurred())
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(string(cleaned)).To(HavePrefix(expectedPrefix))
		},
		Entry("UT-INFRA-MUSTGATHER-005: strips the podman-provider banner lines",
			"using podman due to KIND_EXPERIMENTAL_PROVIDER\nenabling experimental podman provider\napiVersion: v1\nkind: Config\n",
			false, "apiVersion: v1"),
		Entry("UT-INFRA-MUSTGATHER-006: passes through clean output unchanged",
			"apiVersion: v1\nkind: Config\n",
			false, "apiVersion: v1"),
		Entry("UT-INFRA-MUSTGATHER-007: errors when no apiVersion field is present at all",
			"some unrelated kind CLI error output\n",
			true, ""),
	)
})

// failingWriter is a test double whose Write always fails, counting calls
// so tests can assert the tee disabled further log writes after the first
// failure.
type failingWriter struct {
	err   error
	calls int
}

func (f *failingWriter) Write(_ []byte) (int, error) {
	f.calls++
	return 0, f.err
}

var _ = Describe("bestEffortLogTee", func() {
	// #2936 review (discussion r5051686730): a run-log write failure must
	// not fail the collection — the tee reports the failure once on the
	// caller's writer, disables further log writes, and keeps forwarding.
	It("UT-INFRA-MUSTGATHER-015: a run-log write failure never propagates to the container result", func() {
		var dst bytes.Buffer
		log := &failingWriter{err: errors.New("disk quota exceeded")}
		tee := &bestEffortLogTee{dst: &dst, log: log}

		n, err := tee.Write([]byte("line 1\n"))
		Expect(err).NotTo(HaveOccurred(), "the dst write's result is the tee's result")
		Expect(n).To(Equal(7))
		Expect(dst.String()).To(ContainSubstring("line 1"))
		Expect(dst.String()).To(ContainSubstring("disk quota exceeded"),
			"the first log-write failure is surfaced on the caller's writer")

		_, err = tee.Write([]byte("line 2\n"))
		Expect(err).NotTo(HaveOccurred())
		Expect(dst.String()).To(ContainSubstring("line 2"),
			"forwarding continues after the log broke")
		Expect(log.calls).To(Equal(1),
			"no further log writes after the first failure")
	})

	It("UT-INFRA-MUSTGATHER-016: caller-writer errors and byte counts pass through unchanged", func() {
		dst := &failingWriter{err: errors.New("writer closed")}
		var log bytes.Buffer
		tee := &bestEffortLogTee{dst: dst, log: &log}

		_, err := tee.Write([]byte("payload\n"))
		Expect(err).To(MatchError("writer closed"),
			"exec.Cmd's error propagation over the caller's writer is preserved")
		Expect(log.String()).To(Equal("payload\n"),
			"the log received the bytes even though the destination rejected them")
	})

	It("UT-INFRA-MUSTGATHER-017: a nil log writer degrades to plain forwarding", func() {
		var dst bytes.Buffer
		tee := &bestEffortLogTee{dst: &dst}

		n, err := tee.Write([]byte("forwarded\n"))
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(Equal(10))
		Expect(dst.String()).To(Equal("forwarded\n"))
	})
})

var _ = Describe("RunMustGatherImage input validation", func() {
	DescribeTable("UT-AF-2501-005 [BR-PLATFORM-001.6a]: rejects insecure collector authorities before invoking tools",
		func(authority string) {
			err := RunMustGatherImage(context.Background(), RunMustGatherImageOptions{
				ClusterName: "owned-2501", Image: "test-owned-image", OutputDir: GinkgoT().TempDir(),
				DataStorage: &MustGatherDataStorageOptions{URL: authority},
			}, GinkgoWriter)
			Expect(err).To(MatchError(ContainSubstring("requires an https authority without credentials")))
		}, Entry("plaintext", "http://localhost:8080"), Entry("embedded credentials", "https://user:password@localhost:8080"), Entry("missing authority", "https:///path"))

	It("UT-AF-2501-005 [BR-PLATFORM-001.6a]: refuses to mount credentials from the archive tree", func() {
		dir := GinkgoT().TempDir()
		ca, token := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token")
		Expect(os.WriteFile(ca, []byte("test-owned-ca"), 0600)).To(Succeed())
		Expect(os.WriteFile(token, []byte("test-owned-token"), 0600)).To(Succeed())
		err := RunMustGatherImage(context.Background(), RunMustGatherImageOptions{
			ClusterName: "owned-2501", Image: "test-owned-image", OutputDir: dir,
			DataStorage: &MustGatherDataStorageOptions{URL: "https://localhost:8080", CAFile: ca, TokenFile: token},
		}, GinkgoWriter)
		Expect(err).To(MatchError(ContainSubstring("must remain outside the output directory")))
	})

	It("IT-AF-2501-002: actual runner supplies file mounts, TLS authority and external connection target", func() {
		dir := GinkgoT().TempDir()
		GinkgoT().Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		Expect(os.WriteFile(filepath.Join(dir, "kind"), []byte("#!/bin/bash\nprintf 'apiVersion: v1\\nkind: Config\\n'\n"), 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "podman"), []byte("#!/bin/bash\nprintf '%s\\n' \"$@\"\n"), 0755)).To(Succeed())
		ca, token := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token")
		Expect(os.WriteFile(ca, []byte("synthetic CA"), 0600)).To(Succeed())
		Expect(os.WriteFile(token, []byte("credential-must-not-be-in-argv-2501"), 0600)).To(Succeed())
		var log bytes.Buffer
		Expect(RunMustGatherImage(context.Background(), RunMustGatherImageOptions{
			ClusterName: "owned-2501", Image: "test-owned-image", OutputDir: filepath.Join(dir, "output"),
			DataStorage: &MustGatherDataStorageOptions{URL: "https://data-storage-service.kubernaut-system.svc:8080",
				ConnectTo: "data-storage-service.kubernaut-system.svc:8080:10.89.0.5:30089", CAFile: ca, TokenFile: token},
		}, &log)).To(Succeed())
		Expect(log.String()).To(ContainSubstring(ca + ":/datastorage/ca.crt:ro,Z"))
		Expect(log.String()).To(ContainSubstring(token + ":/datastorage/token:ro,Z"))
		Expect(log.String()).To(ContainSubstring("DATASTORAGE_TOKEN_FILE=/datastorage/token"))
		Expect(log.String()).To(ContainSubstring("DATASTORAGE_CA_FILE=/datastorage/ca.crt"))
		Expect(log.String()).To(ContainSubstring("DATASTORAGE_CONNECT_TO=data-storage-service.kubernaut-system.svc:8080:10.89.0.5:30089"))
		Expect(log.String()).ToNot(ContainSubstring("credential-must-not-be-in-argv-2501"))
		Expect(strings.Index(log.String(), "DATASTORAGE_URL=")).To(BeNumerically("<", strings.Index(log.String(), "test-owned-image\n")), "container environment must precede the image")
	})
	It("UT-INFRA-MUSTGATHER-008: rejects a missing ClusterName before shelling out", func() {
		err := RunMustGatherImage(context.Background(), RunMustGatherImageOptions{
			Image:     "localhost/must-gather:e2e",
			OutputDir: "/tmp/mg-output",
		}, GinkgoWriter)
		Expect(err).To(MatchError(ContainSubstring("ClusterName")))
	})

	It("UT-INFRA-MUSTGATHER-009: rejects a missing Image before shelling out", func() {
		err := RunMustGatherImage(context.Background(), RunMustGatherImageOptions{
			ClusterName: "gateway-e2e",
			OutputDir:   "/tmp/mg-output",
		}, GinkgoWriter)
		Expect(err).To(MatchError(ContainSubstring("Image")))
	})

	It("UT-INFRA-MUSTGATHER-010: rejects a missing OutputDir before shelling out", func() {
		err := RunMustGatherImage(context.Background(), RunMustGatherImageOptions{
			ClusterName: "gateway-e2e",
			Image:       "localhost/must-gather:e2e",
		}, GinkgoWriter)
		Expect(err).To(MatchError(ContainSubstring("OutputDir")))
	})

	// #2935: the container's own output is the only record of WHY the
	// fail-closed post-sanitize gates (e.g. the #2839/#2891 betterleaks
	// gate) refused to ship. In the E2E suites' multi-proc mode the
	// caller's GinkgoWriter is not flushed to the job log for a failing
	// spec, and the container is --rm'd, so that record was lost on every
	// failure. RunMustGatherImage must persist it beside (never inside)
	// the collection directory.
	It("UT-INFRA-MUSTGATHER-013 (#2935): persists container output to a run log even when the container fails", func() {
		dir := GinkgoT().TempDir()
		GinkgoT().Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		Expect(os.WriteFile(filepath.Join(dir, "kind"), []byte("#!/bin/sh\nprintf 'apiVersion: v1\\nkind: Config\\n'\n"), 0755)).To(Succeed())
		// A failing collector mimicking gather.sh's fail-closed gate: the
		// refusal reason lands on stderr, then the process exits 1.
		Expect(os.WriteFile(filepath.Join(dir, "podman"), []byte(
			"#!/bin/sh\nprintf 'ERROR: secret scanner (betterleaks) verification did not complete. Refusing to ship.\\n' >&2\nexit 1\n"), 0755)).To(Succeed())
		outputDir := filepath.Join(dir, "output")
		var log bytes.Buffer
		err := RunMustGatherImage(context.Background(), RunMustGatherImageOptions{
			ClusterName: "owned-2935", Image: "test-owned-image", OutputDir: outputDir,
		}, &log)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must-gather container run failed"),
			"the wrapper error must name the failing container run")
		runLog, readErr := os.ReadFile(filepath.Join(outputDir, "must-gather-run.log"))
		Expect(readErr).NotTo(HaveOccurred(),
			"the run log must exist beside the collection dir even though the container was --rm'd")
		Expect(string(runLog)).To(ContainSubstring("secret scanner (betterleaks) verification did not complete"),
			"the gate's exact refusal reason must survive the container's removal (#2935)")
	})

	It("UT-INFRA-MUSTGATHER-014 (#2935): the run log lands outside the archived collection tree on the success path too", func() {
		dir := GinkgoT().TempDir()
		GinkgoT().Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		Expect(os.WriteFile(filepath.Join(dir, "kind"), []byte("#!/bin/sh\nprintf 'apiVersion: v1\\nkind: Config\\n'\n"), 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "podman"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0755)).To(Succeed())
		outputDir := filepath.Join(dir, "output")
		// Seed a collection subdirectory exactly as gather.sh produces it
		// (OutputDir/<collection-name>/datastorage/...) so the isolation
		// assertions below are non-vacuous: the glob must resolve this file
		// and must not resolve the run log.
		colDir := filepath.Join(outputDir, "kubernaut-must-gather-fake")
		auditFile := filepath.Join(colDir, "datastorage", "audit-events.json")
		Expect(os.MkdirAll(filepath.Dir(auditFile), 0755)).To(Succeed())
		Expect(os.WriteFile(auditFile, []byte("[]"), 0600)).To(Succeed())
		var log bytes.Buffer
		Expect(RunMustGatherImage(context.Background(), RunMustGatherImageOptions{
			ClusterName: "owned-2935", Image: "test-owned-image", OutputDir: outputDir,
		}, &log)).To(Succeed())

		runLogPath := filepath.Join(outputDir, "must-gather-run.log")
		runLog, readErr := os.ReadFile(runLogPath)
		Expect(readErr).NotTo(HaveOccurred())
		Expect(string(runLog)).To(ContainSubstring("test-owned-image"),
			"the success-path run log captures the container invocation output")

		By("the E2E spec's datastorage glob resolves the collection file, never the run log")
		matches, globErr := filepath.Glob(filepath.Join(outputDir, "*", "datastorage", "audit-events.json"))
		Expect(globErr).NotTo(HaveOccurred())
		Expect(matches).To(ConsistOf(auditFile),
			"OutputDir/*/datastorage/audit-events.json must resolve the seeded collection file — proving the glob discriminates and the run log does not match it")
		Expect(runLogPath).NotTo(Equal(auditFile))

		By("the run log is a top-level sibling of the collection directory, never a member of it")
		info, statErr := os.Stat(runLogPath)
		Expect(statErr).NotTo(HaveOccurred())
		Expect(info.Mode().IsRegular()).To(BeTrue())
		Expect(filepath.Dir(runLogPath)).To(Equal(outputDir),
			"the run log sits at the OutputDir root; gather.sh's tar step archives only the collection subdirectory, so the log never enters the shipped bundle")
		archives, archiveErr := filepath.Glob(filepath.Join(outputDir, "*.tar.gz"))
		Expect(archiveErr).NotTo(HaveOccurred())
		Expect(archives).To(BeEmpty())
	})

	// #2936 review round-1: the log-open-failure branch is distinct behavior
	// (warn on the writer, proceed without the log, container-failure error
	// omits the "(full container output: ...)" suffix) and must be
	// exercised, not just assumed. Forcing the open failure portably: a
	// directory at the log path makes OpenFile fail with EISDIR on every
	// platform (chmod-based tricks don't hold under root/admin users).
	It("UT-INFRA-MUSTGATHER-018: a log-open failure is surfaced and never fails the collection", func() {
		dir := GinkgoT().TempDir()
		GinkgoT().Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		Expect(os.WriteFile(filepath.Join(dir, "kind"), []byte("#!/bin/sh\nprintf 'apiVersion: v1\\nkind: Config\\n'\n"), 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "podman"), []byte("#!/bin/sh\nprintf 'collection ok\\n'\n"), 0755)).To(Succeed())
		outputDir := filepath.Join(dir, "output")
		Expect(os.MkdirAll(filepath.Join(outputDir, "must-gather-run.log"), 0755)).To(Succeed(),
			"a directory at the log path forces the OpenFile failure")

		var log bytes.Buffer
		Expect(RunMustGatherImage(context.Background(), RunMustGatherImageOptions{
			ClusterName: "owned-2936", Image: "test-owned-image", OutputDir: outputDir,
		}, &log)).To(Succeed(),
			"a run-log open failure must never fail an otherwise-successful collection")
		Expect(log.String()).To(ContainSubstring("could not create must-gather run log"),
			"the open failure is surfaced on the caller's writer, never swallowed")
		Expect(log.String()).To(ContainSubstring("continuing without it"))
	})
})
