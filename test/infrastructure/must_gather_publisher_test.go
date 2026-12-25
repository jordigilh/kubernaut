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

package infrastructure

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Issue #2877: the CI failure-artifact publisher must ship only bundles the
// must-gather producer validated end-to-end (fail-closed sanitization +
// archive gate), never the raw expanded collection tree. BR-PLATFORM-001.9;
// FedRAMP AU-9 (artifact readers used to receive what the producer refused
// to publish).
const mustGatherPublisherScript = "scripts/ci/publish_must_gather_bundles.sh"

// mustGatherFixtureRoot builds a /tmp-like output root containing a
// gate-passing bundle, two gate-failing bundles (one carrying unsanitized
// .pre-sanitize leftovers, one truncated/unreadable), and a raw expanded
// collection tree from a failed producer run. It returns the root path.
func mustGatherFixtureRoot() string {
	root := GinkgoT().TempDir()
	outDir := filepath.Join(root, "kubernaut-must-gather", "svc", "cluster")
	Expect(os.MkdirAll(outDir, 0755)).To(Succeed())

	// Gate-passing bundle: sanitized tree, no leftovers. Built with the
	// producer's own archive layout (gather.sh: tar -czf bundle -C DEST
	// COLLECTION_NAME -- every entry carries the top-level
	// kubernaut-must-gather-<ts>-<pid>/ prefix), so the fixture is
	// wire-faithful to what the publisher actually verifies.
	makeBundle := func(name string, files map[string]string) {
		stage := GinkgoT().TempDir()
		collection := filepath.Join(stage, name)
		for rel, content := range files {
			path := filepath.Join(collection, rel)
			Expect(os.MkdirAll(filepath.Dir(path), 0755)).To(Succeed())
			Expect(os.WriteFile(path, []byte(content), 0644)).To(Succeed())
		}
		bundle := filepath.Join(outDir, name+".tar.gz")
		cmd := exec.Command("tar", "-czf", bundle, "-C", stage, name) //nolint:gosec // G204: fixture-controlled args
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "fixture tar: %s", out)
	}
	makeBundle("kubernaut-must-gather-20260123-120000-111", map[string]string{
		"collection-metadata.json": "{}",
	})
	// Rejected-by-producer shape: leftover .pre-sanitize inside the archive.
	makeBundle("kubernaut-must-gather-20260123-120001-222", map[string]string{
		"logs/secret.log.pre-sanitize": "token: probe",
	})
	// Unreadable/truncated archive: a few bytes of gzip header garbage.
	Expect(os.WriteFile(filepath.Join(outDir, "kubernaut-must-gather-20260123-120002-333.tar.gz"), []byte("\x1f\x8bnot-a-tar"), 0644)).To(Succeed())
	// Raw expanded tree from a failed run: partially-sanitized content the
	// producer refused to ship -- the publisher must never archive this.
	rawDir := filepath.Join(outDir, "kubernaut-must-gather-20260123-120003-444")
	Expect(os.MkdirAll(filepath.Join(rawDir, "logs"), 0755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(rawDir, "logs", "gateway.log"), []byte("raw"), 0644)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(rawDir, "collection-metadata.json"), []byte("{}"), 0644)).To(Succeed())
	return root
}

// mustGatherWriteRunLog writes a producer run log (as RunMustGatherImage
// does, beside the collection) into a fixture cluster dir. #2938-on-#2937:
// the publisher extracts only strict-format status lines from these logs.
func mustGatherWriteRunLog(root, clusterDir, content string) {
	logDir := filepath.Join(root, "kubernaut-must-gather", "svc", clusterDir)
	Expect(os.MkdirAll(logDir, 0755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(logDir, "must-gather-run.log"), []byte(content), 0600)).To(Succeed())
}

func runMustGatherPublisher(lane, destDir string, roots ...string) (string, error) {
	script := filepath.Join(getProjectRoot(), mustGatherPublisherScript)
	args := append([]string{script, lane, destDir}, roots...)
	out, err := exec.Command("bash", args...).CombinedOutput() //nolint:gosec // G204: repository-owned script; roots are fixtures
	return string(out), err
}

// skipUnlessGnuTar skips fixture-backed publisher specs on hosts whose tar
// lacks --quoting-style (macOS bsdtar). The publisher script pins
// --quoting-style=literal deliberately (see gather.sh's archive gate: an
// inherited quoting style defeats the leftover grep), and every CI lane
// that runs these specs (must-gather-e2e-test job, ubuntu-26.04 runners)
// has GNU tar. This is an environment guard, not a deferred test. The
// probe lists a valid empty archive: /dev/null itself is not a tar file,
// so GNU tar rejects it and the guard would skip everywhere.
func skipUnlessGnuTar() {
	// Mirror the gate's env -u TAR_OPTIONS: a stray TAR_OPTIONS must not
	// skip the specs on a host where the publisher's probe would succeed.
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "TAR_OPTIONS=") {
			env = append(env, kv)
		}
	}
	tmp := GinkgoT().TempDir()
	empty := filepath.Join(tmp, "empty.tar")
	create := exec.Command("tar", "-cf", empty, "-T", "/dev/null") //nolint:gosec // G204: fixed args
	create.Env = env
	if err := create.Run(); err != nil {
		Skip("host tar cannot create an empty archive; the publisher's archive gate requires GNU tar, present on CI runners")
	}
	list := exec.Command("tar", "--quoting-style=literal", "-tf", empty) //nolint:gosec // G204: fixture path
	list.Env = env
	if err := list.Run(); err != nil {
		Skip("host tar lacks --quoting-style (BSD tar); the publisher's archive gate requires GNU tar, present on CI runners")
	}
}

var _ = Describe("Must-gather CI publisher [BR-PLATFORM-001.9]", func() {
	It("UT-MG-2877-001: ships only archive-gate-verified bundles, never the raw expanded tree", func() {
		skipUnlessGnuTar()
		root := mustGatherFixtureRoot()
		dest := GinkgoT().TempDir()

		output, err := runMustGatherPublisher("e2e-fixturesvc", dest, filepath.Join(root, "kubernaut-must-gather"))
		Expect(err).NotTo(HaveOccurred(), "publisher output: %s", output)

		shipped, shipErr := filepath.Glob(filepath.Join(dest, "must-gather-e2e-fixturesvc-*.tar.gz"))
		Expect(shipErr).NotTo(HaveOccurred())
		Expect(shipped).To(HaveLen(1), "exactly the one gate-passing bundle ships; got: %s (output: %s)", shipped, output)
		Expect(filepath.Base(shipped[0])).To(Equal("must-gather-e2e-fixturesvc-kubernaut-must-gather-20260123-120000-111.tar.gz"))

		// The raw expanded tree and rejected bundles never ship; no
		// unavailable note or producer status exists for this run (the
		// fixture has no run log).
		entries, listErr := os.ReadDir(dest)
		Expect(listErr).NotTo(HaveOccurred())
		for _, entry := range entries {
			name := entry.Name()
			Expect(name).NotTo(ContainSubstring("120003-444"), "raw expanded tree must not ship: %s", name)
			Expect(name).NotTo(ContainSubstring("120001-222"), "leftover-bearing bundle must not ship: %s", name)
			Expect(name).NotTo(ContainSubstring("120002-333"), "unreadable bundle must not ship: %s", name)
			Expect(name).NotTo(ContainSubstring("must-gather-unavailable"), "note must not be written when a bundle validated: %s", name)
			Expect(name).NotTo(ContainSubstring("must-gather-producer-status"), "no run log in this run: %s", name)
		}
	})

	It("UT-MG-2877-002: writes the unavailable note when no validated bundle exists", func() {
		skipUnlessGnuTar()
		root := mustGatherFixtureRoot()
		// Remove the only gate-passing bundle: producer failed closed and
		// deleted its archive; only the raw tree and rejected bundles remain.
		Expect(os.Remove(filepath.Join(root, "kubernaut-must-gather", "svc", "cluster", "kubernaut-must-gather-20260123-120000-111.tar.gz"))).To(Succeed())
		// Producer run log: one strict-format status line (the refusal
		// reason) plus a non-conforming line the strict regex must drop.
		mustGatherWriteRunLog(root, "cluster",
			"Phase 10: Sanitizing...\nMUST-GATHER-STATUS: reason=secret-scan-refused\nMUST-GATHER-STATUS: reason=leaked <secret>\n")
		dest := GinkgoT().TempDir()

		output, err := runMustGatherPublisher("integration-fixturesvc", dest, filepath.Join(root, "kubernaut-must-gather"))
		Expect(err).NotTo(HaveOccurred(), "publisher must not fail the already-failed job; output: %s", output)

		notePath := filepath.Join(dest, "must-gather-unavailable-integration-fixturesvc.txt")
		note, readErr := os.ReadFile(notePath) //nolint:gosec // G304: fixture path
		Expect(readErr).NotTo(HaveOccurred(), "an honest note must replace the silently-missing artifact")
		Expect(string(note)).To(ContainSubstring("No validated must-gather bundle"))
		// The producer's bounded outcome is embedded in the note, so the
		// refusal reason survives runner teardown (#2938-on-#2937 finding).
		Expect(string(note)).To(ContainSubstring("MUST-GATHER-STATUS: reason=secret-scan-refused"))
		Expect(string(note)).NotTo(ContainSubstring("leaked"), "non-conforming lines must never ship")

		shipped, shipErr := filepath.Glob(filepath.Join(dest, "*.tar.gz"))
		Expect(shipErr).NotTo(HaveOccurred())
		Expect(shipped).To(BeEmpty(), "no bundle may ship without validation; got: %s", shipped)
	})

	It("UT-MG-2877-004: publishes the bounded producer status beside shipped bundles and for interrupted runs", func() {
		skipUnlessGnuTar()
		root := mustGatherFixtureRoot()
		// Cluster A: refused producer whose bundle is gone, but cluster B's
		// gate-passing bundle ships (multi-cluster case) — the status file
		// must still surface cluster A's refusal reason. Includes a
		// conforming-but-unknown enum line: the extraction is bounded by
		// FORMAT, not by a closed enum set (documented acceptance).
		mustGatherWriteRunLog(root, "clustera",
			"MUST-GATHER-STATUS: reason=secret-scan-refused\nMUST-GATHER-STATUS: reason=attacker-chosen-enum\nMUST-GATHER-STATUS: reason=leaked <secret>\n")
		// Cluster B: run log with no status line (killed on the gather
		// timeout) — must be distinguishable from "must-gather never ran".
		mustGatherWriteRunLog(root, "clusterb", "Phase 6: collecting events...\n")
		dest := GinkgoT().TempDir()

		output, err := runMustGatherPublisher("e2e-fleetfixture", dest, filepath.Join(root, "kubernaut-must-gather"))
		Expect(err).NotTo(HaveOccurred(), "publisher output: %s", output)

		// Cluster B's bundle ships.
		shipped, shipErr := filepath.Glob(filepath.Join(dest, "must-gather-e2e-fleetfixture-*.tar.gz"))
		Expect(shipErr).NotTo(HaveOccurred())
		Expect(shipped).To(HaveLen(1), "cluster B's gate-passing bundle ships; got: %s", shipped)

		// The producer-status artifact ships alongside, with per-cluster
		// attribution, only strict-format lines, and an explicit
		// no-terminal-status entry for the interrupted run.
		statusPath := filepath.Join(dest, "must-gather-producer-status-e2e-fleetfixture.txt")
		status, readErr := os.ReadFile(statusPath) //nolint:gosec // G304: fixture path
		Expect(readErr).NotTo(HaveOccurred(), "the bounded producer outcome must ship beside the bundle")
		statusText := string(status)
		Expect(statusText).To(ContainSubstring("clustera: MUST-GATHER-STATUS: reason=secret-scan-refused"))
		Expect(statusText).To(ContainSubstring("clustera: MUST-GATHER-STATUS: reason=attacker-chosen-enum"),
			"the extraction is format-bounded, not enum-validated (documented acceptance)")
		Expect(statusText).To(ContainSubstring("clusterb: no terminal status"))
		Expect(statusText).NotTo(ContainSubstring("leaked"), "non-conforming lines must never ship")

		// No unavailable note when a bundle shipped.
		_, statErr := os.Stat(filepath.Join(dest, "must-gather-unavailable-e2e-fleetfixture.txt"))
		Expect(os.IsNotExist(statErr)).To(BeTrue(), "no unavailable note when a bundle validated")
	})

	It("UT-MG-2877-003: ci-pipeline.yml publishes gated bundles and tars no raw kubernaut-must-gather tree", func() {
		body, err := os.ReadFile(filepath.Join(getProjectRoot(), ".github/workflows/ci-pipeline.yml")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())
		text := string(body)

		Expect(strings.Count(text, "publish_must_gather_bundles.sh")).To(Equal(3),
			"integration, CEL-regression and E2E collect steps must all invoke the gated-bundle publisher")
		Expect(text).NotTo(ContainSubstring("-C /tmp kubernaut-must-gather"),
			"no collect step may tar the raw /tmp/kubernaut-must-gather tree (issue #2877)")
		Expect(strings.Count(text, "must-gather-unavailable-*.txt")).To(Equal(3),
			"every must-gather upload step must also upload the unavailable note")
		Expect(strings.Count(text, "must-gather-producer-status-*.txt")).To(Equal(3),
			"every must-gather upload step must also upload the bounded producer-status artifact")
		Expect(text).NotTo(ContainSubstring("kind export logs"),
			"the ungated raw kind-export fallback is deliberately dropped (issue #2877)")
	})
})
