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
	"archive/tar"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
)

var _ = Describe("DemoHelmOptions.Validate", func() {
	DescribeTable("reporting every missing required LLM flag in one pass",
		func(opts DemoHelmOptions, expectErr bool, expectedSubstrings []string) {
			err := opts.Validate()
			if !expectErr {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(HaveOccurred())
			for _, s := range expectedSubstrings {
				Expect(err.Error()).To(ContainSubstring(s))
			}
		},
		Entry("UT-INFRA-FLEETDEMO-001: all required fields set passes",
			DemoHelmOptions{
				LLMProvider: "openai_compatible",
				LLMModel:    "gpt-4o",
				LLMEndpoint: "https://api.openai.com/v1",
			}, false, nil),
		Entry("UT-INFRA-FLEETDEMO-002: missing everything reports every flag",
			DemoHelmOptions{}, true,
			[]string{"-llm-provider", "-llm-model", "-llm-endpoint"}),
		Entry("UT-INFRA-FLEETDEMO-003: missing only the endpoint reports just that one",
			DemoHelmOptions{
				LLMProvider: "openai_compatible",
				LLMModel:    "gpt-4o",
			}, true, []string{"-llm-endpoint"}),
		Entry("UT-INFRA-FLEETDEMO-038: vertex_ai without project/location reports both flags",
			DemoHelmOptions{
				LLMProvider: "vertex_ai",
				LLMModel:    "claude-haiku-4-5@20251001",
				LLMEndpoint: "https://us-central1-aiplatform.googleapis.com",
			}, true, []string{"-vertex-project", "-vertex-location"}),
		Entry("UT-INFRA-FLEETDEMO-039: vertex_ai with project/location passes",
			DemoHelmOptions{
				LLMProvider:    "vertex_ai",
				LLMModel:       "claude-haiku-4-5@20251001",
				LLMEndpoint:    "https://us-central1-aiplatform.googleapis.com",
				VertexProject:  "my-gcp-project",
				VertexLocation: "us-central1",
			}, false, nil),
		Entry("UT-INFRA-FLEETDEMO-040: non-vertex provider without project/location passes",
			DemoHelmOptions{
				LLMProvider: "openai_compatible",
				LLMModel:    "gpt-4o",
				LLMEndpoint: "https://api.openai.com/v1",
			}, false, nil),
		Entry("UT-INFRA-FLEETDEMO-043: vertex_ai without endpoint passes (endpoint derived from project/location, issue #2355)",
			DemoHelmOptions{
				LLMProvider:    "vertex_ai",
				LLMModel:       "claude-haiku-4-5@20251001",
				VertexProject:  "my-gcp-project",
				VertexLocation: "us-central1",
			}, false, nil),
		Entry("UT-INFRA-FLEETDEMO-044: openai_compatible without endpoint still fails",
			DemoHelmOptions{
				LLMProvider: "openai_compatible",
				LLMModel:    "gpt-4o",
			}, true, []string{"-llm-endpoint"}),
	)
})

func demoBoolPointer(value bool) *bool {
	return &value
}

var _ = Describe("resolveDemoReasoning", func() {
	DescribeTable("resolves model-family defaults and explicit overrides",
		func(opts DemoHelmOptions, wantEnabled bool, wantEffort, wantOverride string) {
			enabled, effort, capabilityOverride := resolveDemoReasoning(opts)
			Expect(enabled).To(Equal(wantEnabled))
			Expect(effort).To(Equal(wantEffort))
			Expect(capabilityOverride).To(Equal(wantOverride))
		},
		Entry("UT-INFRA-FLEETDEMO-052 [BR-PLATFORM-014]: gpt-5.6-luna defaults to no reasoning tokens",
			DemoHelmOptions{LLMProvider: "openai", LLMModel: "gpt-5.6-luna"},
			true, "none", ""),
		Entry("UT-INFRA-FLEETDEMO-062 [BR-PLATFORM-014]: GPT Luna model versions default to no reasoning effort for function-tool compatibility",
			DemoHelmOptions{LLMProvider: "openai", LLMModel: "gpt-6-luna"},
			true, "none", ""),
		Entry("UT-INFRA-FLEETDEMO-063 [BR-PLATFORM-014]: newer GPT versions use the same default across model variants",
			DemoHelmOptions{LLMProvider: "openai", LLMModel: "GPT-7.2-SOL-preview"},
			true, "none", ""),
		Entry("UT-INFRA-FLEETDEMO-065 [BR-PLATFORM-014]: GPT 5.6 Terra defaults to no reasoning effort",
			DemoHelmOptions{LLMProvider: "openai", LLMModel: "gpt-5.6-terra"},
			true, "none", ""),
		Entry("UT-INFRA-FLEETDEMO-066 [BR-PLATFORM-014]: GPT 5.6 base alias defaults to no reasoning effort",
			DemoHelmOptions{LLMProvider: "openai", LLMModel: "gpt-5.6"},
			true, "none", ""),
		Entry("UT-INFRA-FLEETDEMO-053 [BR-PLATFORM-014]: gpt-5 defaults to minimal effort",
			DemoHelmOptions{LLMProvider: "openai", LLMModel: "gpt-5"},
			true, "minimal", ""),
		Entry("UT-INFRA-FLEETDEMO-054 [BR-PLATFORM-014]: o1 defaults to low effort",
			DemoHelmOptions{LLMProvider: "openai", LLMModel: "o1"},
			true, "low", ""),
		Entry("UT-INFRA-FLEETDEMO-055 [BR-PLATFORM-014]: o3 defaults to low effort",
			DemoHelmOptions{LLMProvider: "openai", LLMModel: "o3-mini"},
			true, "low", ""),
		Entry("UT-INFRA-FLEETDEMO-056 [BR-PLATFORM-014]: o4 defaults to low effort",
			DemoHelmOptions{LLMProvider: "openai", LLMModel: "o4"},
			true, "low", ""),
		Entry("UT-INFRA-FLEETDEMO-057 [BR-PLATFORM-014]: gpt-4o remains disabled",
			DemoHelmOptions{LLMProvider: "openai", LLMModel: "gpt-4o"},
			false, "", ""),
		Entry("UT-INFRA-FLEETDEMO-058 [BR-PLATFORM-014]: custom OpenAI-compatible GPT-like names do not infer support",
			DemoHelmOptions{LLMProvider: "openai_compatible", LLMModel: "gpt-5"},
			false, "", ""),
		Entry("UT-INFRA-FLEETDEMO-059 [BR-PLATFORM-014]: explicit custom enablement opts into the OpenAI effort dialect",
			DemoHelmOptions{
				LLMProvider:         "openai_compatible",
				LLMModel:            "custom-reasoning-model",
				LLMReasoningEnabled: demoBoolPointer(true),
				LLMReasoningEffort:  "low",
			},
			true, "low", "force_on"),
		Entry("UT-INFRA-FLEETDEMO-060 [BR-PLATFORM-014]: explicit disablement wins over a model default",
			DemoHelmOptions{
				LLMProvider:         "openai",
				LLMModel:            "gpt-5",
				LLMReasoningEnabled: demoBoolPointer(false),
			},
			false, "", "force_off"),
	)

	It("UT-INFRA-FLEETDEMO-061 [SI-10]: rejects an unsupported effort value", func() {
		opts := DemoHelmOptions{
			LLMProvider:        "openai",
			LLMModel:           "gpt-5",
			LLMEndpoint:        "https://api.openai.com/v1",
			LLMReasoningEffort: "extreme",
		}
		Expect(opts.Validate()).To(MatchError(ContainSubstring("reasoning.effort")))
	})
})

var _ = Describe("demo local image loading", func() {
	It("UT-INFRA-FLEETDEMO-049 [BR-PLATFORM-014]: builds all native local image references without mock-llm", func() {
		expected := []string{
			"localhost/datastorage:demo-tag",
			"localhost/gateway:demo-tag",
			"localhost/aianalysis:demo-tag",
			"localhost/authwebhook:demo-tag",
			"localhost/notification:demo-tag",
			"localhost/remediationorchestrator:demo-tag",
			"localhost/signalprocessing:demo-tag",
			"localhost/workflowexecution:demo-tag",
			"localhost/effectivenessmonitor:demo-tag",
			"localhost/kubernautagent:demo-tag",
			"localhost/apifrontend:demo-tag",
			"localhost/fleetmetadatacache:demo-tag",
			"localhost/db-migrate:demo-tag",
		}

		Expect(demoLocalImageReferences("localhost/", "demo-tag")).To(Equal(expected))
	})

	It("UT-INFRA-FLEETDEMO-050 [BR-PLATFORM-014]: recognizes localhost repositories for Kind loading", func() {
		Expect(isLocalDemoImageRepository("localhost")).To(BeTrue())
		Expect(isLocalDemoImageRepository("localhost/kubernaut")).To(BeTrue())
		Expect(isLocalDemoImageRepository("quay.io/kubernaut-ai")).To(BeFalse())
	})
})

// clearFleetScopeBackendSelectorEnv unsets every environment input
// demoFleetScopeBackendForOperator reads, restoring the originals on
// cleanup, so each demo wiring scenario starts from a clean selector state
// regardless of the ambient environment (#2762).
func clearFleetScopeBackendSelectorEnv() {
	for _, name := range []string{
		"KUBERNAUT_OPERATOR_IMAGE",
		"KUBERNAUT_OPERATOR_ROOT",
		"KUBERNAUT_OPERATOR_SHA",
		"KUBERNAUT_RELEASE_VERSION",
		"KUBERNAUT_RELEASE_LINE",
		"KUBERNAUT_OPERATOR_CHART_PATH",
		"KUBERNAUT_DEPENDENCY_CHART_PATH",
		"KUBERNAUT_OPERATOR_ALLOW_NON_PINNED_DEV",
	} {
		original, existed := os.LookupEnv(name)
		Expect(os.Unsetenv(name)).To(Succeed())
		DeferCleanup(func() { restoreEnvironment(name, original, existed) })
	}
}

var _ = Describe("pre-CR demo image archive contract", func() {
	BeforeEach(func() {
		for _, name := range []string{"KUBERNAUT_CONSOLE_IMAGE", "KUBERNAUT_CONSOLE_IMAGE_TAR"} {
			original, existed := os.LookupEnv(name)
			Expect(os.Unsetenv(name)).To(Succeed())
			DeferCleanup(func() {
				restoreEnvironment(name, original, existed)
			})
		}
	})

	It("UT-INFRA-FLEETDEMO-070 [BR-PLATFORM-014]: ignores the optional hook when no archive is configured", func() {
		Expect(preCRDemoImageArchivesFromEnvironment()).To(BeEmpty())
	})

	It("UT-INFRA-FLEETDEMO-071 [BR-PLATFORM-014]: requires the image reference for a configured archive", func() {
		archive := filepath.Join(GinkgoT().TempDir(), "console-image.tar")
		Expect(os.WriteFile(archive, []byte("verified archive"), 0o600)).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_CONSOLE_IMAGE_TAR", archive)).To(Succeed())

		_, err := preCRDemoImageArchivesFromEnvironment()
		Expect(err).To(MatchError(ContainSubstring("KUBERNAUT_CONSOLE_IMAGE")))
	})

	It("UT-INFRA-FLEETDEMO-072 [BR-PLATFORM-014]: rejects a missing verified archive", func() {
		Expect(os.Setenv("KUBERNAUT_CONSOLE_IMAGE", "localhost/kubernaut-console:test")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_CONSOLE_IMAGE_TAR", filepath.Join(GinkgoT().TempDir(), "missing.tar"))).To(Succeed())

		_, err := preCRDemoImageArchivesFromEnvironment()
		Expect(err).To(MatchError(ContainSubstring("KUBERNAUT_CONSOLE_IMAGE_TAR")))
	})

	It("UT-INFRA-FLEETDEMO-073 [BR-PLATFORM-014]: returns the verified Console archive and image contract", func() {
		archive := filepath.Join(GinkgoT().TempDir(), "console-image.tar")
		Expect(os.WriteFile(archive, []byte("verified archive"), 0o600)).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_CONSOLE_IMAGE", "localhost/kubernaut-console:test")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_CONSOLE_IMAGE_TAR", archive)).To(Succeed())

		archives, err := preCRDemoImageArchivesFromEnvironment()
		Expect(err).NotTo(HaveOccurred())
		Expect(archives).To(Equal([]demoImageArchive{{
			Image:       "localhost/kubernaut-console:test",
			ServiceName: "kubernaut-console",
			ArchivePath: archive,
		}}))
	})

	It("UT-INFRA-FLEETDEMO-074 [BR-PLATFORM-014]: rejects an archive that does not contain the configured image", func() {
		archive := filepath.Join(GinkgoT().TempDir(), "console-image.tar")
		writeImageArchiveManifest(archive, "localhost/kubernaut-console:other")
		Expect(os.Setenv("KUBERNAUT_CONSOLE_IMAGE", "localhost/kubernaut-console:test")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_CONSOLE_IMAGE_TAR", archive)).To(Succeed())

		callsPath := setupPreCRCommandStubs(`#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$PRE_CR_CALL_LOG"
if [ "$1" = "load" ]; then
  printf 'Loaded image(s): localhost/kubernaut-console:other\n'
fi
`, `#!/bin/sh
set -eu
printf 'unexpected kind invocation\n' >&2
exit 1
`)

		err := loadPreCRDemoImageArchivesToKind(context.Background(), "demo", io.Discard)
		Expect(err).To(MatchError(ContainSubstring("image archive does not contain image")))
		calls, readErr := os.ReadFile(callsPath)
		Expect(readErr).NotTo(HaveOccurred())
		Expect(string(calls)).NotTo(ContainSubstring("save"))
	})

	It("UT-INFRA-FLEETDEMO-075 [BR-PLATFORM-014]: loads the exact archive image without a registry pull", func() {
		archive := filepath.Join(GinkgoT().TempDir(), "console-image.tar")
		writeImageArchiveManifest(archive, "registry.example:5000/team/kubernaut-console:demo")
		Expect(os.Setenv("KUBERNAUT_CONSOLE_IMAGE", "registry.example:5000/team/kubernaut-console:demo")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_CONSOLE_IMAGE_TAR", archive)).To(Succeed())
		previousRegistry, hadPreviousRegistry := os.LookupEnv("IMAGE_REGISTRY")
		DeferCleanup(func() {
			restoreEnvironment("IMAGE_REGISTRY", previousRegistry, hadPreviousRegistry)
		})
		Expect(os.Setenv("IMAGE_REGISTRY", "registry.example:5000")).To(Succeed())

		callsPath := setupPreCRCommandStubs(`#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$PRE_CR_CALL_LOG"
case "$1" in
  load)
    printf 'Loaded image(s): registry.example:5000/team/kubernaut-console:demo\n'
    ;;
  save)
    previous=''
    for arg in "$@"; do
      if [ "$previous" = "-o" ]; then
        : > "$arg"
        break
      fi
      previous="$arg"
    done
    ;;
  rmi)
    ;;
  pull)
    printf 'unexpected registry pull\n' >&2
    exit 1
    ;;
  *)
    printf 'unexpected podman operation: %s\n' "$1" >&2
    exit 1
    ;;
esac
`, `#!/bin/sh
set -eu
printf 'kind-archive=%s\n' "$3" >> "$PRE_CR_CALL_LOG"
`)

		err := loadPreCRDemoImageArchivesToKind(context.Background(), "demo", io.Discard)
		Expect(err).NotTo(HaveOccurred())
		calls, readErr := os.ReadFile(callsPath)
		Expect(readErr).NotTo(HaveOccurred())
		Expect(string(calls)).NotTo(ContainSubstring("pull"))
		Expect(string(calls)).To(ContainSubstring("kind-archive="))
	})

	It("UT-INFRA-FLEETDEMO-076 [BR-PLATFORM-014]: returns a Kind archive load failure", func() {
		archive := filepath.Join(GinkgoT().TempDir(), "console-image.tar")
		writeImageArchiveManifest(archive, "localhost/kubernaut-console:test")
		Expect(os.Setenv("KUBERNAUT_CONSOLE_IMAGE", "localhost/kubernaut-console:test")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_CONSOLE_IMAGE_TAR", archive)).To(Succeed())

		setupPreCRCommandStubs(`#!/bin/sh
set -eu
case "$1" in
  load)
    printf 'Loaded image(s): localhost/kubernaut-console:test\n'
    ;;
  save)
    previous=''
    for arg in "$@"; do
      if [ "$previous" = "-o" ]; then
        : > "$arg"
        break
      fi
      previous="$arg"
    done
    ;;
  rmi)
    ;;
esac
`, `#!/bin/sh
set -eu
printf 'kind load failed\n' >&2
exit 1
`)

		err := loadPreCRDemoImageArchivesToKind(context.Background(), "demo", io.Discard)
		Expect(err).To(MatchError(ContainSubstring("failed to load image to Kind")))
	})
})

func setupPreCRCommandStubs(podmanScript, kindScript string) string {
	dir := GinkgoT().TempDir()
	logPath := filepath.Join(dir, "calls.log")
	Expect(os.WriteFile(logPath, nil, 0o600)).To(Succeed())
	for name, script := range map[string]string{"podman": podmanScript, "kind": kindScript} {
		Expect(os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755)).To(Succeed())
	}

	previousPath, hadPreviousPath := os.LookupEnv("PATH")
	previousLog, hadPreviousLog := os.LookupEnv("PRE_CR_CALL_LOG")
	Expect(os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))).To(Succeed())
	Expect(os.Setenv("PRE_CR_CALL_LOG", logPath)).To(Succeed())
	DeferCleanup(func() {
		restoreEnvironment("PATH", previousPath, hadPreviousPath)
		restoreEnvironment("PRE_CR_CALL_LOG", previousLog, hadPreviousLog)
	})
	return logPath
}

func writeImageArchiveManifest(path string, imageRefs ...string) {
	manifest, err := json.Marshal([]struct {
		RepoTags []string `json:"RepoTags"`
	}{{RepoTags: imageRefs}})
	Expect(err).NotTo(HaveOccurred())

	archive, err := os.Create(path)
	Expect(err).NotTo(HaveOccurred())
	tarWriter := tar.NewWriter(archive)
	Expect(tarWriter.WriteHeader(&tar.Header{
		Name: "manifest.json",
		Mode: 0o600,
		Size: int64(len(manifest)),
	})).To(Succeed())
	_, err = tarWriter.Write(manifest)
	Expect(err).NotTo(HaveOccurred())
	Expect(tarWriter.Close()).To(Succeed())
	Expect(archive.Close()).To(Succeed())
}

var _ = Describe("demoDefaultAAPolicyRego", func() {
	It("UT-INFRA-FLEETDEMO-022: always requires approval, unconditionally", func() {
		Expect(demoDefaultAAPolicyRego).To(ContainSubstring("default require_approval := true"))
	})
})

var _ = Describe("operator-backed demo CR wiring", func() {
	It("UT-2492-DEMO-003 [BR-PLATFORM-014]: creates a test-owned Console Ingress for the operator Service", func() {
		manifest := BuildDemoConsoleIngressManifest("kubernaut-system")
		Expect(manifest).To(ContainSubstring("kind: Ingress"))
		Expect(manifest).To(ContainSubstring("name: kubernaut-console"))
		Expect(manifest).To(ContainSubstring("ingressClassName: traefik"))
		Expect(manifest).To(ContainSubstring("service:"))
		Expect(strings.Count(manifest, "name: kubernaut-console")).To(Equal(2))
		Expect(manifest).To(ContainSubstring("secretName: console-tls"))
		Expect(manifest).To(ContainSubstring("kubernaut.ai/e2e-owner: upstream-2492"))
		Expect(manifest).NotTo(ContainSubstring("ownerReferences:"))
	})

	It("UT-2492-DEMO-001 [BR-PLATFORM-014]: local mode uses Keycloak and the bootstrap-owned Console credential", func() {
		opts := DemoHelmOptions{
			Mode:        DemoModeLocal,
			Autonomous:  true,
			LLMProvider: "openai_compatible",
			LLMModel:    "gpt-4o",
			LLMEndpoint: "https://api.example.invalid/v1",
		}
		cr, err := BuildKubernautCRManifest(buildDemoOperatorCROptions(opts, nil))
		Expect(err).NotTo(HaveOccurred())
		Expect(cr).To(ContainSubstring("issuerURL: https://keycloak:8443/realms/kubernaut-demo"))
		Expect(cr).To(ContainSubstring("jwksURL: https://keycloak.idp.svc.cluster.local:8443/realms/kubernaut-demo/protocol/openid-connect/certs"))
		Expect(cr).To(ContainSubstring("redirectURL: https://kubernaut-console.local:8843/oauth2/callback"))
		Expect(cr).NotTo(ContainSubstring("ingressClassName:"))
		Expect(cr).NotTo(ContainSubstring("tlsSecretName:"))
		Expect(cr).NotTo(ContainSubstring("ingress:"))
		Expect(cr).NotTo(ContainSubstring("dex"))
		Expect(cr).NotTo(ContainSubstring("console-oauth-creds"))

		var renderedCR operatorCRManifest
		Expect(yaml.Unmarshal([]byte(cr), &renderedCR)).To(Succeed())
		Expect(renderedCR.Spec.DataStorage).To(BeNil())
		Expect(renderedCR.Spec.Console).NotTo(BeNil())
		Expect(renderedCR.Spec.Console.Auth).NotTo(BeNil())

		consoleSecretManifest, err := BuildDemoConsoleOIDCSecretManifest("kubernaut-system")
		Expect(err).NotTo(HaveOccurred())
		var consoleSecret corev1.Secret
		Expect(json.Unmarshal([]byte(consoleSecretManifest), &consoleSecret)).To(Succeed())
		Expect(renderedCR.Spec.Console.Auth.SecretName).To(Equal(consoleSecret.Name))

		var realm struct {
			Clients []struct {
				ClientID string `json:"clientId"`
				Secret   string `json:"secret"`
			} `json:"clients"`
		}
		Expect(json.Unmarshal([]byte(keycloakRealmDemoJSON), &realm)).To(Succeed())
		realmClientIDs := make([]string, 0, len(realm.Clients))
		for _, client := range realm.Clients {
			realmClientIDs = append(realmClientIDs, client.ClientID)
		}
		Expect(realmClientIDs).To(ContainElement(Equal(consoleSecret.StringData["client-id"])))
		realmSecretMatches := false
		for _, client := range realm.Clients {
			if client.ClientID == consoleSecret.StringData["client-id"] {
				realmSecretMatches = client.Secret == consoleSecret.StringData["client-secret"]
				break
			}
		}
		Expect(realmSecretMatches).To(BeTrue(), "console client-secret must match the selected realm client secret")
	})

	It("UT-2492-DEMO-002 [BR-PLATFORM-014]: fleet mode keeps read and WorkflowExecution write credentials distinct", func() {
		fleet := &FleetDeployOptions{
			MCPGatewayEndpoint:        "https://mcp-gateway.example.invalid/mcp",
			MCPGatewayType:            "eaigw",
			MCPGatewayNamespace:       "mcp-system",
			OAuth2TokenURL:            "https://keycloak.idp.svc/token",
			OAuth2CredentialsSecret:   "fleet-read",
			WEOAuth2CredentialsSecret: "fleet-write",
			OAuth2Scopes:              []string{"kube-mcp-server-audience"},
		}
		opts := DemoHelmOptions{Mode: DemoModeFleet, LLMProvider: "openai", LLMModel: "gpt-4o", LLMEndpoint: "https://api.example.invalid/v1"}
		cr, err := BuildKubernautCRManifest(buildDemoOperatorCROptions(opts, fleet))
		Expect(err).NotTo(HaveOccurred())
		Expect(cr).To(ContainSubstring("credentialsSecretRef: fleet-read"))
		Expect(cr).To(ContainSubstring("oauth2CredentialsSecretRef: fleet-write"))
		Expect(cr).NotTo(ContainSubstring("oauth2CredentialsSecretRef: fleet-read"))
	})

	It("UT-2758-DEMO-001 [BR-PLATFORM-014]: default fleet demo CR renders the scopeCheck backend the RC27 release operator requires", func() {
		clearFleetScopeBackendSelectorEnv()
		fleet := &FleetDeployOptions{
			MCPGatewayEndpoint:        "https://mcp-gateway.example.invalid/mcp",
			MCPGatewayType:            "eaigw",
			MCPGatewayNamespace:       "mcp-system",
			OAuth2TokenURL:            "https://keycloak.idp.svc/token",
			OAuth2CredentialsSecret:   "fleet-read",
			WEOAuth2CredentialsSecret: "fleet-write",
			OAuth2Scopes:              []string{"kube-mcp-server-audience"},
		}
		opts := DemoHelmOptions{Mode: DemoModeFleet, LLMProvider: "openai", LLMModel: "gpt-4o", LLMEndpoint: "https://api.example.invalid/v1"}
		cr, err := BuildKubernautCRManifest(buildDemoOperatorCROptions(opts, fleet))
		Expect(err).NotTo(HaveOccurred())
		var renderedCR operatorCRManifest
		Expect(yaml.Unmarshal([]byte(cr), &renderedCR)).To(Succeed())
		Expect(renderedCR.Spec.Fleet).NotTo(BeNil())
		Expect(renderedCR.Spec.Fleet.ScopeCheck).NotTo(BeNil())
		Expect(renderedCR.Spec.Fleet.ScopeCheck.Backend).To(Equal(operatorFleetScopeBackendFMC))
	})

	It("UT-2758-DEMO-002 [BR-PLATFORM-014]: fleet demo CR with an explicit operator image override omits scopeCheck", func() {
		clearFleetScopeBackendSelectorEnv()
		Expect(os.Setenv("KUBERNAUT_OPERATOR_IMAGE", "localhost/kubernaut-operator:816d59ddc62fe67bc8044bc820db528e9b87c569")).To(Succeed())
		fleet := &FleetDeployOptions{
			MCPGatewayEndpoint:        "https://mcp-gateway.example.invalid/mcp",
			MCPGatewayType:            "eaigw",
			OAuth2TokenURL:            "https://keycloak.idp.svc/token",
			OAuth2CredentialsSecret:   "fleet-read",
			WEOAuth2CredentialsSecret: "fleet-write",
		}
		opts := DemoHelmOptions{Mode: DemoModeFleet, LLMProvider: "openai", LLMModel: "gpt-4o", LLMEndpoint: "https://api.example.invalid/v1"}
		cr, err := BuildKubernautCRManifest(buildDemoOperatorCROptions(opts, fleet))
		Expect(err).NotTo(HaveOccurred())
		var renderedCR operatorCRManifest
		Expect(yaml.Unmarshal([]byte(cr), &renderedCR)).To(Succeed())
		Expect(renderedCR.Spec.Fleet).NotTo(BeNil())
		Expect(renderedCR.Spec.Fleet.ScopeCheck).To(BeNil())
	})

	It("UT-2758-DEMO-003 [BR-PLATFORM-014]: fleet demo CR from the pinned operator source checkout omits scopeCheck", func() {
		clearFleetScopeBackendSelectorEnv()
		// #2764: operatorRevision was bumped past kubernaut-operator#647
		// (and #701), so the pinned checkout's CRD no longer carries
		// spec.fleet.scopeCheck and the CR must omit the backend. The
		// source-checkout path requires an explicit operator image
		// (resolveDemoOperatorDeploymentInputs errors without one).
		Expect(os.Setenv("KUBERNAUT_OPERATOR_IMAGE", "localhost/kubernaut-operator:26a3ea9-dev")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_OPERATOR_ROOT", "/tmp/kubernaut-operator")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_OPERATOR_SHA", operatorRevision)).To(Succeed())
		fleet := &FleetDeployOptions{
			MCPGatewayEndpoint:        "https://mcp-gateway.example.invalid/mcp",
			MCPGatewayType:            "eaigw",
			OAuth2TokenURL:            "https://keycloak.idp.svc/token",
			OAuth2CredentialsSecret:   "fleet-read",
			WEOAuth2CredentialsSecret: "fleet-write",
		}
		opts := DemoHelmOptions{Mode: DemoModeFleet, LLMProvider: "openai", LLMModel: "gpt-4o", LLMEndpoint: "https://api.example.invalid/v1"}
		cr, err := BuildKubernautCRManifest(buildDemoOperatorCROptions(opts, fleet))
		Expect(err).NotTo(HaveOccurred())
		var renderedCR operatorCRManifest
		Expect(yaml.Unmarshal([]byte(cr), &renderedCR)).To(Succeed())
		Expect(renderedCR.Spec.Fleet).NotTo(BeNil())
		Expect(renderedCR.Spec.Fleet.ScopeCheck).To(BeNil())
	})

	It("UT-2758-DEMO-004 [BR-PLATFORM-014]: fleet demo CR from a non-pinned operator source checkout omits scopeCheck", func() {
		clearFleetScopeBackendSelectorEnv()
		Expect(os.Setenv("KUBERNAUT_OPERATOR_IMAGE", "localhost/kubernaut-operator:816d59d-dev")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_OPERATOR_ROOT", "/tmp/kubernaut-operator")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_OPERATOR_SHA", "816d59ddc62fe67bc8044bc820db528e9b87c569")).To(Succeed())
		fleet := &FleetDeployOptions{
			MCPGatewayEndpoint:        "https://mcp-gateway.example.invalid/mcp",
			MCPGatewayType:            "eaigw",
			OAuth2TokenURL:            "https://keycloak.idp.svc/token",
			OAuth2CredentialsSecret:   "fleet-read",
			WEOAuth2CredentialsSecret: "fleet-write",
		}
		opts := DemoHelmOptions{Mode: DemoModeFleet, LLMProvider: "openai", LLMModel: "gpt-4o", LLMEndpoint: "https://api.example.invalid/v1"}
		cr, err := BuildKubernautCRManifest(buildDemoOperatorCROptions(opts, fleet))
		Expect(err).NotTo(HaveOccurred())
		var renderedCR operatorCRManifest
		Expect(yaml.Unmarshal([]byte(cr), &renderedCR)).To(Succeed())
		Expect(renderedCR.Spec.Fleet).NotTo(BeNil())
		Expect(renderedCR.Spec.Fleet.ScopeCheck).To(BeNil())
	})

	It("UT-2758-DEMO-008 [BR-PLATFORM-014]: fleet demo CR with both explicit chart paths set omits scopeCheck regardless of the checkout pin", func() {
		clearFleetScopeBackendSelectorEnv()
		// OperatorChartPathsFromEnvironment returns the two explicit chart
		// paths before validating the source checkout, so the CRD comes
		// from the explicit chart — not from the pinned checkout revision.
		Expect(os.Setenv("KUBERNAUT_OPERATOR_ROOT", "/tmp/kubernaut-operator")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_OPERATOR_SHA", operatorRevision)).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_OPERATOR_CHART_PATH", "/tmp/charts/kubernaut-operator")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_DEPENDENCY_CHART_PATH", "/tmp/charts/kubernaut-development-dependencies")).To(Succeed())
		fleet := &FleetDeployOptions{
			MCPGatewayEndpoint:        "https://mcp-gateway.example.invalid/mcp",
			MCPGatewayType:            "eaigw",
			OAuth2TokenURL:            "https://keycloak.idp.svc/token",
			OAuth2CredentialsSecret:   "fleet-read",
			WEOAuth2CredentialsSecret: "fleet-write",
		}
		opts := DemoHelmOptions{Mode: DemoModeFleet, LLMProvider: "openai", LLMModel: "gpt-4o", LLMEndpoint: "https://api.example.invalid/v1"}
		cr, err := BuildKubernautCRManifest(buildDemoOperatorCROptions(opts, fleet))
		Expect(err).NotTo(HaveOccurred())
		var renderedCR operatorCRManifest
		Expect(yaml.Unmarshal([]byte(cr), &renderedCR)).To(Succeed())
		Expect(renderedCR.Spec.Fleet).NotTo(BeNil())
		Expect(renderedCR.Spec.Fleet.ScopeCheck).To(BeNil())
	})

	It("UT-2758-DEMO-006 [BR-PLATFORM-014]: fleet demo CR with an explicit artifacts chart overrides the source checkout and omits scopeCheck", func() {
		clearFleetScopeBackendSelectorEnv()
		// resolveDemoOperatorDeploymentInputs: an explicit artifacts chart
		// wins over the source checkout, so the CRD comes from that chart —
		// not from the pinned checkout revision.
		Expect(os.Setenv("KUBERNAUT_OPERATOR_ROOT", "/tmp/kubernaut-operator")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_OPERATOR_SHA", operatorRevision)).To(Succeed())
		fleet := &FleetDeployOptions{
			MCPGatewayEndpoint:        "https://mcp-gateway.example.invalid/mcp",
			MCPGatewayType:            "eaigw",
			OAuth2TokenURL:            "https://keycloak.idp.svc/token",
			OAuth2CredentialsSecret:   "fleet-read",
			WEOAuth2CredentialsSecret: "fleet-write",
		}
		opts := DemoHelmOptions{Mode: DemoModeFleet, LLMProvider: "openai", LLMModel: "gpt-4o", LLMEndpoint: "https://api.example.invalid/v1", OperatorArtifacts: DemoArtifactOverrides{OperatorChart: "oci://example/kubernaut-operator:post-647"}}
		cr, err := BuildKubernautCRManifest(buildDemoOperatorCROptions(opts, fleet))
		Expect(err).NotTo(HaveOccurred())
		var renderedCR operatorCRManifest
		Expect(yaml.Unmarshal([]byte(cr), &renderedCR)).To(Succeed())
		Expect(renderedCR.Spec.Fleet).NotTo(BeNil())
		Expect(renderedCR.Spec.Fleet.ScopeCheck).To(BeNil())
	})

	It("UT-2758-DEMO-007 [BR-PLATFORM-014]: fleet demo CR from an unvalidated non-pinned checkout omits scopeCheck", func() {
		clearFleetScopeBackendSelectorEnv()
		// ALLOW_NON_PINNED_DEV disables pin enforcement, so an unreadable
		// checkout revision cannot be assumed to match the expected SHA.
		Expect(os.Setenv("KUBERNAUT_OPERATOR_ROOT", "/tmp/kubernaut-operator-does-not-exist")).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_OPERATOR_SHA", operatorRevision)).To(Succeed())
		Expect(os.Setenv("KUBERNAUT_OPERATOR_ALLOW_NON_PINNED_DEV", "true")).To(Succeed())
		fleet := &FleetDeployOptions{
			MCPGatewayEndpoint:        "https://mcp-gateway.example.invalid/mcp",
			MCPGatewayType:            "eaigw",
			OAuth2TokenURL:            "https://keycloak.idp.svc/token",
			OAuth2CredentialsSecret:   "fleet-read",
			WEOAuth2CredentialsSecret: "fleet-write",
		}
		opts := DemoHelmOptions{Mode: DemoModeFleet, LLMProvider: "openai", LLMModel: "gpt-4o", LLMEndpoint: "https://api.example.invalid/v1"}
		cr, err := BuildKubernautCRManifest(buildDemoOperatorCROptions(opts, fleet))
		Expect(err).NotTo(HaveOccurred())
		var renderedCR operatorCRManifest
		Expect(yaml.Unmarshal([]byte(cr), &renderedCR)).To(Succeed())
		Expect(renderedCR.Spec.Fleet).NotTo(BeNil())
		Expect(renderedCR.Spec.Fleet.ScopeCheck).To(BeNil())
	})

	It("UT-2758-DEMO-005 [BR-PLATFORM-014]: fleet demo CR with an explicit chart override omits scopeCheck even with the default RC27 image", func() {
		clearFleetScopeBackendSelectorEnv()
		// The CRD ships with the chart: a post-#647 chart with the default
		// RC27 image must not inherit the RC27 image's pre-#647 contract.
		Expect(os.Setenv("KUBERNAUT_OPERATOR_CHART_PATH", "/tmp/kubernaut-operator/charts/kubernaut-operator")).To(Succeed())
		fleet := &FleetDeployOptions{
			MCPGatewayEndpoint:        "https://mcp-gateway.example.invalid/mcp",
			MCPGatewayType:            "eaigw",
			OAuth2TokenURL:            "https://keycloak.idp.svc/token",
			OAuth2CredentialsSecret:   "fleet-read",
			WEOAuth2CredentialsSecret: "fleet-write",
		}
		opts := DemoHelmOptions{Mode: DemoModeFleet, LLMProvider: "openai", LLMModel: "gpt-4o", LLMEndpoint: "https://api.example.invalid/v1"}
		cr, err := BuildKubernautCRManifest(buildDemoOperatorCROptions(opts, fleet))
		Expect(err).NotTo(HaveOccurred())
		var renderedCR operatorCRManifest
		Expect(yaml.Unmarshal([]byte(cr), &renderedCR)).To(Succeed())
		Expect(renderedCR.Spec.Fleet).NotTo(BeNil())
		Expect(renderedCR.Spec.Fleet.ScopeCheck).To(BeNil())
	})

	It("UT-INFRA-2602-DATASTORAGE-005 [BR-PLATFORM-014]: fleet demo CR references the cert-manager signing Secret", func() {
		fleet := &FleetDeployOptions{
			MCPGatewayEndpoint:        "https://mcp-gateway.example.invalid/mcp",
			MCPGatewayType:            "eaigw",
			OAuth2TokenURL:            "https://keycloak.idp.svc/token",
			OAuth2CredentialsSecret:   "fleet-read",
			WEOAuth2CredentialsSecret: "fleet-write",
		}
		opts := DemoHelmOptions{Mode: DemoModeFleet, LLMProvider: "openai", LLMModel: "gpt-4o", LLMEndpoint: "https://api.example.invalid/v1"}
		cr, err := BuildKubernautCRManifest(buildDemoOperatorCROptions(opts, fleet))
		Expect(err).NotTo(HaveOccurred())

		var renderedCR operatorCRManifest
		Expect(yaml.Unmarshal([]byte(cr), &renderedCR)).To(Succeed())
		Expect(renderedCR.Spec.DataStorage).NotTo(BeNil())
		Expect(renderedCR.Spec.DataStorage.Audit).NotTo(BeNil())
		Expect(renderedCR.Spec.DataStorage.Audit.SigningCertificate).NotTo(BeNil())
		Expect(renderedCR.Spec.DataStorage.Audit.SigningCertificate.SecretName).To(Equal(operatorDataStorageSigningSecret))
	})
})
