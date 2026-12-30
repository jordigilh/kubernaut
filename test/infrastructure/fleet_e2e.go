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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/jordigilh/kubernaut/pkg/fleet/fmc"
	"github.com/jordigilh/kubernaut/pkg/fleet/mcpclient"
	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

// goconst dedup: test-fixture literals deduplicated below.
const (
	kubeMcpServerRoute         = "kube-mcp-server-route"
	kubeMcpServerRemoteRoute   = "kube-mcp-server-remote-route"
	fleetRemoteClusterID       = "remote-cluster"
	fleetHubClusterID          = "hub"
	fleetAlertManagerGatewaySA = "fleet-alertmanager-gateway-sa"
	// DefaultMCPGatewayNamespace mirrors DD-TEST-020's production platform boundary:
	// MCP Gateway resources and the hub kube-mcp-server are not bundled with
	// Kubernaut's application namespace.
	DefaultMCPGatewayNamespace = "mcp-system"
)

// KubeMCPServerImage is the current Go-native K8s MCP server image.
// Pin this external image by digest: the mutable latest tag changed its
// token-exchange configuration schema without a Kubernaut source change,
// breaking all fleet E2E suites.
// KubeMCPServerImage pins kubernetes-mcp-server v0.1.2, which includes api_resources_list.
const KubeMCPServerImage = "ghcr.io/containers/kubernetes-mcp-server@sha256:c289505b06079d7f265a6fef977ce1abbfbbb4271772db17db5b58edbf44c255"

// FleetGatewayVersionOverrides contains optional operator-supplied versions
// for the Envoy AI Gateway demo stack. Empty fields use the validated Agent
// Router v1.2.0 compatibility matrix.
type FleetGatewayVersionOverrides struct {
	EnvoyGatewayVersion string `yaml:"envoyGatewayVersion"`
	AgentRouterVersion  string `yaml:"agentRouterVersion"`
}

// FleetGatewayVersions is the effective version matrix used by a provisioned
// Envoy AI Gateway stack.
type FleetGatewayVersions struct {
	EnvoyGatewayVersion string
	AgentRouterVersion  string
	source              string
}

// resolveFleetGatewayVersions applies validated defaults to optional operator
// overrides and records whether the effective matrix was supplied explicitly.
func resolveFleetGatewayVersions(overrides FleetGatewayVersionOverrides) FleetGatewayVersions {
	versions := FleetGatewayVersions{
		EnvoyGatewayVersion: defaultEnvoyGatewayHelmVersion,
		AgentRouterVersion:  defaultAgentRouterHelmVersion,
		source:              "validated default",
	}
	if version := strings.TrimSpace(overrides.EnvoyGatewayVersion); version != "" {
		versions.EnvoyGatewayVersion = version
		versions.source = "operator-supplied"
	}
	if version := strings.TrimSpace(overrides.AgentRouterVersion); version != "" {
		versions.AgentRouterVersion = version
		versions.source = "operator-supplied"
	}
	return versions
}

// Report returns the effective matrix printed by the demo setup. Gateway API
// and Envoy proxy versions are exact for the validated default matrix; custom
// Envoy Gateway versions own those bundled dependency versions.
func (v FleetGatewayVersions) Report() string {
	gatewayAPIVersion := defaultGatewayAPIVersion
	envoyProxyVersion := defaultEnvoyProxyVersion
	if v.EnvoyGatewayVersion != defaultEnvoyGatewayHelmVersion {
		gatewayAPIVersion = "bundled with " + v.EnvoyGatewayVersion
		envoyProxyVersion = "bundled with " + v.EnvoyGatewayVersion
	}
	return fmt.Sprintf("EAIGW compatibility matrix (%s): Gateway API CRDs: %s, Envoy Gateway: %s, Envoy proxy: %s, Agent Router: %s", v.source, gatewayAPIVersion, v.EnvoyGatewayVersion, envoyProxyVersion, v.AgentRouterVersion)
}

// buildEnvoyGatewayCRDsHelmArgs returns the arguments for the separately
// applied Gateway API and Envoy Gateway CRD chart.
func buildEnvoyGatewayCRDsHelmArgs(versions FleetGatewayVersions) []string {
	return []string{
		"--version", versions.EnvoyGatewayVersion,
		"--set", "crds.gatewayAPI.enabled=true",
		"--set", "crds.envoyGateway.enabled=true",
	}
}

// buildEnvoyGatewayHelmArgs returns the controller chart arguments. The CRDs
// are managed separately, so the chart's bundled CRDs are disabled.
func buildEnvoyGatewayHelmArgs(versions FleetGatewayVersions) []string {
	return []string{
		"--version", versions.EnvoyGatewayVersion,
		"--set", "crds.enabled=false",
		"-f", fmt.Sprintf("https://raw.githubusercontent.com/theagentrouter/agent-router/%s/manifests/envoy-gateway-values.yaml", versions.AgentRouterVersion),
		"--set", "config.envoyGateway.provider.type=Kubernetes",
		"--set", "config.envoyGateway.extensionApis.enableEnvoyPatchPolicy=true",
		"--set", "config.envoyGateway.extensionApis.enableBackend=true",
		"--set", "config.envoyGateway.extensionManager.service.fqdn.hostname=ai-gateway-controller." + eaigwControllerNamespace + ".svc.cluster.local",
		"--set", "config.envoyGateway.extensionManager.service.fqdn.port=1063",
		"--set", "config.envoyGateway.extensionManager.hooks.xdsTranslator.translation.listener.includeAll=true",
		"--set", "config.envoyGateway.extensionManager.hooks.xdsTranslator.translation.route.includeAll=true",
		"--set", "config.envoyGateway.extensionManager.hooks.xdsTranslator.translation.cluster.includeAll=true",
		"--set", "config.envoyGateway.extensionManager.hooks.xdsTranslator.translation.secret.includeAll=true",
		"--set-json", `config.envoyGateway.extensionManager.hooks.xdsTranslator.post=["Translation","Cluster","Route"]`,
		"--set-json", `config.envoyGateway.extensionManager.resources=[{"group":"aigateway.envoyproxy.io","version":"v1beta1","kind":"MCPRoute"}]`,
		"--set", "config.envoyGateway.gateway.controllerName=gateway.envoyproxy.io/gatewayclass-controller",
		"--set", "config.envoyGateway.logging.level.default=info",
	}
}

// buildAgentRouterCRDsHelmArgs returns the Agent Router CRD chart arguments.
func buildAgentRouterCRDsHelmArgs(versions FleetGatewayVersions) []string {
	return []string{"--version", versions.AgentRouterVersion}
}

// buildAgentRouterHelmArgs returns the Agent Router controller chart arguments.
func buildAgentRouterHelmArgs(versions FleetGatewayVersions) []string {
	return []string{
		"--version", versions.AgentRouterVersion,
		"--set", "controller.mcp.sessionEncryption.existingSecret=" + fleetMCPSessionSeedSecretName,
	}
}

// fleetLocalChartSource switches an isolated Fleet qualification run to a
// host-cached chart when its network namespace intentionally has no registry
// or GitHub DNS access. Default runs keep the immutable OCI/URL sources.
func fleetLocalChartSource(_ string, envName string) (string, bool) {
	path := strings.TrimSpace(os.Getenv(envName))
	return path, path != ""
}

func fleetLocalChartArgs(args []string, _ string, valuesPath string) []string {
	result := make([]string, 0, len(args)+2)
	for index := 0; index < len(args); index++ {
		if args[index] == "--version" && index+1 < len(args) {
			index++
			continue
		}
		if args[index] == "-f" && index+1 < len(args) && valuesPath != "" {
			result = append(result, "-f", valuesPath)
			index++
			continue
		}
		result = append(result, args[index])
	}
	return result
}

const fleetMCPSessionSeedSecretName = "mcp-session-seed"

// buildFleetMCPSessionSeedSecretManifest renders the stable Secret consumed by
// Agent Router's MCP session encryption configuration.
func buildFleetMCPSessionSeedSecretManifest(namespace, seed string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: %s
  namespace: %s
type: Opaque
stringData:
  seed: %s
`, fleetMCPSessionSeedSecretName, namespace, seed)
}

// ensureFleetMCPSessionSeedSecret creates the seed only when the Secret is
// absent. API/authentication failures are returned instead of rotating the
// seed and invalidating active MCP sessions.
func generateFleetMCPSessionSeed(size int) (string, error) {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random seed: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func ensureFleetMCPSessionSeedSecret(ctx context.Context, namespace, kubeconfigPath string, writer io.Writer) error {
	check := exec.CommandContext(ctx, "kubectl", "get", "secret", fleetMCPSessionSeedSecretName,
		"-n", namespace, "--kubeconfig", kubeconfigPath, "--ignore-not-found", "-o", "name")
	secretName, err := check.Output()
	if err != nil {
		return fmt.Errorf("check MCP session seed Secret: %w", err)
	}
	if strings.TrimSpace(string(secretName)) != "" {
		_, _ = fmt.Fprintf(writer, "    Reusing MCP session seed Secret %s/%s\n", namespace, fleetMCPSessionSeedSecretName)
		return nil
	}

	seed, err := generateFleetMCPSessionSeed(32)
	if err != nil {
		return fmt.Errorf("generate MCP session encryption seed: %w", err)
	}
	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, buildFleetMCPSessionSeedSecretManifest(namespace, seed)); err != nil {
		return fmt.Errorf("create MCP session seed Secret: %w", err)
	}
	_, _ = fmt.Fprintf(writer, "    Created MCP session seed Secret %s/%s\n", namespace, fleetMCPSessionSeedSecretName)
	return nil
}

const (
	valkeyImage       = "docker.io/valkey/valkey:8.1"
	gatewayAPICRDsURL = "https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.4.1/standard-install.yaml"
	// Kuadrant's controller image version is owned by this upstream ref; the
	// broker and redis images are chosen by that controller at runtime. The
	// harness deliberately does not pin either (see fleetGatewayPreloadImages).
	kuadrantCRDsKustomize    = "https://github.com/Kuadrant/mcp-gateway/config/crd?ref=v0.8.0"
	kuadrantOverlayKustomize = "https://github.com/Kuadrant/mcp-gateway/config/mcp-gateway/overlays/mcp-system?ref=v0.8.0"
	// Istio retired istio-release.storage.googleapis.com (GCP migration; final
	// scream test 2026-12-08..09, permanent decommission 2026-12-16 —
	// istio.io/blog/2026/retirement-of-gcp). Charts now live at blob.istio.io
	// and images at docker.io/istio.
	istioHelmRepoURL = "https://blob.istio.io/istio-release/charts"
	istioHelmVersion = "1.30.2"
	// traefikHelmRepoURL: ingress controller for manual setup-e2e-fleet-infra
	// Console access only (SetupFleetCoreInfrastructure). ingress-nginx was
	// considered but is EOL (best-effort maintenance ended March 2026, no
	// further security fixes) -- Traefik is actively maintained and needs no
	// CRDs for plain networking.k8s.io/v1 Ingress (its Kubernetes Ingress
	// provider is enabled by default). Not used by the "fleet"/"fullpipeline"
	// Ginkgo suites, which never open a browser against Console.
	traefikHelmRepoURL       = "https://traefik.github.io/charts"
	traefikWebNodePort       = 30880
	traefikWebsecureNodePort = 30843

	// Envoy AI Gateway (EAIGW): two separate Helm installs layered on CNCF
	// per the Agent Router v1.2 release matrix. The chart/image names retain
	// their historical ai-gateway prefix even though the project is now named
	// Agent Router. These are validated defaults; FleetCoreDemoOptions can
	// override them for compatibility testing without a Kubernaut release.
	envoyGatewayCRDsHelmChart      = "oci://docker.io/envoyproxy/gateway-crds-helm"
	envoyGatewayHelmChart          = "oci://docker.io/envoyproxy/gateway-helm"
	aiGatewayCRDsHelmChart         = "oci://docker.io/envoyproxy/ai-gateway-crds-helm"
	aiGatewayHelmChart             = "oci://docker.io/envoyproxy/ai-gateway-helm"
	defaultEnvoyGatewayHelmVersion = "v1.9.2"
	defaultAgentRouterHelmVersion  = "v1.2.0"
	defaultGatewayAPIVersion       = "v1.6.1"
	defaultEnvoyProxyVersion       = "v1.39.1"
	// eaigwGatewayNodePort is the DD-TEST-001-allocated NodePort for the
	// EAIGW FMC E2E lane's Gateway listener (next in the Kuadrant-31975 block).
	eaigwGatewayNodePort = 31976

	// eaigwStableServiceName is a harness-owned alias for Envoy Gateway's
	// generated proxy Service. Envoy Gateway appends a hash to its generated
	// Service name, but the Fleet CR is an authored static contract.
	eaigwStableServiceName      = "mcp-gateway"
	eaigwStableServiceNamespace = "envoy-gateway-system"
	eaigwStableGatewayNamespace = "mcp-system"
	eaigwControllerNamespace    = "envoy-ai-gateway-system"

	// gatewayLabelKuadrant/gatewayLabelEAIGW: human-readable gateway-type
	// labels shared across provisionFleetCoreInfra/DeployFleetCoreInfra
	// (fleet_e2e.go) and setupFMCE2EInfrastructure (fleetmetadatacache_e2e.go)
	// -- goconst (Issue #1546 Tier 4).
	gatewayLabelKuadrant = "Kuadrant MCP Gateway"
	gatewayLabelEAIGW    = "Envoy AI Gateway (EAIGW)"

	// fleetAlertManagerGatewaySA: ServiceAccount minted so the fleet demo's
	// hub AlertManager can authenticate its gateway-webhook POSTs (Gateway's
	// BR-GATEWAY-036/037 auth middleware rejects unauthenticated requests
	// with 401 -- demo team report, 2026-09-02). Distinct name from
	// fullpipeline_e2e.go's "fullpipeline-gateway-sa" so both suites' RBAC
	// bindings can coexist if ever run against the same cluster.

	// KubeMCPServerAuthModeKubeconfig makes kube-mcp-server ignore any
	// caller-forwarded Authorization header and always use its own
	// ServiceAccount (ADR-068 Decision #9, "no token delegation"). This is
	// the "fleet" full-pipeline E2E suite's mode (Issue #54 RCA).
	KubeMCPServerAuthModeKubeconfig = "kubeconfig"
	// KubeMCPServerAuthModePassthrough makes kube-mcp-server forward the
	// caller's Bearer token to the target Kubernetes API server, optionally
	// exchanging it first via RFC 8693 Standard Token Exchange when the STS
	// fields below are set. Used by the FMC E2E lane (Spike S17/S18) to
	// validate the real production token-exchange wiring end-to-end.
	KubeMCPServerAuthModePassthrough = "passthrough"
)

// KubeMCPServerAuthConfig configures how kube-mcp-server authenticates to the
// target Kubernetes API server. See KubeMCPServerAuthModeKubeconfig and
// KubeMCPServerAuthModePassthrough for the two supported modes.
type KubeMCPServerAuthConfig struct {
	// Mode is KubeMCPServerAuthModeKubeconfig or KubeMCPServerAuthModePassthrough.
	// Empty defaults to KubeMCPServerAuthModeKubeconfig.
	Mode string

	// ImageReference is the stable local tag used when CI preloads the pinned
	// image into Kind. Empty keeps the immutable upstream digest reference.
	ImageReference string

	// GatewayType selects which MCP Gateway implementation fronts
	// kube-mcp-server: registry.GatewayKuadrant (default, zero value) or
	// registry.GatewayEAIGW (Spike S17/S18). The RFC 8693 token-exchange
	// wiring below (StsClientID etc.) lives entirely inside kube-mcp-server
	// and is identical for both gateways -- only the edge routing/OAuth
	// validation layer differs (ADR-068 Decision #9).
	GatewayType registry.MCPGatewayType

	// MCPGatewayNamespace is the namespace containing the local hub
	// kube-mcp-server and gateway-managed registration resources. Empty keeps
	// backwards compatibility for callers whose gateway and application share
	// one namespace; fleet demo/full-pipeline callers set this to
	// DefaultMCPGatewayNamespace to mirror production.
	MCPGatewayNamespace string

	// The following fields only apply when Mode == KubeMCPServerAuthModePassthrough.

	// RequireOAuth/AuthorizationURL/OAuthAudience configure kube-mcp-server as
	// an OAuth resource server, validating the caller's incoming Bearer token
	// (require_oauth/authorization_url/oauth_audience).
	RequireOAuth     bool
	AuthorizationURL string
	OAuthAudience    string
	// KeycloakNamespace is the namespace Keycloak's own Service actually
	// lives in -- namespace (kubernautSystem) for the "fleet"/"fullpipeline"
	// Ginkgo suites, idpNamespace ("idp") for the demo-only entry point
	// (SetupFleetCoreInfrastructureWithGateway). Empty falls back to
	// whichever namespace the caller passes to deployEnvoyAIGatewayRegistrations/
	// deployKuadrantRegistrations, preserving every existing caller's
	// behavior unchanged. Deliberately separate from AuthorizationURL
	// (already keycloakNamespace-aware via oidcCfg.IssuerURL): the
	// "keycloak-jwks" EAIGW Backend needs Keycloak's bare hostname for DNS
	// resolution, not the full issuer URL AuthorizationURL carries -- found
	// 2026-09-02 when the demo path's Backend hardcoded namespace (kubernaut-system)
	// instead of idpNamespace, so Envoy's JWKS fetch permanently 503'd
	// ("Jwks async fetching... failed", never converging regardless of
	// timeout) even though AuthorizationURL/the token URL were already
	// correct.
	KeycloakNamespace string
	// StsClientID/StsClientSecret/StsAudience drive the RFC 8693 token
	// exchange. Deliberately NOT setting token_exchange_strategy: Spike S18
	// found the pluggable "keycloak-v1" exchanger never sets
	// subject_token_type (pkg/kubernetes/provider_token_exchange.go), which
	// real Keycloak rejects. Leaving the strategy unset routes through the
	// older pkg/kubernetes/sts.go path (Google's externalaccount package),
	// which hardcodes the correct subject_token_type and speaks plain
	// RFC 8693 -- exactly what Keycloak implements.
	StsClientID     string
	StsClientSecret string
	StsAudience     string
	// StsScopes is REQUIRED for Keycloak targets even when the requested
	// scope is already one of the STS client's defaultClientScopes: the
	// externalaccount library always sends a "scope" request parameter
	// (empty string when StsScopes is nil), and Keycloak's token-exchange
	// endpoint rejects an explicitly-empty scope with "invalid_scope:
	// Invalid scopes: " rather than treating it as "no scope filter".
	// kube-mcp-server's own docs (KEYCLOAK_OIDC_SETUP.md) confirm this
	// exact pattern: sts_scopes = ["mcp:openshift"] is set even though
	// "mcp:openshift" is already a default scope of the exchanging client.
	StsScopes []string
	// CAFilePath is the in-container path to the CA bundle trusted for the
	// authorization/STS endpoint's TLS certificate (certificate_authority).
	CAFilePath string

	// BrokerCredentialToken, when set, is a static Bearer token given to the
	// Kuadrant MCP Gateway broker (via MCPServerRegistration.credentialRef)
	// for its own upstream tool-discovery/session-management connection to
	// kube-mcp-server. Kuadrant docs are explicit that this credential is
	// SEPARATE from, and never injected into, client tools/call requests
	// (https://docs.kuadrant.io/dev/mcp-gateway/docs/reference/mcpserverregistration/):
	// the broker still needs its own credential to keep its discovery
	// connection authenticated when RequireOAuth=true, because the broker's
	// discovery/health probe is not itself a forwarded client request. Empty
	// when RequireOAuth=false (kubeconfig mode), where the broker's
	// unauthenticated discovery connection is accepted as-is.
	//
	// Must carry the OAuthAudience claim kube-mcp-server's resource-server
	// validation expects, and must outlive the E2E run (the token is static
	// for the lifetime of the cluster -- see accessTokenLifespan in
	// keycloak-realm-demo.json).
	BrokerCredentialToken string

	// RemoteBridge, when non-nil, makes the "prod-east" registration target
	// a genuinely separate Kind cluster's kube-mcp-server via a
	// Service+Endpoints bridge (DD-TEST-013, Spike S19) instead of the
	// local loopback kube-mcp-server every other registration uses. Nil
	// (the default, zero value) preserves the original loopback-only
	// behavior for every existing caller -- only the FMC E2E lanes
	// (fleetmetadatacache_e2e.go) set this field.
	RemoteBridge *RemoteClusterBridgeConfig

	// HubClusterID names the additional hub-local registration. Fleet full-pipeline
	// E2E and the fleet demo set this to "hub" so hub targets also route through
	// the MCP Gateway; empty preserves loopback-only FMC test topologies.
	HubClusterID string

	// AllRegistrationsRemote, when true (requires RemoteBridge to be
	// non-nil), makes the three spoke aliases (remote-cluster, prod-east,
	// prod-west) target the remote bridge. When HubClusterID is also set, a
	// separate hub registration uses the local kube-mcp-server. This lets the
	// fleet suite prove both Gateway-routed hub access and genuine spoke access.
	// FMC's E2E lanes leave this false, keeping their narrower DD-TEST-013 scope.
	AllRegistrationsRemote bool
}

// RemoteClusterBridgeConfig describes the bridge Service that makes a
// second, independent Kind cluster's kube-mcp-server reachable from the
// primary cluster's MCP Gateway, backing the "prod-east" registration with
// a genuinely separate Kubernetes control plane (DD-TEST-013). Built by
// SetupRemoteClusterForFMC.
type RemoteClusterBridgeConfig struct {
	// BridgeServiceName is the Service name to create in the PRIMARY
	// cluster (e.g. "kube-mcp-server-remote"), used as the "prod-east"
	// backend hostname in place of the local kube-mcp-server Service.
	BridgeServiceName string
	// BridgeServicePort is the port in-cluster Gateway clients dial --
	// must match the remote kube-mcp-server's container port (8080).
	BridgeServicePort int
	// RemoteNodeIP is the remote cluster's control-plane node's IP on the
	// shared podman "kind" bridge network (see KindNodeBridgeIP).
	RemoteNodeIP string
	// RemoteNodePort is the NodePort exposing kube-mcp-server on the
	// remote cluster.
	RemoteNodePort int
}

// FMCOAuth2Config configures how FMC authenticates to the Kuadrant MCP
// Gateway via OAuth2 client_credentials (see fleetmetadatacache-config
// ConfigMap in DeployFleetCoreInfra's Phase 4).
type FMCOAuth2Config struct {
	TokenURL     string
	ClientID     string
	ClientSecret string
	// Scopes, if non-empty, renders an explicit oauth2.scopes YAML list.
	// Leave empty to rely on pkg/fleet/fmc/config's built-in default
	// ["openid", "groups"] (DEX-compatible: DEX's "groups" scope carries the
	// mcp-read/mcp-write role claims Kuadrant's AuthPolicy checks). Keycloak's
	// kubernaut-fleet-read client has no "openid"/"groups" scope assigned, so
	// requesting them fails with "invalid_scope" -- the FMC E2E lane must
	// instead request ["kube-mcp-server-audience"], the scope that carries
	// the audience-mapper gating the RFC 8693 exchange (Spike S17/S18).
	Scopes []string
}

// tomlString renders a TOML config for kube-mcp-server per the configured
// auth mode. See KubeMCPServerAuthConfig for field semantics.
func (c KubeMCPServerAuthConfig) tomlString() string {
	var b strings.Builder
	_, _ = fmt.Fprintln(&b, `port = "8080"`)
	_, _ = fmt.Fprintln(&b, `cluster_provider_strategy = "in-cluster"`)
	_, _ = fmt.Fprintln(&b, `toolsets = ["core"]`)
	_, _ = fmt.Fprintln(&b, "stateless = true")
	_, _ = fmt.Fprintln(&b, `list_output = "yaml"`)
	_, _ = fmt.Fprintln(&b, "log_level = 6")

	if c.Mode != KubeMCPServerAuthModePassthrough {
		// Issue #54 RCA (see historical comment at the kube-mcp-server-config
		// ConfigMap call site): cluster_auth_mode=kubeconfig makes
		// kube-mcp-server always use its own ServiceAccount and ignore any
		// caller-forwarded Authorization header, matching ADR-068 Decision #9.
		_, _ = fmt.Fprintln(&b, `cluster_auth_mode = "kubeconfig"`)
		return b.String()
	}

	_, _ = fmt.Fprintf(&b, "require_oauth = %t\n", c.RequireOAuth)
	_, _ = fmt.Fprintf(&b, "authorization_url = %q\n", c.AuthorizationURL)
	_, _ = fmt.Fprintf(&b, "oauth_audience = %q\n", c.OAuthAudience)
	_, _ = fmt.Fprintf(&b, "cluster_auth_mode = %q\n", KubeMCPServerAuthModePassthrough)
	_, _ = fmt.Fprintf(&b, "certificate_authority = %q\n", c.CAFilePath)
	_, _ = fmt.Fprintln(&b, "[token_exchange]")
	_, _ = fmt.Fprintln(&b, "strategy = \"rfc8693\"")
	_, _ = fmt.Fprintf(&b, "audience = %q\n", c.StsAudience)
	if len(c.StsScopes) > 0 {
		quoted := make([]string, len(c.StsScopes))
		for i, s := range c.StsScopes {
			quoted[i] = fmt.Sprintf("%q", s)
		}
		_, _ = fmt.Fprintf(&b, "scopes = [%s]\n", strings.Join(quoted, ", "))
	}
	_, _ = fmt.Fprintln(&b, "[token_exchange.client_auth]")
	_, _ = fmt.Fprintln(&b, "method = \"client_secret_basic\"")
	_, _ = fmt.Fprintf(&b, "client_id = %q\n", c.StsClientID)
	_, _ = fmt.Fprintf(&b, "client_secret = %q\n", c.StsClientSecret)
	return b.String()
}

// SetupFleetE2EInfrastructure deploys the complete fleet E2E stack:
// all fullpipeline services + Kuadrant MCP Gateway + FMC + Valkey.
//
// It composes on the fullpipeline setup (which already deploys GW, SP, RO, WE,
// AA, EM, KA, AF, DS, DEX, Prometheus, AlertManager, etc.) and adds the fleet-
// specific infrastructure on top. The Kind cluster config must include the fleet
// NodePort mapping (31976 for EAIGW MCP) -- already present in
// kind-fullpipeline-config.yaml.
//
// Unlike the FMC E2E lanes' loopback pattern, this suite backs every spoke
// registration (including "remote-cluster") with a genuinely separate second
// Kind cluster (AllRegistrationsRemote, DD-TEST-013), and separately registers
// the hub as "hub" so fleet-mode hub targets also route through the Gateway.
//
// Total additional memory over fullpipeline: ~404 MB
// (Istio ~250 MB + Kuadrant ~60 MB + two kube-mcp-server deployments ~32 MB + Valkey ~30 MB + FMC ~32 MB).
//
// Authority: Issue #54, ADR-068
// keycloakHostPortDemo is the Kind extraPortMappings host port for Keycloak
// in the shared demo/fleet Kind config, mirroring keycloakHostPortFMC.
const keycloakHostPortDemo = 30557

// SetupFleetE2EInfrastructure returns remoteKubeconfigPath, the second Kind
// cluster's kubeconfig (DD-TEST-013) backing remote-cluster/prod-east/
// prod-west (AllRegistrationsRemote) -- callers (suite_test.go) must
// populate a remote K8s client from it and tear that cluster down alongside
// the primary one.
//
// DD-TEST-015 ("deploy correctly the first time"): fleet infrastructure
// (Keycloak, the Kuadrant MCP Gateway, kube-mcp-server, the remote Kind
// cluster) is provisioned by a FleetProvisioner callback that
// SetupFullPipelineInfrastructure invokes AFTER the target namespace exists
// but BEFORE `helm install` renders global.fleet.enabled=true -- so every
// fleet-aware service (GW, RO, SP, AF, EM, WE, FMC) boots for the first
// time against a live, authenticated MCP Gateway, and the chart's OWN fleet
// templates (RBAC, ConfigMap fleet blocks, oauth2-credentials/
// inter-service-ca volume mounts) are the ones actually exercised end to
// end. This replaces the old design, which deployed every service with
// fleet disabled, then kubectl-patched fleet config into already-running
// Deployments (forcing 1-3 extra restarts per service and never exercising
// the chart's own fleet-enabled render path at all).
func SetupFleetE2EInfrastructure(ctx context.Context, clusterName, kubeconfigPath string, writer io.Writer) (builtImages map[string]string, seededUUIDs map[string]string, afRemediateNS map[string]string, remoteKubeconfigPath string, err error) {
	_, _ = fmt.Fprintln(writer, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	_, _ = fmt.Fprintln(writer, "🚀 Fleet E2E Infrastructure (Issue #54)")
	_, _ = fmt.Fprintln(writer, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	_, _ = fmt.Fprintln(writer, "  Base: Full Pipeline (all services), fleet-enabled from the FIRST helm install (DD-TEST-015)")
	_, _ = fmt.Fprintln(writer, "  Fleet: Envoy AI Gateway (EAIGW) + chart-managed FMC + Valkey, hub + remote Gateway registrations")
	_, _ = fmt.Fprintln(writer, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")

	cleanStaleTarFiles(writer)

	// provisioner deploys Keycloak (IdP), the Kuadrant MCP Gateway +
	// kube-mcp-server, and a genuinely separate remote Kind cluster
	// (DD-TEST-013) -- SetupFullPipelineInfrastructure invokes this once the
	// namespace exists but before its own `helm install`. See
	// FleetProvisioner's doc comment for why this must be a callback.
	//
	// The actual provisioning logic lives in provisionFleetCoreInfra, shared
	// with SetupFleetCoreInfrastructure (infra-only, no helm install --
	// `make setup-e2e-fleet-infra`) so the two entry points never duplicate
	// this ~200-line sequence. This adapter closure only exists to satisfy
	// FleetProvisioner's signature (no room for a remoteKubeconfigPath
	// return) by writing it into the outer named return instead.
	provisioner := func(ctx context.Context, kubeconfigPath, namespace string, writer io.Writer) (*FleetDeployOptions, error) {
		// keycloakNamespace=namespace: unchanged behavior for this Ginkgo-
		// suite path (see provisionFleetCoreInfra's doc comment).
		// gatewayType=GatewayEAIGW: kubernaut#2309 found Kuadrant's static
		// broker credential (used for its self-initiated tool-discovery
		// connection to kube-mcp-server) to be a structural SPOF -- no
		// hot-reload, manual rotation only -- so this suite (the primary
		// fleet journey coverage) moved to EAIGW, which forwards the
		// caller's own token instead of relying on a cached credential.
		// Kuadrant itself stays covered by its own standalone FMC E2E lane
		// (test/e2e/fleetmetadatacache, non-eaigw variant).
		// SpokeWorkers=0 (zero value, left unset): this Ginkgo-suite journey
		// has no demo scenario needing a worker node distinct from the
		// control plane (Issue #2333's -spoke-workers flag is exposed via
		// the CLI entry point, SetupFleetCoreInfrastructureWithGateway,
		// below -- not this path).
		fleetOpts, rkp, err := provisionFleetCoreInfra(ctx, FleetCoreInfraOptions{
			ClusterName:              clusterName,
			KubeconfigPath:           kubeconfigPath,
			Namespace:                namespace,
			MCPGatewayNamespace:      DefaultMCPGatewayNamespace,
			KeycloakNamespace:        namespace,
			GatewayType:              registry.GatewayEAIGW,
			HubClusterID:             "hub",
			RemoteMCPServerNamespace: DefaultRemoteMCPServerNamespace,
		}, writer)
		remoteKubeconfigPath = rkp
		return fleetOpts, err
	}

	builtImages, seededUUIDs, afRemediateNS, err = SetupFullPipelineInfrastructure(ctx, clusterName, kubeconfigPath, provisioner, writer)
	if err != nil {
		return builtImages, seededUUIDs, afRemediateNS, remoteKubeconfigPath, fmt.Errorf("fullpipeline base setup (fleet-enabled) failed: %w", err)
	}
	addFleetWorkloadNamespaces(afRemediateNS)

	// Issue #2934: the console-remediation-reader persona's console-access
	// login gate must be bound HERE, after the operator application's
	// reconciliation rendered the kubernaut-console-access ClusterRole from
	// the CR. The fleet infra callback above (provisionFleetCoreInfra /
	// bindConsoleReadQualificationRBAC) runs BEFORE the operator exists --
	// binding an operator-rendered role there fails the SAR wait on every
	// fresh hub (PR #2940 review finding). The binding grants ONLY the
	// login gate (not the full three-role demo set) so the persona stays
	// least-privileged (AC-6); the harness-owned remediation-case reader
	// capabilities were already bound in the infra phase.
	if err := BindDemoConsoleAccessRBAC(ctx, kubeconfigPath, kubernautSystem, "console-remediation-reader", writer); err != nil {
		return builtImages, seededUUIDs, afRemediateNS, remoteKubeconfigPath, fmt.Errorf("console access (reader persona) RBAC binding failed: %w", err)
	}

	// DD-FLEET-008 (BR-FLEET-004, Issue #2326): seed one dedicated,
	// fully-isolated workflow fixture that declares
	// execution.clusterId: prod-east, fold its real catalog UUID into Mock
	// LLM's scenario overrides, and re-deploy (idempotent
	// re-render, same as the initial DeployMockLLMInNamespace call above)
	// plus a rollout restart so the running pod picks it up -- proving the
	// real CRD-catalog -> KA -> AIAnalysis -> RO chain end to end
	// (E2E-FLEET-2326-001), not just unit/integration-level plumbing.
	// The pinned operator RC admits RemediationWorkflow CRs but does not perform
	// the legacy AuthWebhook status.workflowId mutation, so use the same direct
	// CRD catalog seeder as the operator-backed FullPipeline path above.
	// Doing this here (fleet-only, after the shared fullpipeline seed list)
	// keeps the new fixture out of every other pipeline-based E2E suite.
	fleetExecClusterUUIDs, seedErr := SeedWorkflowsViaDirectCRDCreationFromKubeconfig(ctx, kubeconfigPath, kubernautSystem,
		[]WorkflowSeedSpec{{FixtureDir: "fleet-exec-cluster-override", Environment: "production"}}, writer)
	if seedErr != nil {
		return builtImages, seededUUIDs, afRemediateNS, remoteKubeconfigPath, fmt.Errorf("DD-FLEET-008 fixture seeding failed: %w", seedErr)
	}
	for k, v := range fleetExecClusterUUIDs {
		seededUUIDs[k] = v
	}
	if err := DeployMockLLMInNamespace(ctx, kubernautSystem, kubeconfigPath, builtImages["mock-llm"], seededUUIDs, afRemediateNS, writer); err != nil {
		return builtImages, seededUUIDs, afRemediateNS, remoteKubeconfigPath, fmt.Errorf("DD-FLEET-008 mock-llm re-deploy with merged UUIDs failed: %w", err)
	}
	if err := restartMockLLMDeployment(ctx, kubernautSystem, kubeconfigPath, writer); err != nil {
		return builtImages, seededUUIDs, afRemediateNS, remoteKubeconfigPath, fmt.Errorf("DD-FLEET-008 mock-llm restart failed: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "\n━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	_, _ = fmt.Fprintln(writer, "✅ Fleet E2E Infrastructure READY")
	_, _ = fmt.Fprintln(writer, "  Hub tool prefix:    hub__ (EAIGW convention)")
	_, _ = fmt.Fprintln(writer, "  Remote tool prefix: remote-cluster__ (EAIGW convention)")
	_, _ = fmt.Fprintf(writer, "  Remote kubeconfig:   %s\n", remoteKubeconfigPath)
	_, _ = fmt.Fprintln(writer, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")

	return builtImages, seededUUIDs, afRemediateNS, remoteKubeconfigPath, nil
}

// addFleetWorkloadNamespaces allocates isolated namespaces for fleet tests that
// create remediation targets. The namespaces are returned through the existing
// synchronized E2E namespace map and are created on both clusters by the suite.
func addFleetWorkloadNamespaces(namespaces map[string]string) {
	for key, prefix := range map[string]string{
		"fleet-signal-ingestion": "fleet-signal",
		"fleet-dedup":            "fleet-dedup",
		"fleet-routing":          "fleet-routing",
		"fleet-journey":          "fleet-journey",
		"fleet-input-validation": "fleet-input",
		"fleet-reconstruction":   "fleet-reconstruction",
		"fleet-cluster-scoped":   "fleet-cluster",
		"fleet-crashloop":        "fleet-crashloop",
		"fleet-oomkill":          "fleet-oomkill",
		"fleet-exec-override":    "fleet-exec",
		"fleet-ka-local":         "fleet-ka-local",
		"fleet-ka-remote":        "fleet-ka-remote",
		"fleet-ka-remote-labels": "fleet-ka-labels",
		"fleet-organic-gateway":  "fleet-organic-gw",
	} {
		namespaces[key] = fmt.Sprintf("%s-%s", prefix, uuid.New().String()[:8])
	}
	namespaces["fleet-ka-interactive"] = "fleet-ka-interactive"
	// Fixed namespace paired with prometheus_alertmanager_e2e.go's
	// AFHubClusterTriage2394/AFRemoteClusterTriageCollision2394 rules.
	namespaces["fleet-af-hub-triage"] = "fleet-af-hub-triage"
}

// SetupFleetCoreInfrastructure creates the hub+spoke Kind cluster pair and
// deploys ONLY the fleet-core infrastructure (Keycloak IdP, Kuadrant MCP
// Gateway, kube-mcp-server, the genuinely separate remote/spoke cluster,
// Traefik so Console has an Ingress controller to attach to, plus
// Prometheus+AlertManager so AF's monitoring-backed tools have something to
// query) -- it does NOT build any Kubernaut service image and does NOT
// the operator application install. This is the split-infra entry point for
// `make setup-e2e-fleet-infra`: QE/local environments that want a live
// fleet-core stack and then run `helm install` themselves, once, with their
// own LLM credentials and Rego policy files (which legitimately vary per
// setup and don't belong baked into shared test-infra Go code).
//
// It shares its provisioning logic with SetupFleetE2EInfrastructure via
// provisionFleetCoreInfra -- see that function's doc comment.
//
// The Kind cluster is left running (no teardown): tear it down manually with
// `kind delete cluster --name <clusterName>` (and the "-remote" sibling)
// when done.
// SetupFleetCoreInfrastructure is the backward-compatible entry point for
// callers that don't care which MCP Gateway implementation is used --
// defaults to registry.GatewayKuadrant (this function's long-standing
// behavior before gateway-type selection existed). Prefer
// SetupFleetCoreInfrastructureWithGateway for new callers.
func SetupFleetCoreInfrastructure(ctx context.Context, clusterName, kubeconfigPath string, writer io.Writer) (fleetOpts *FleetDeployOptions, remoteKubeconfigPath string, err error) {
	return SetupFleetCoreInfrastructureWithGateway(ctx, clusterName, "", kubeconfigPath, FleetCoreDemoOptions{GatewayType: registry.GatewayKuadrant}, writer)
}

// FleetCoreDemoOptions configures SetupFleetCoreInfrastructureWithGateway's
// optional knobs. Options-pattern struct (AGENTS.md 8-parameter limit) --
// GatewayType/SpokeWorkers/LLMCredentialsFile as three more positional
// params would push the function to 8.
type FleetCoreDemoOptions struct {
	// Autonomous controls whether the demo's Gateway is enabled. It also
	// controls whether a host-access adapter is allocated for Gateway.
	Autonomous bool
	// GatewayType selects registry.GatewayKuadrant or registry.GatewayEAIGW;
	// empty defaults to Kuadrant. See provisionFleetCoreInfra's doc comment
	// for what differs between the two.
	GatewayType registry.MCPGatewayType
	// GatewayVersions optionally overrides the Envoy Gateway and Agent Router
	// versions used by the EAIGW demo stack. Empty fields use the validated
	// v1.9.2/v1.2.0 matrix and preserve existing callers.
	GatewayVersions FleetGatewayVersionOverrides
	// MCPGatewayNamespace overrides the dedicated namespace used for the MCP
	// Gateway, hub kube-mcp-server, and Gateway registration resources. Empty
	// selects DefaultMCPGatewayNamespace.
	MCPGatewayNamespace string
	// RemoteMCPServerNamespace independently overrides the namespace used by
	// the remote cluster's kube-mcp-server. Empty selects
	// DefaultRemoteMCPServerNamespace.
	RemoteMCPServerNamespace string
	// SpokeWorkers appends this many `role: worker` nodes to the spoke
	// cluster at creation time (Issue #2333: some E2E demo scenarios taint/
	// drain/pressure-test a worker node distinct from the control plane,
	// which the spoke can't provide as a control-plane-only cluster). Zero
	// (the long-standing default) leaves the spoke control-plane-only.
	// This is the `hack/setup-demo-infra -mode=fleet -spoke-workers=N` entry point's
	// parameter.
	SpokeWorkers int
	// HubClusterID is the MCP Gateway registration identity for the local hub
	// kube-mcp-server. The demo defaults this to "hub" because git-revert-v2
	// declares execution.clusterId: hub.
	HubClusterID string
	// LLMCredentialsFile tells the setup summary whether the shared operator
	// installer will replace the mock llm-credentials-primary Secret after the
	// cluster exists. It is deliberately a file path rather than a literal
	// string: vertex_ai's credential material is a multi-KB service-account/ADC
	// JSON blob, and a file keeps the secret out of argv/shell history.
	LLMCredentialsFile string
}

// SetupFleetCoreInfrastructureWithGateway is SetupFleetCoreInfrastructure
// with explicit options beyond cluster/kubeconfig identity -- see
// FleetCoreDemoOptions's field docs for GatewayType/SpokeWorkers/
// LLMCredentialsFile.
//
// remoteClusterName names the remote/spoke Kind cluster explicitly; empty
// falls back to clusterName+"-remote" (see FleetCoreInfraOptions.
// RemoteClusterName's doc comment).
func SetupFleetCoreInfrastructureWithGateway(ctx context.Context, clusterName, remoteClusterName, kubeconfigPath string, opts FleetCoreDemoOptions, writer io.Writer) (fleetOpts *FleetDeployOptions, remoteKubeconfigPath string, err error) {
	if remoteClusterName == "" {
		remoteClusterName = clusterName + "-remote"
	}
	gatewayType := opts.GatewayType
	if gatewayType == "" {
		gatewayType = registry.GatewayKuadrant
	}
	hubClusterID := opts.HubClusterID
	if hubClusterID == "" {
		hubClusterID = fleetHubClusterID
	}

	gatewayLabel := gatewayLabelKuadrant
	if gatewayType == registry.GatewayEAIGW {
		gatewayLabel = gatewayLabelEAIGW
	}
	printFleetCoreDemoHeader(gatewayLabel, writer)

	namespace := kubernautSystem
	operatorExposure, exposureErr := OperatorExposurePlanForCluster(ctx, clusterName, namespace, "localhost", DemoExposureComponents(opts.Autonomous))
	if exposureErr != nil {
		return nil, "", fmt.Errorf("allocate operator exposure: %w", exposureErr)
	}
	mcpGatewayNamespace := opts.MCPGatewayNamespace
	if mcpGatewayNamespace == "" {
		mcpGatewayNamespace = DefaultMCPGatewayNamespace
	}
	remoteMCPNamespace := effectiveRemoteMCPServerNamespace(opts.RemoteMCPServerNamespace)

	_, _ = fmt.Fprintln(writer, "\n🏗️  Creating hub Kind cluster...")
	kindConfigPath := "test/infrastructure/kind-fullpipeline-config.yaml"
	if err := CreateKindClusterWithExtraMountsAndPortMappings(ctx, clusterName, kubeconfigPath, kindConfigPath, nil, OperatorPortMappings(operatorExposure), writer); err != nil {
		return nil, "", fmt.Errorf("hub Kind cluster creation failed: %w", err)
	}

	_, _ = fmt.Fprintf(writer, "\n📁 Creating %s namespace + Helm prerequisite Secrets...\n", namespace)
	if err := CreateTestNamespace(ctx, namespace, kubeconfigPath, writer); err != nil {
		return nil, "", fmt.Errorf("failed to create namespace: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "\n🌐 Provisioning fleet-core infrastructure (IdP + MCP Gateway + spoke cluster)...")
	// keycloakNamespace=idpNamespace ("idp"), NOT namespace: this demo-only
	// entry point deploys the IdP in its own namespace, matching production
	// (Keycloak wouldn't share a namespace with the app it authenticates
	// for). See idpNamespace's doc comment (keycloak_e2e.go) for why this
	// is scoped here only, not the shared Ginkgo-suite provisioner closure.
	fleetOpts, remoteKubeconfigPath, err = provisionFleetCoreInfra(ctx, FleetCoreInfraOptions{
		ClusterName:              clusterName,
		RemoteClusterName:        remoteClusterName,
		KubeconfigPath:           kubeconfigPath,
		Namespace:                namespace,
		MCPGatewayNamespace:      mcpGatewayNamespace,
		RemoteMCPServerNamespace: remoteMCPNamespace,
		KeycloakNamespace:        idpNamespace,
		GatewayType:              gatewayType,
		GatewayVersions:          opts.GatewayVersions,
		HubClusterID:             hubClusterID,
		SpokeWorkers:             opts.SpokeWorkers,
	}, writer)
	if err != nil {
		return nil, remoteKubeconfigPath, fmt.Errorf("fleet-core infrastructure provisioning failed: %w", err)
	}
	fleetOpts.OperatorExposure = &operatorExposure

	if err := installFleetCoreDemoMonitoring(ctx, clusterName, remoteClusterName, kubeconfigPath, remoteKubeconfigPath, namespace, writer); err != nil {
		return nil, remoteKubeconfigPath, err
	}
	printFleetCoreDemoSummary(fleetOpts, kubeconfigPath, remoteKubeconfigPath, namespace, opts, writer)
	return fleetOpts, remoteKubeconfigPath, nil
}

func printFleetCoreDemoHeader(gatewayLabel string, writer io.Writer) {
	_, _ = fmt.Fprintln(writer, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	_, _ = fmt.Fprintln(writer, "🚀 Fleet-core infrastructure only (operator application install follows)")
	_, _ = fmt.Fprintln(writer, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	_, _ = fmt.Fprintf(writer, "  Hub + spoke Kind clusters, Keycloak, %s,\n", gatewayLabel)
	_, _ = fmt.Fprintln(writer, "  kube-mcp-server, Traefik (Console Ingress). The shared demo entry point")
	_, _ = fmt.Fprintln(writer, "  installs the operator bootstrap and applies a Kubernaut CR afterward.")
	_, _ = fmt.Fprintln(writer, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
}

func prepareFleetCoreDemoMonitoring(ctx context.Context, kubeconfigPath, remoteKubeconfigPath, namespace string, writer io.Writer) error {
	// DD-PLATFORM-012: the long-lived operator demo owns a stable monitoring
	// trust root and independent cert-manager leaves in hub and spoke. Keep this
	// in the demo-only path; the shared FMC/Ginkgo setup remains one-shot.
	// Fleet-wide monitoring (Prometheus+Thanos-sidecar per cluster + hub
	// Thanos Querier + AlertManager): deliberately NOT added to
	// provisionFleetCoreInfra (shared with the "fleet"/"fullpipeline"
	// Ginkgo suites, which run a single shared Prometheus/AlertManager with
	// no Thanos federation by design -- TESTING_GUIDELINES.md -- and must
	// not change here). This entry point skips SetupFullPipelineInfrastructure
	// entirely (no Kubernaut images, no `helm install`), so without this it
	// would otherwise leave AF's monitoring-backed tools (get_alerts/
	// get_silences/severity triage) permanently "not configured" for anyone
	// using this to demo fleet remediation locally (confirmed via manual
	// fleet E2E QE run, 2026-08-29).
	//
	// Thanos, not plain Prometheus federation, matches this repo's OWN
	// documented production architecture for fleet monitoring aggregation
	// (ADR-068, DD-EM-005 v1.3, DD-INT-020 Part E -- see thanos_e2e.go's
	// file-top comment) -- confirmed 2026-08-30 before building this, since
	// the two are NOT interchangeable for a "matches production" demo goal.
	//
	// Dedicated "monitoring" namespace on BOTH clusters -- NOT namespace
	// (kubernaut-system, the Kubernaut app namespace) and NOT
	// the configured remote MCP namespace (mcp-system by default, the
	// Kuadrant/MCP namespace on the spoke).
	// Prometheus/Thanos/AlertManager are platform monitoring infrastructure
	// that predates and outlives any single application (mirrors real
	// deployments: OCP's "openshift-monitoring", a typical kube-prometheus-
	// stack's "monitoring") -- same reasoning already applied to
	// kube-mcp-server's own "mcp-system" move, just not conflating the two
	// platform concerns into one shared namespace. Confirmed via `helm
	// template`/chart source read, 2026-08-30: AF's and EM's NetworkPolicy
	// egress rules to Prometheus/AlertManager (kubernaut.np.prometheusEgress,
	// effectivenessmonitor/networkpolicy.yaml) are already CIDR/port-only
	// with no namespace restriction, so this move needs no chart changes.
	if err := CreateTestNamespace(ctx, monitoringNamespace, kubeconfigPath, writer); err != nil {
		return fmt.Errorf("failed to create hub monitoring namespace: %w", err)
	}
	if err := CreateTestNamespace(ctx, monitoringNamespace, remoteKubeconfigPath, writer); err != nil {
		return fmt.Errorf("failed to create spoke monitoring namespace: %w", err)
	}
	if err := ensureDemoMonitoringCertificateDependencies(ctx, kubeconfigPath, remoteKubeconfigPath, writer); err != nil {
		return fmt.Errorf("failed to prepare demo certificate dependencies: %w", err)
	}
	if err := EnsureDemoMonitoringTLS(ctx, kubeconfigPath, remoteKubeconfigPath, namespace, monitoringNamespace, writer); err != nil {
		return fmt.Errorf("failed to provision demo monitoring TLS lifecycle: %w", err)
	}
	// The fleet AlertManager is hub-only and lives in monitoring. OIDC setup
	// creates the shared CA in kubernaut-system; replicate it into the hub's
	// monitoring namespace before AlertManager starts. This is also required
	// for spoke Prometheus alerts, which forward to this hub AlertManager via
	// its NodePort (Issue #2405).
	if err := ReplicateInterServiceCAConfigMap(ctx, kubeconfigPath, monitoringNamespace, writer); err != nil {
		return fmt.Errorf("failed to replicate hub inter-service CA to %s: %w", monitoringNamespace, err)
	}
	return nil
}

func installFleetCoreDemoAlertManager(ctx context.Context, kubeconfigPath, namespace string, writer io.Writer) error {
	// AlertManager: single instance in the hub only (matches DD-EM-005's
	// "AlertManager... aggregates alerts fleet-wide" -- one sink, not one
	// per cluster). Both clusters' Prometheus instances point their
	// `alerting:` sink at it: the hub's via in-cluster Service DNS, the
	// spoke's via the hub's node-bridge IP:NodePort (no in-cluster route
	// from spoke to a hub Service).
	//
	// gatewayNamespace=namespace (kubernaut-system), NOT monitoringNamespace:
	// AlertManager itself lives in "monitoring" here, but Gateway's Service
	// is in "kubernaut-system" -- passing monitoringNamespace for both
	// previously produced an unresolvable
	// gateway-service.monitoring.svc.cluster.local webhook URL (demo team
	// report, 2026-09-02: AlertManager logs showed "dial tcp: lookup
	// gateway-service.monitoring.svc.cluster.local ... no such host").
	//
	// gatewayToken: a real Bearer token is required here (unlike
	// kubernautagent.go's Phase 5.7 and effectivenessmonitor_e2e.go, which
	// pass "" because their suites don't exercise the AlertManager->Gateway
	// webhook hop at all). Fleet's Gateway has BR-GATEWAY-036/037 auth
	// middleware enabled and unconditionally rejects unauthenticated
	// webhook POSTs with 401 (demo team report, 2026-09-02, round 2:
	// "missing_auth_header" on every request, confirmed in Gateway's own
	// security_event audit log) -- passing "" here left the earlier DNS fix
	// necessary but not sufficient. Reuses the same
	// CreateE2EServiceAccountWithGatewayAccess/GetServiceAccountToken pair
	// the operator-backed deployment already relies on for this exact hop
	// (fullpipeline_e2e.go), under a fleet-specific ServiceAccount name so
	// the two suites' RBAC bindings don't collide if ever run against the
	// same cluster.
	if err := CreateE2EServiceAccountWithGatewayAccess(ctx, namespace, kubeconfigPath, fleetAlertManagerGatewaySA, writer); err != nil {
		return fmt.Errorf("fleet AlertManager Gateway ServiceAccount setup failed: %w", err)
	}
	fleetGatewayToken, err := GetServiceAccountToken(ctx, namespace, fleetAlertManagerGatewaySA, kubeconfigPath)
	if err != nil {
		return fmt.Errorf("failed to mint fleet AlertManager Gateway token: %w", err)
	}
	_, _ = fmt.Fprintln(writer, "\n📊 Installing fleet-wide monitoring (Prometheus+Thanos per cluster, hub AlertManager)...")
	if err := DeployAlertManagerDemoTLS(ctx, monitoringNamespace, namespace, kubeconfigPath, fleetGatewayToken, writer); err != nil {
		return fmt.Errorf("alertmanager install failed: %w", err)
	}
	return nil
}

func installFleetCoreDemoMonitoringWorkloads(ctx context.Context, clusterName, remoteClusterName, kubeconfigPath, remoteKubeconfigPath string, writer io.Writer) error {
	// Prometheus Operator on BOTH clusters, before each cluster's Prometheus
	// resource. The fleet demo uses one operator-managed installation path for
	// hub and spoke so ServiceMonitor/Probe/PodMonitor/PrometheusRule behavior
	// is identical on both clusters and matches the production monitoring API.
	if err := InstallPrometheusOperator(ctx, kubeconfigPath, writer); err != nil {
		return fmt.Errorf("hub Prometheus Operator install failed: %w", err)
	}
	if err := InstallPrometheusOperator(ctx, remoteKubeconfigPath, writer); err != nil {
		return fmt.Errorf("spoke Prometheus Operator install failed: %w", err)
	}

	// kube-state-metrics on BOTH clusters, before each cluster's Prometheus
	// resource. Without this, AF's
	// monitoring-backed tools that depend on pod/deployment/node object-
	// state metrics (as opposed to cAdvisor's container-resource metrics)
	// come back empty -- confirmed via manual QE run on fleet-e2e-remote's
	// spoke, 2026-08-30, which is why this now covers the hub too.
	if err := DeployKubeStateMetrics(ctx, monitoringNamespace, kubeconfigPath, writer); err != nil {
		return fmt.Errorf("hub kube-state-metrics install failed: %w", err)
	}
	if err := DeployKubeStateMetrics(ctx, monitoringNamespace, remoteKubeconfigPath, writer); err != nil {
		return fmt.Errorf("spoke kube-state-metrics install failed: %w", err)
	}

	hubAlertManagerTarget := fmt.Sprintf("alertmanager-svc.%s.svc.cluster.local:9093", monitoringNamespace)
	if err := DeployManagedPrometheusTLS(ctx, monitoringNamespace, kubeconfigPath, "hub", hubAlertManagerTarget, writer); err != nil {
		return fmt.Errorf("hub managed prometheus+thanos install failed: %w", err)
	}

	spokeAlertManagerTarget, err := HubNodeBridgeIPAndPort(ctx, clusterName, AlertManagerNodePort)
	if err != nil {
		return fmt.Errorf("failed to resolve hub AlertManager bridge address for spoke: %w", err)
	}
	if err := DeployManagedPrometheusTLS(ctx, monitoringNamespace, remoteKubeconfigPath, "remote-cluster", spokeAlertManagerTarget, writer); err != nil {
		return fmt.Errorf("spoke managed prometheus+thanos install failed: %w", err)
	}

	spokeSidecarStoreAddr, err := BridgeSpokeThanosSidecar(ctx, kubeconfigPath, monitoringNamespace, remoteKubeconfigPath, monitoringNamespace, remoteClusterName, writer)
	if err != nil {
		return fmt.Errorf("spoke thanos sidecar bridge failed: %w", err)
	}
	hubSidecarStoreAddr := fmt.Sprintf("thanos-sidecar-grpc.%s.svc.cluster.local:%d", monitoringNamespace, ThanosSidecarGRPCPort)
	if err := DeployThanosQuerier(ctx, monitoringNamespace, kubeconfigPath, []string{hubSidecarStoreAddr, spokeSidecarStoreAddr}, writer); err != nil {
		return fmt.Errorf("thanos querier install failed: %w", err)
	}
	return nil
}

func installFleetCoreDemoMonitoring(ctx context.Context, clusterName, remoteClusterName, kubeconfigPath, remoteKubeconfigPath, namespace string, writer io.Writer) error {
	if err := prepareFleetCoreDemoMonitoring(ctx, kubeconfigPath, remoteKubeconfigPath, namespace, writer); err != nil {
		return err
	}
	if err := installFleetCoreDemoAlertManager(ctx, kubeconfigPath, namespace, writer); err != nil {
		return err
	}
	return installFleetCoreDemoMonitoringWorkloads(ctx, clusterName, remoteClusterName, kubeconfigPath, remoteKubeconfigPath, writer)
}

func printFleetCoreDemoSummary(fleetOpts *FleetDeployOptions, kubeconfigPath, remoteKubeconfigPath, namespace string, opts FleetCoreDemoOptions, writer io.Writer) {
	crOptions := buildDemoOperatorCROptions(DemoHelmOptions{Autonomous: opts.Autonomous}, fleetOpts)
	_, _ = fmt.Fprintln(writer, "\n━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	_, _ = fmt.Fprintln(writer, "✅ Fleet-core infrastructure READY -- Kubernaut is NOT installed")
	_, _ = fmt.Fprintln(writer, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	_, _ = fmt.Fprintf(writer, "  Kubeconfig (hub):     %s\n", kubeconfigPath)
	_, _ = fmt.Fprintf(writer, "  Kubeconfig (remote):  %s\n", remoteKubeconfigPath)
	_, _ = fmt.Fprintf(writer, "  Namespace:            %s\n", namespace)
	_, _ = fmt.Fprintln(writer, "\n  Effective operator CR settings:")
	if crOptions.Fleet != nil {
		_, _ = fmt.Fprintf(writer, "    fleet.enabled=%t\n", crOptions.Fleet.Enabled)
		if crOptions.Fleet.ScopeBackend != "" {
			_, _ = fmt.Fprintf(writer, "    fleet.scopeCheck.backend=%s\n", crOptions.Fleet.ScopeBackend)
		}
		_, _ = fmt.Fprintf(writer, "    fleet.gatewayEndpoint=%s\n", crOptions.Fleet.GatewayEndpoint)
		_, _ = fmt.Fprintf(writer, "    fleet.gatewayType=%s\n", crOptions.Fleet.GatewayType)
		_, _ = fmt.Fprintf(writer, "    fleet.gatewayNamespace=%s\n", crOptions.Fleet.GatewayNamespace)
		_, _ = fmt.Fprintf(writer, "    fleet.tokenURL=%s\n", crOptions.Fleet.TokenURL)
		_, _ = fmt.Fprintf(writer, "    fleet.readCredentialsSecret=%s\n", crOptions.Fleet.ReadCredentialsSecret)
		_, _ = fmt.Fprintf(writer, "    fleet.writeCredentialsSecret=%s\n", crOptions.Fleet.WriteCredentialsSecret)
		_, _ = fmt.Fprintf(writer, "    fleet.scopes=%v\n", crOptions.Fleet.Scopes)
	}
	_, _ = fmt.Fprintf(writer, "    monitoring.prometheus.url=%s\n", crOptions.Monitoring.PrometheusURL)
	_, _ = fmt.Fprintf(writer, "    monitoring.alertManager.url=%s\n", crOptions.Monitoring.AlertManagerURL)
	_, _ = fmt.Fprintf(writer, "    monitoring.tls.caSecretName=%s\n", crOptions.Monitoring.TLSCASecretName)
	_, _ = fmt.Fprintf(writer, "    gateway.enabled=%t\n", crOptions.GatewayEnabled)
	_, _ = fmt.Fprintf(writer, "    console.redirectURL=%s\n", crOptions.ConsoleRedirectURL)
	_, _ = fmt.Fprintln(writer, "\n  ⚠️  Adding a NEW alerting rule for this demo? Bake `cluster: hub`/`cluster: remote-cluster`")
	_, _ = fmt.Fprintln(writer, "      (matching the MCPServerRegistration identity, NOT \"spoke\") into the rule's")
	_, _ = fmt.Fprintln(writer, "      own static `labels:` block -- Thanos does NOT propagate")
	_, _ = fmt.Fprintln(writer, "      external_labels to fired alert instances (thanos-io/thanos#7327), so AF's")
	_, _ = fmt.Fprintln(writer, "      cluster_id filter will silently drop any alert missing it. See")
	_, _ = fmt.Fprintln(writer, "      the fleet monitoring manifest and scenario PrometheusRules for details.")
	if opts.LLMCredentialsFile == "" {
		_, _ = fmt.Fprintln(writer, "\n  ⚠️  llm-credentials-primary currently holds a MOCK key --")
		_, _ = fmt.Fprintln(writer, "      The shared operator demo replaces it from -llm-credentials-file.")
	}
	_, _ = fmt.Fprintf(writer, "\n  Keycloak (IdP) lives in its own %q namespace, not %s (production parity).\n", idpNamespace, namespace)
	_, _ = fmt.Fprintln(writer, "  For AF/Console browser login (reuses the same Keycloak, no DEX):")
	_, _ = fmt.Fprintln(writer, "    apifrontend.config.auth.issuerURL=https://keycloak:8443/realms/kubernaut-demo")
	_, _ = fmt.Fprintf(writer, "    apifrontend.config.auth.jwksURL=https://keycloak.%s.svc.cluster.local:8443/realms/kubernaut-demo/protocol/openid-connect/certs\n", idpNamespace)
	_, _ = fmt.Fprintln(writer, "    apifrontend.config.auth.audience=kubernaut-apifrontend (required; else AF 401s every token, issue #2352)")
	_, _ = fmt.Fprintf(writer, "    console.enabled=true, console.ingress.className=traefik, console.ingress.port=%d\n", DemoHostPort(demoConsolePort))
	_, _ = fmt.Fprintln(writer, "    console.ingress.host=kubernaut-console.local")
	_, _ = fmt.Fprintln(writer, "    Add to /etc/hosts:  127.0.0.1 keycloak kubernaut-console.local")
	_, _ = fmt.Fprintf(writer, "    Browse to: https://kubernaut-console.local:%d\n", DemoHostPort(demoConsolePort))
	_, _ = fmt.Fprintln(writer, "    Login: sre-user / password (Keycloak \"sre\" group)")
	_, _ = fmt.Fprintln(writer, "    console.oauth2Proxy: Keycloak is in a different namespace than Console's")
	_, _ = fmt.Fprintln(writer, "    oauth2-proxy, so it needs split browser/in-cluster OIDC endpoints:")
	_, _ = fmt.Fprintln(writer, "      console.oauth2Proxy.skipDiscovery=true")
	_, _ = fmt.Fprintln(writer, "      console.oauth2Proxy.loginURL=https://keycloak:8443/realms/kubernaut-demo/protocol/openid-connect/auth")
	_, _ = fmt.Fprintf(writer, "      console.oauth2Proxy.redeemURL=https://keycloak.%s.svc.cluster.local:8443/realms/kubernaut-demo/protocol/openid-connect/token\n", idpNamespace)
	_, _ = fmt.Fprintf(writer, "      console.oauth2Proxy.jwksURL=https://keycloak.%s.svc.cluster.local:8443/realms/kubernaut-demo/protocol/openid-connect/certs\n", idpNamespace)
	_, _ = fmt.Fprintln(writer, "      console.oauth2Proxy.backendLogoutURL=https://keycloak:8443/realms/kubernaut-demo/protocol/openid-connect/logout?id_token_hint={id_token}")
	_, _ = fmt.Fprintln(writer, "    The shared demo command applies the operator CR and binds Fleet AF RBAC afterward.")
	_, _ = fmt.Fprintln(writer, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
}

// FleetCoreInfraOptions configures provisionFleetCoreInfra. Introduced by
// Issue #2333 (SpokeWorkers) to keep the function signature under the
// project's 8-parameter anti-pattern threshold -- see AGENTS.md's Go
// Anti-Pattern Checklist ("Function/method with 8+ parameters" ->
// "Use Options pattern or config struct").
type FleetCoreInfraOptions struct {
	ClusterName    string
	KubeconfigPath string

	// Namespace must already exist (both callers create it via
	// CreateTestNamespace before invoking provisionFleetCoreInfra).
	Namespace string

	// MCPGatewayNamespace is the dedicated platform namespace for the local
	// kube-mcp-server and Gateway-managed registration resources. Empty falls
	// back to Namespace for legacy same-namespace callers.
	MCPGatewayNamespace string

	// RemoteMCPServerNamespace independently controls the namespace used by
	// the remote cluster's kube-mcp-server. Empty selects
	// DefaultRemoteMCPServerNamespace.
	RemoteMCPServerNamespace string

	// HubClusterID enables a separate MCP Gateway registration for the local
	// hub kube-mcp-server. Fleet E2E sets this to "hub" so hub-targeted AF
	// remediations exercise the Gateway path too.
	HubClusterID string

	// KeycloakNamespace is Namespace (kubernautSystem) for the "fleet"/
	// "fullpipeline" Ginkgo suites' provisioner closure -- unchanged
	// behavior -- and idpNamespace ("idp") for the demo-only entry point
	// (SetupFleetCoreInfrastructure). See idpNamespace's doc comment
	// (keycloak_e2e.go) for why this is scoped to the demo path only.
	KeycloakNamespace string

	// GatewayType selects registry.GatewayKuadrant or registry.GatewayEAIGW
	// (empty defaults to Kuadrant, matching DeployFleetGatewayInfra's own
	// zero-value handling) -- see KubeMCPServerAuthConfig.GatewayType's doc
	// comment for what differs between the two at the edge routing/OAuth
	// validation layer.
	GatewayType registry.MCPGatewayType
	// GatewayVersions optionally overrides the EAIGW compatibility matrix.
	// Empty fields use the validated defaults and preserve existing E2E callers.
	GatewayVersions FleetGatewayVersionOverrides

	// SpokeWorkers appends this many `role: worker` nodes to the remote/
	// spoke cluster at creation time (Issue #2333); see
	// SetupRemoteClusterForFMC's doc comment for the full rationale and the
	// recreate-required caveat.
	SpokeWorkers int

	// RemoteClusterName overrides the remote/spoke Kind cluster's name.
	// Empty (the default, and every existing Ginkgo-suite caller) falls
	// back to the long-standing ClusterName+"-remote" convention -- this
	// keeps CI's "fleet-e2e"/"fleet-e2e-remote" pair byte-for-byte
	// unchanged. The operator-backed demo/qualification entry point sets this
	// explicitly so the spoke's Kind cluster name can read as
	// "kubernaut-remote-cluster" -- matching the "remote-cluster" identity
	// every fleet MCPServerRegistration/AlertManager label already uses for
	// this same physical cluster -- instead of an arbitrary "<hub>-remote"
	// suffix.
	RemoteClusterName string
}

func shouldPreloadFleetExternalImages(imageRegistry string) bool {
	return imageRegistry != ""
}

// provisionFleetCoreInfra deploys Keycloak (IdP), the genuinely separate
// remote Kind cluster (DD-TEST-013), and the Kuadrant MCP Gateway +
// kube-mcp-server -- the full fleet-core infrastructure sequence shared by:
//
//   - SetupFleetE2EInfrastructure: invokes this via a FleetProvisioner
//     adapter closure, then proceeds to `helm install` with the returned
//     FleetDeployOptions (DD-TEST-015).
//   - SetupFleetCoreInfrastructure: invokes this directly and stops --
//     no kubernaut images, no `helm install` -- for local/QE environments
//     that need a live fleet-core stack before a manual, per-setup
//     `helm install` with real LLM credentials and Rego policies
//     (`make setup-e2e-fleet-infra`).
//
// Returns the FleetDeployOptions (MCP Gateway endpoint/type, OAuth2 token
// URL/secret/scopes) needed to render a fleet-enabled `helm install`, and
// the remote cluster's kubeconfig path. See FleetCoreInfraOptions' field
// docs for individual parameter semantics.
func provisionFleetCoreInfra(ctx context.Context, opts FleetCoreInfraOptions, writer io.Writer) (*FleetDeployOptions, string, error) {
	clusterName := opts.ClusterName
	kubeconfigPath := opts.KubeconfigPath
	namespace := opts.Namespace
	keycloakNamespace := opts.KeycloakNamespace
	mcpGatewayNamespace := effectiveMCPGatewayNamespace(namespace, opts.MCPGatewayNamespace)
	remoteMCPNamespace := effectiveRemoteMCPServerNamespace(opts.RemoteMCPServerNamespace)
	gatewayType := opts.GatewayType
	var remoteKubeconfigPath string
	// Backward-compatible default (all existing callers pre-dating this
	// parameter expect Kuadrant), mirroring DeployFleetGatewayInfra's own
	// zero-value handling.
	if gatewayType == "" {
		gatewayType = registry.GatewayKuadrant
	}
	gatewayLabel := gatewayLabelKuadrant
	// DD-TEST-001-allocated NodePorts: 31975 (Kuadrant) / 31976 (EAIGW).
	mcpGatewayNodePort := 31975
	// The full-pipeline fleet suite keeps every registration remote. The demo
	// additionally registers the hub-local server under its catalog identity.
	remoteToolPrefix := "remote_cluster_"
	hubToolPrefix := ""
	if gatewayType == registry.GatewayEAIGW {
		gatewayLabel = gatewayLabelEAIGW
		mcpGatewayNodePort = eaigwGatewayNodePort
		remoteToolPrefix = "remote-cluster__"
	}
	if opts.HubClusterID != "" {
		_, hubToolPrefix = fleetHubRegistrationIdentity(KubeMCPServerAuthConfig{
			GatewayType:  gatewayType,
			HubClusterID: opts.HubClusterID,
		})
	}
	// Demo callers share the persistent Keycloak and certificate lifecycle
	// with the local demo. Ginkgo callers retain their lightweight path.
	isDemo := keycloakNamespace == idpNamespace
	if err := prepareFleetIdentity(ctx, kubeconfigPath, namespace, keycloakNamespace, isDemo, writer); err != nil {
		return nil, "", err
	}

	oidcCfg := keycloakK8sAPIOIDCPatchConfig()
	if oidcErr := patchAPIServerForOIDCConfig(ctx, clusterName, kubeconfigPath, oidcCfg, keycloakNamespace, writer); oidcErr != nil {
		return nil, "", fmt.Errorf("API server OIDC patching failed: %w", oidcErr)
	}
	if keycloakAliasManifest := buildKeycloakServiceAliasManifest(namespace, keycloakNamespace); keycloakAliasManifest != "" {
		if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, keycloakAliasManifest); err != nil {
			return nil, "", fmt.Errorf("keycloak service alias creation failed: %w", err)
		}
	}

	sharedAuthConfig := KubeMCPServerAuthConfig{
		Mode:                KubeMCPServerAuthModePassthrough,
		GatewayType:         gatewayType,
		MCPGatewayNamespace: mcpGatewayNamespace,
		RequireOAuth:        true,
		AuthorizationURL:    oidcCfg.IssuerURL,
		KeycloakNamespace:   keycloakNamespace,
		OAuthAudience:       "kube-mcp-server",
		StsClientID:         "kube-mcp-server",
		StsClientSecret:     "e2e-kube-mcp-server-secret",
		StsAudience:         "k8s-api",
		StsScopes:           []string{"k8s-api-audience"},
		CAFilePath:          "/etc/tls-ca/ca.crt",
	}
	var remoteBridge *RemoteClusterBridgeConfig
	remotePath, remoteBridgeValue, remoteErr := provisionFleetRemoteCluster(ctx, opts, namespace, remoteMCPNamespace, sharedAuthConfig, writer)
	if remoteErr != nil {
		return nil, "", remoteErr
	}
	remoteKubeconfigPath = remotePath
	remoteBridge = remoteBridgeValue

	state := fleetGatewayPhaseState{ClusterName: clusterName, KubeconfigPath: kubeconfigPath, Namespace: namespace, KeycloakNamespace: keycloakNamespace, MCPGatewayNamespace: mcpGatewayNamespace, GatewayType: gatewayType, GatewayLabel: gatewayLabel, MCPGatewayNodePort: mcpGatewayNodePort, RemoteToolPrefix: remoteToolPrefix, HubToolPrefix: hubToolPrefix, RemoteKubeconfigPath: remoteKubeconfigPath, RemoteBridge: remoteBridge, SharedAuthConfig: sharedAuthConfig, HubClusterID: opts.HubClusterID, GatewayVersions: opts.GatewayVersions}
	fleetOptions, phaseErr := deployFleetGatewayPhase(ctx, state, writer)
	if phaseErr != nil {
		return nil, "", phaseErr
	}
	return fleetOptions, remoteKubeconfigPath, nil

}

type fleetGatewayPhaseState struct {
	ClusterName, KubeconfigPath, Namespace, KeycloakNamespace, MCPGatewayNamespace string
	GatewayType                                                                    registry.MCPGatewayType
	GatewayLabel                                                                   string
	MCPGatewayNodePort                                                             int
	RemoteToolPrefix, HubToolPrefix                                                string
	RemoteKubeconfigPath                                                           string
	RemoteBridge                                                                   *RemoteClusterBridgeConfig
	SharedAuthConfig                                                               KubeMCPServerAuthConfig
	HubClusterID                                                                   string
	GatewayVersions                                                                FleetGatewayVersionOverrides
}

// bindConsoleReadQualificationRBAC applies the harness-owned Console read
// qualification grants until the operator-rendered console-reader bundle
// carries them: the cluster reader (#2750), the remediation-case reader
// with its least-privilege positive-journey persona and the
// investigative-only denied-journey persona (#2757), and the
// execution-history reader (#2766). Extracted from
// deployFleetGatewayPhase during the #2766 round to keep the phase's
// complexity budget.
func bindConsoleReadQualificationRBAC(ctx context.Context, kubeconfigPath string, writer io.Writer) error {
	if err := BindConsoleClusterReaderRBAC(ctx, kubeconfigPath, "sre", writer); err != nil {
		return fmt.Errorf("console cluster reader RBAC binding failed: %w", err)
	}
	if err := BindConsoleRemediationCaseReaderRBAC(ctx, kubeconfigPath, "sre", writer); err != nil {
		return fmt.Errorf("console remediation case reader RBAC binding failed: %w", err)
	}
	// #2757 positive journey: the console-remediation-reader persona
	// (keycloak-realm-demo.json's reader-user) holds only the
	// console-access login gate (#2934, bound post-reconciliation in
	// SetupFleetE2EInfrastructure -- see its comment) plus the
	// remediation-case reader grant — no agent tools, no other console
	// read — so the E2E positive journey proves least-privilege console
	// access rather than riding the sre persona's broader grants.
	// The reader capabilities are harness-owned (this function renders
	// their ClusterRole itself), so they bind safely here in the
	// pre-operator infra phase.
	if err := BindConsoleRemediationCaseReaderRBAC(ctx, kubeconfigPath, "console-remediation-reader", writer); err != nil {
		return fmt.Errorf("console remediation case reader (least-privilege persona) RBAC binding failed: %w", err)
	}
	// #2757 denied journeys: the remediation-approver persona
	// (keycloak-realm-demo.json's approver-user) gets investigative agent
	// tools but no console-read capability, proving an investigative-only
	// identity cannot list or read remediation cases (AC-6).
	if err := BindConsoleInvestigativeOnlyRBAC(ctx, kubeconfigPath, "remediation-approver", writer); err != nil {
		return fmt.Errorf("investigative-only RBAC binding failed: %w", err)
	}
	if err := BindConsoleExecutionReaderRBAC(ctx, kubeconfigPath, "sre", writer); err != nil {
		return fmt.Errorf("console execution reader RBAC binding failed: %w", err)
	}
	return nil
}

func deployFleetGatewayPhase(ctx context.Context, state fleetGatewayPhaseState, writer io.Writer) (*FleetDeployOptions, error) {
	clusterName := state.ClusterName
	kubeconfigPath := state.KubeconfigPath
	namespace := state.Namespace
	keycloakNamespace := state.KeycloakNamespace
	mcpGatewayNamespace := state.MCPGatewayNamespace
	gatewayType := state.GatewayType
	gatewayLabel := state.GatewayLabel
	mcpGatewayNodePort := state.MCPGatewayNodePort
	remoteToolPrefix := state.RemoteToolPrefix
	hubToolPrefix := state.HubToolPrefix
	remoteKubeconfigPath := state.RemoteKubeconfigPath
	remoteBridge := state.RemoteBridge
	sharedAuthConfig := state.SharedAuthConfig
	_, _ = fmt.Fprintf(writer, "🌐 FLEET PHASE: Deploying %s infrastructure...\n", gatewayLabel)
	_, _ = fmt.Fprintln(writer, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")

	_, _ = fmt.Fprintln(writer, "  📦 Pre-loading fleet external images...")
	// EAIGW's controller/CRDs are installed separately (deployEnvoyAIGatewayInfra
	// applies its own upstream manifests, not preloaded images here) and
	// Kuadrant's controller/broker images are owned upstream (see
	// fleetGatewayPreloadImages) -- kube-mcp-server is the only image this
	// harness can preload and then actually reference. Keep the archive path
	// for CI, where it avoids registry rate limits; local Podman Kind imports
	// can leave containerd with an unusable temporary image alias.
	preloadedKubeMCPImage := preloadFleetGatewayImages(ctx, clusterName, writer)
	kubeMCPAuthConfig := sharedAuthConfig
	kubeMCPAuthConfig.ImageReference = preloadedKubeMCPImage
	kubeMCPAuthConfig.RemoteBridge = remoteBridge
	kubeMCPAuthConfig.HubClusterID = state.HubClusterID
	// Full Fleet E2E keeps every spoke registration backed by the genuinely
	// remote cluster. Hub-only AF setup uses DeployFleetCoreInfra directly.
	kubeMCPAuthConfig.AllRegistrationsRemote = true

	// FMC's own client_credentials grant (and every other fleet-aware
	// service's, via the FleetDeployOptions returned below) goes to
	// Keycloak instead of Dex.
	const (
		fleetClientID     = "kubernaut-fleet-read"
		fleetClientSecret = "e2e-fleet-secret"
	)
	fleetScopes := []string{"kube-mcp-server-audience"}

	if brokerCredToken, err := fleetBrokerCredential(ctx, gatewayType, kubeconfigPath, fleetClientID, fleetClientSecret, fleetScopes); err != nil {
		return nil, err
	} else if brokerCredToken != "" {
		kubeMCPAuthConfig.BrokerCredentialToken = brokerCredToken
	}

	mcpGatewayEndpoint, gwErr := deployFleetGatewayInfraWithVersions(ctx, namespace, kubeconfigPath, kubeMCPAuthConfig, state.GatewayVersions, writer)
	if gwErr != nil {
		return nil, fmt.Errorf("fleet gateway infra deployment failed: %w", gwErr)
	}

	_, _ = fmt.Fprintln(writer, "\n  🔑 Creating RBAC for the exchanged Keycloak identity...")
	if err := applyExchangedIdentityRBAC(ctx, kubeconfigPath, writer); err != nil {
		return nil, fmt.Errorf("fleet exchanged-identity RBAC creation failed: %w", err)
	}
	// #2750 (DD-AF-020): the Console cluster-read capabilities are not yet
	// carried by the operator-rendered console-reader bundle, so the fleet
	// lane applies its own harness-owned qualification grant (same model as
	// the persona roles, #2702). Without it every fleet-lane E2E of the
	// Console cluster read would fail closed forbidden.
	if err := bindConsoleReadQualificationRBAC(ctx, kubeconfigPath, writer); err != nil {
		return nil, err
	}
	if err := applyFleetHubWriteRBAC(ctx, kubeconfigPath, state.HubClusterID, writer); err != nil {
		return nil, err
	}

	// ── Gateway convergence gate (Issue #1737 regression) ────────────────
	// Must run BEFORE `helm install` (below): deploying the Kuadrant MCP
	// Gateway only proves the *pod* is Ready and an unauthenticated
	// `initialize` succeeds; Kuadrant's AuthPolicy/Envoy ext_authz config
	// converges asynchronously on its own tail, per WaitForFleetReady's
	// doc comment (same race as the Issue #54 FMC RCA: a bare
	// `initialize` can succeed while authenticated calls still fail until
	// Envoy's xDS config catches up). AF and EM both start a
	// registry.ClusterRegistry against this same gateway on process
	// startup (buildFleetReaderDeps -> mcpclient.NewResilient +
	// ClusterRegistry.Start's blocking cache.WaitForCacheSync) -- letting
	// them boot before the gateway has *provably* converged races their
	// startup against Envoy's convergence, with their liveness probe as
	// the tiebreaker (confirmed via live crash-loop debugging: List() on
	// MCPServerRegistration hung/failed for 10+ minutes, self-resolving
	// once Envoy caught up -- not an RBAC or networking gap).
	// DD-TEST-015 moves this check before the chart's `helm install`
	// entirely, instead of merely before a later kubectl-patch step.
	keycloakFleetReadTokenFunc := func() (string, error) {
		return GetKeycloakClientCredentialsToken(ctx, KeycloakFleetTokenConfig{
			TokenEndpoint:  fmt.Sprintf("https://localhost:%d/realms/kubernaut-demo/protocol/openid-connect/token", DemoHostPort(keycloakHostPortDemo)),
			ClientID:       fleetClientID,
			ClientSecret:   fleetClientSecret,
			Scopes:         fleetScopes,
			KubeconfigPath: kubeconfigPath,
		})
	}
	mcpGatewayHostPort := fleetGatewayHostPort(mcpGatewayNodePort)
	if readyErr := WaitForFleetReady(ctx, keycloakFleetReadTokenFunc, mcpGatewayHostPort, remoteToolPrefix, kubeconfigPath, writer); readyErr != nil {
		return nil, fmt.Errorf("fleet readiness check failed: %w", readyErr)
	}
	if hubToolPrefix != "" {
		_, _ = fmt.Fprintf(writer, "  ⏳ Verifying authenticated hub tools/call (%s)...\n", hubToolPrefix)
		hubGatewayURL := fmt.Sprintf("https://localhost:%d/mcp", mcpGatewayHostPort)
		if err := waitForAuthenticatedMCPGateway(ctx, keycloakFleetReadTokenFunc, hubGatewayURL, hubToolPrefix, kubeconfigPath, writer); err != nil {
			return nil, fmt.Errorf("hub MCP Gateway readiness check failed: %w", err)
		}
	}

	// ── Shared OAuth2 credentials Secret for every fleet-aware service ───
	// Must exist BEFORE `helm install` (DD-TEST-015): the chart's own
	// fleet templates mount this Secret as a volume whenever
	// global.fleet.oauth2.enabled=true (see apifrontend.yaml et al.'s
	// oauth2-credentials volume) -- if it doesn't exist yet, the
	// resulting Pod gets stuck in ContainerCreating (missing volume
	// source).
	_, _ = fmt.Fprintln(writer, "\n🔑 Creating shared fleet OAuth2 credentials Secret...")
	if err := deployFleetOAuth2Secret(ctx, namespace, kubeconfigPath, writer, true); err != nil {
		return nil, err
	}
	_, _ = fmt.Fprintln(writer, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	_, _ = fmt.Fprintln(writer, "✅ Fleet infrastructure ready")
	_, _ = fmt.Fprintf(writer, "  MCP Gateway:        https://localhost:%d/mcp (%s)\n", mcpGatewayHostPort, gatewayLabel)
	if state.HubClusterID != "" {
		_, _ = fmt.Fprintf(writer, "  Hub cluster ID:     %s (%s)\n", state.HubClusterID, hubToolPrefix)
	}
	_, _ = fmt.Fprintln(writer, "  Remote cluster ID:  remote-cluster (genuinely remote, DD-TEST-013)")
	_, _ = fmt.Fprintf(writer, "  Remote kubeconfig:  %s\n", remoteKubeconfigPath)
	_, _ = fmt.Fprintln(writer, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")

	return &FleetDeployOptions{
		MCPGatewayEndpoint:        mcpGatewayEndpoint,
		MCPGatewayType:            string(gatewayType),
		MCPGatewayNamespace:       mcpGatewayNamespace,
		OAuth2TokenURL:            keycloakFleetTokenURLFor(keycloakNamespace, namespace),
		OAuth2CredentialsSecret:   fleetOAuth2SecretName,
		OAuth2Scopes:              fleetScopes,
		WEOAuth2CredentialsSecret: fleetOAuth2WriteSecretName,
		SignalProcessingNamespace: mcpGatewayNamespace,
		// Issue #2298: MCPServerRegistrations are created in the effective MCP
		// Gateway namespace
		// by deployKuadrantRegistrations above (via DeployFleetGatewayInfra
		// -> deployKubeMCPServerAndRegister), so FMC's own watch must be
		// scoped there too -- there's no safe default to fall back to.
		FleetMetadataCacheNamespace: mcpGatewayNamespace,
	}, nil
}

func applyFleetHubWriteRBAC(ctx context.Context, kubeconfigPath, hubClusterID string, writer io.Writer) error {
	if hubClusterID == "" {
		return nil
	}
	_, _ = fmt.Fprintln(writer, "  🔐 Granting hub workflow Job write access to the exchanged identity...")
	if err := applyExchangedIdentityWriteRBAC(ctx, kubeconfigPath, "kubernaut-fleet-write", writer); err != nil {
		return fmt.Errorf("hub exchanged-identity Job write RBAC creation failed: %w", err)
	}
	return nil
}

// fleetGatewayPreloadImages returns the third-party images the fleet-core
// harness preloads into Kind before deployment.
//
// Only kube-mcp-server is listed: this harness writes that exact reference
// into the Deployment it applies, so the preloaded local tag can be
// substituted for it. Kuadrant's controller image is owned by the pinned
// upstream kustomize overlay, and the broker plus redis Deployments are
// created at runtime by that controller from its own compiled-in defaults --
// none of those references are visible to this harness. A local pin can only
// guess (v0.7.1 was preloaded while the controller deployed v0.8.0), so those
// images are left to the node's own pull instead.
func fleetGatewayPreloadImages() []string {
	return []string{KubeMCPServerImage}
}

func preloadFleetGatewayImages(ctx context.Context, clusterName string, writer io.Writer) string {
	if !shouldPreloadFleetExternalImages(os.Getenv("IMAGE_REGISTRY")) {
		_, _ = fmt.Fprintln(writer, "  ℹ️  Local mode: skipping external image archive preload; Kind will pull images on demand")
		return ""
	}

	var preloadedKubeMCPImage string
	for _, img := range fleetGatewayPreloadImages() {
		archiveRef, loadErr := PreloadExternalImageWithReference(ctx, img, clusterName, writer)
		if loadErr != nil {
			_, _ = fmt.Fprintf(writer, "  ⚠️  Image preload failed (will pull on-demand): %s: %v\n", img, loadErr)
			continue
		}
		if img == KubeMCPServerImage {
			preloadedKubeMCPImage = archiveRef
		}
	}

	return preloadedKubeMCPImage
}

func fleetBrokerCredential(ctx context.Context, gatewayType registry.MCPGatewayType, kubeconfigPath, clientID, clientSecret string, scopes []string) (string, error) {
	if gatewayType == registry.GatewayEAIGW {
		return "", nil
	}
	token, err := GetKeycloakClientCredentialsToken(ctx, KeycloakFleetTokenConfig{TokenEndpoint: fmt.Sprintf("https://localhost:%d/realms/kubernaut-demo/protocol/openid-connect/token", DemoHostPort(keycloakHostPortDemo)), ClientID: clientID, ClientSecret: clientSecret, Scopes: scopes, KubeconfigPath: kubeconfigPath})
	if err != nil {
		return "", fmt.Errorf("failed to obtain Kuadrant broker's kube-mcp-server discovery credential: %w", err)
	}
	return token, nil
}

func prepareFleetIdentity(ctx context.Context, kubeconfigPath, namespace, keycloakNamespace string, isDemo bool, writer io.Writer) error {
	if isDemo {
		if err := EnsureOperatorFleetTLS(ctx, kubeconfigPath, namespace, writer); err != nil {
			return fmt.Errorf("operator Fleet TLS preflight failed: %w", err)
		}
		return SetupOIDCInfrastructure(ctx, kubeconfigPath, writer)
	}
	if err := provisionInterServiceCA(ctx, kubeconfigPath, namespace, writer); err != nil {
		return fmt.Errorf("inter-service CA provisioning failed: %w", err)
	}
	if err := writeOperatorFleetCAPEMIfPresent(ctx, kubeconfigPath, writer); err != nil {
		return err
	}
	if err := ensureKeycloakTLSFromOperatorCA(ctx, kubeconfigPath, namespace, keycloakNamespace, writer); err != nil {
		return fmt.Errorf("keycloak-tls provisioning failed: %w", err)
	}
	_, _ = fmt.Fprintln(writer, "\n🔑 Deploying Keycloak OIDC provider (replaces Dex -- RFC 8693 token exchange, Spike S17/S20)...")
	if err := DeployKeycloakInfra(ctx, keycloakNamespace, kubeconfigPath, DemoHostPort(keycloakHostPortDemo), false, writer); err != nil {
		return fmt.Errorf("failed to deploy Keycloak: %w", err)
	}
	return nil
}

func provisionFleetRemoteCluster(ctx context.Context, opts FleetCoreInfraOptions, namespace, remoteMCPNamespace string, sharedAuthConfig KubeMCPServerAuthConfig, writer io.Writer) (string, *RemoteClusterBridgeConfig, error) {
	clusterName := opts.ClusterName
	kubeconfigPath := opts.KubeconfigPath
	spokeWorkers := opts.SpokeWorkers
	oidcCfg := keycloakK8sAPIOIDCPatchConfig()
	var remoteKubeconfigPath string
	var remoteBridge *RemoteClusterBridgeConfig
	// ── Remote cluster (DD-TEST-013, Spike S19) ──────────────────────────
	// The full Fleet E2E topology backs every spoke registration with a
	// genuinely separate Kubernetes control plane.
	_, _ = fmt.Fprintln(writer, "\n🌍 Provisioning remote cluster (ALL registrations remote, DD-TEST-013)...")
	remoteClusterName := opts.RemoteClusterName
	if remoteClusterName == "" {
		remoteClusterName = clusterName + "-remote"
	}
	remoteKubeconfigPath = filepath.Join(filepath.Dir(kubeconfigPath), remoteClusterName+"-config")
	var remoteErr error
	remoteBridge, remoteErr = SetupRemoteClusterForFMC(ctx, RemoteClusterFMCConfig{
		PrimaryClusterName:    clusterName,
		PrimaryKubeconfigPath: kubeconfigPath,
		RemoteClusterName:     remoteClusterName,
		RemoteKubeconfigPath:  remoteKubeconfigPath,
		MCPServerNamespace:    remoteMCPNamespace,
		KeycloakIssuerURL:     oidcCfg.IssuerURL,
		// The remote bridge runs inside the remote Kind network and must target
		// the primary cluster's in-cluster NodePort. Only host-side token URLs
		// use DemoHostPort; the NodePort itself is never offset.
		KeycloakNodePort: keycloakHostPortDemo,
		AuthConfig:       sharedAuthConfig,
		ExtraWorkerNodes: spokeWorkers,
	}, writer)
	if remoteErr != nil {
		return "", nil, fmt.Errorf("remote cluster provisioning failed: %w", remoteErr)
	}

	// Issue #2314: SetupRemoteClusterForFMC only creates the configured remote
	// MCP namespace (mcp-system by default) on the remote cluster --
	// kubernaut-system (namespace) never existed there. That was harmless for
	// the FMC-only lane (it never targets
	// kubernaut-system on the remote cluster), but this suite's
	// SynchronizedBeforeSuite labels kubernaut-system on BOTH kubeconfigs
	// (suite_test.go) and shared/cross_cluster_isolation.go's
	// E2E-FMC-054-015 creates a Service directly in it on the remote cluster --
	// both fail with "namespaces \"kubernaut-system\" not found" once the
	// remote cluster is genuinely separate (AllRegistrationsRemote) rather
	// than the old loopback cluster, which had it via the primary's own Helm
	// release.
	_, _ = fmt.Fprintf(writer, "\n📁 Creating %s namespace on the remote cluster (Issue #2314)...\n", namespace)
	if err := CreateTestNamespace(ctx, namespace, remoteKubeconfigPath, writer); err != nil {
		return "", nil, fmt.Errorf("failed to create %s namespace on remote cluster: %w", namespace, err)
	}
	// Issue #1542: job-backend workflows (e.g. crashloop-config-fix-v1) run
	// their Job on the REMOTE cluster when RemediationRequest.ClusterID is
	// set, via WE's mcpClientFactory routing. The "kubernaut-workflows"
	// namespace only pre-existed on the hub cluster; without it, both the
	// SA creation below and the Job itself would fail with "namespace not found".
	_, _ = fmt.Fprintf(writer, "\n📁 Creating %s namespace on the remote cluster (Issue #1542)...\n", ExecutionNamespace)
	if err := CreateTestNamespace(ctx, ExecutionNamespace, remoteKubeconfigPath, writer); err != nil {
		return "", nil, fmt.Errorf("failed to create %s namespace on remote cluster: %w", ExecutionNamespace, err)
	}

	// Without this, the Job pod's serviceAccountName: workflow-job-executor
	// reference would fail to resolve on the remote cluster (SA only
	// pre-existed on the hub).
	_, _ = fmt.Fprintln(writer, "🔐 Creating workflow-job-executor SA + RBAC on the remote cluster (Issue #1542)...")
	if err := createWorkflowJobExecutorRBAC(ctx, remoteKubeconfigPath, ExecutionNamespace, writer); err != nil {
		return "", nil, fmt.Errorf("failed to create workflow-job-executor RBAC on remote cluster: %w", err)
	}

	// Issue #1542: the WE Job executor dispatches the Job to the remote
	// cluster's API server via kube-mcp-server passthrough, authenticated as
	// the exchanged Keycloak identity (keycloak:service-account-kubernaut-fleet-read).
	// applyExchangedIdentityRBAC (below, inside SetupRemoteClusterForFMC) only
	// grants read-only "view" access -- the FMC-only lane must stay read-only,
	// so this ADDITIONAL grant is fleet-suite-only and strictly additive
	// (batch/jobs create/delete, nothing else).
	_, _ = fmt.Fprintln(writer, "🔐 Granting batch/jobs write access to the exchanged fleet identity (Issue #1542, fleet-only)...")
	writeClientID := "kubernaut-fleet-write"
	if err := applyExchangedIdentityWriteRBAC(ctx, remoteKubeconfigPath, writeClientID, writer); err != nil {
		return "", nil, fmt.Errorf("failed to grant exchanged identity write RBAC on remote cluster: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "\n━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	return remoteKubeconfigPath, remoteBridge, nil
}

// fleetOAuth2SecretName is the shared Keycloak client_credentials Secret
// mounted into every fleet-aware service (AF, EM, GW, RO, SP, WE) once the
// "fleet" suite switches kube-mcp-server to passthrough+STS. Once
// AllRegistrationsRemote collapses every registration onto a single
// kube-mcp-server instance with RequireOAuth=true, that ONE resource-server
// check gates every caller through the gateway -- not just FMC's syncer --
// so every service that reads fleet data via the MCP Gateway now needs a
// valid Bearer token to get past it. All six services share Keycloak's
// "kubernaut-fleet-read" client (the same one FMC uses): this E2E suite
// does not test per-service RBAC differentiation, and
// applyExchangedIdentityRBAC already binds that one exchanged identity to
// "view" for every caller.
const fleetOAuth2SecretName = "fleet-oauth2-creds"
const fleetOAuth2WriteSecretName = "fleet-workflowexecution-oauth2-creds"

// fleetKeycloakTokenURL is the Keycloak client_credentials token endpoint
// every fleet-aware service's fleet.oauth2.tokenURL points at (in-cluster
// hostname, matching keycloak_e2e.go's Service), for the case where
// Keycloak shares appNamespace (the "fleet"/"fullpipeline" Ginkgo suites,
// unchanged). See keycloakFleetTokenURLFor for the idpNamespace case.
const fleetKeycloakTokenURL = "https://keycloak:8443/realms/kubernaut-demo/protocol/openid-connect/token"

// keycloakFleetTokenURLFor returns the token endpoint every fleet-aware
// service dials directly (a real client_credentials grant call, not a
// string-matched issuer) to authenticate against the MCP Gateway. Those
// services all run in appNamespace, so when Keycloak lives elsewhere
// (keycloakNamespace != appNamespace, the demo-only idpNamespace case) the
// bare hostname doesn't resolve across namespaces and an FQDN is required;
// when they're equal (the shared Ginkgo-suite provisioner closure), the
// bare hostname is unchanged from before this function existed.
func keycloakFleetTokenURLFor(keycloakNamespace, appNamespace string) string {
	if keycloakNamespace == appNamespace {
		return fleetKeycloakTokenURL
	}
	return fmt.Sprintf("https://keycloak.%s.svc.cluster.local:8443/realms/kubernaut-demo/protocol/openid-connect/token", keycloakNamespace)
}

// effectiveMCPGatewayNamespace resolves the namespace used by the local MCP
// server and Gateway-managed registration resources. An explicit value is
// preferred; an empty value preserves legacy callers that intentionally ran
// the MCP stack beside the Kubernaut workloads.
func effectiveMCPGatewayNamespace(appNamespace, configuredNamespace string) string {
	if namespace := strings.TrimSpace(configuredNamespace); namespace != "" {
		return namespace
	}
	return appNamespace
}

// buildKeycloakServiceAliasManifest keeps the issuer hostname stable for
// kube-mcp-server while allowing the demo to run Keycloak in its dedicated IdP
// namespace. The TLS certificate intentionally includes the bare "keycloak"
// name, so an ExternalName alias preserves both DNS resolution and SNI.
func buildKeycloakServiceAliasManifest(appNamespace, keycloakNamespace string) string {
	if appNamespace == keycloakNamespace {
		return ""
	}
	return fmt.Sprintf(`---
apiVersion: v1
kind: Service
metadata:
  name: keycloak
  namespace: %s
  labels:
    kubernaut.ai/managed: "true"
    component: identity
spec:
  type: ExternalName
  externalName: keycloak.%s.svc.cluster.local
`, appNamespace, keycloakNamespace)
}

// deployFleetOAuth2Secret creates the shared client_credentials Secret every
// fleet-aware service mounts to authenticate its own MCP Gateway calls.
// pkg/fleet/mcpclient.ReloadableOAuth2Config (and its per-service
// equivalents in pkg/signalprocessing/config, pkg/workflowexecution/config)
// expect "client-id" and "client-secret" keys -- see the
// buildFleetReaderFactory-style call sites in cmd/*/main.go.
func deployFleetOAuth2Secret(ctx context.Context, namespace, kubeconfigPath string, writer io.Writer, separateWriteCredential bool) error {
	manifest := buildFleetOAuth2SecretManifest(namespace, fleetOAuth2SecretName, "kubernaut-fleet-read", "e2e-fleet-secret")
	if separateWriteCredential {
		manifest += "---\n" + buildFleetOAuth2SecretManifest(namespace, fleetOAuth2WriteSecretName, "kubernaut-fleet-write", "e2e-fleet-write-secret")
	}
	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, manifest); err != nil {
		return fmt.Errorf("fleet OAuth2 secret creation failed: %w", err)
	}
	_, _ = fmt.Fprintln(writer, "    ✅ Fleet OAuth2 read/write credential Secrets created")
	return nil
}

func buildFleetOAuth2SecretManifest(namespace, secretName, clientID, clientSecret string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: %s
  namespace: %s
  labels:
    component: fleet
type: Opaque
stringData:
  client-id: %q
  client-secret: %q
`, secretName, namespace, clientID, clientSecret)
}

// DeployFleetCoreInfra deploys the fleet-core infrastructure in the Kind
// cluster, independent of any Kubernaut service:
//
// Phase 1: Gateway API CRDs + Istio (control plane only, mesh disabled)
// Phase 2: Istio Gateway + NodePort + Kuadrant MCP Gateway
// Phase 3: kube-mcp-server backend + MCPServerRegistration
// Phase 4: Valkey + FMC
//
// Istio is deployed via `helm template | kubectl apply` (Helm as renderer only,
// no Helm release). All other components use `kubectl apply` with inline YAML
// or upstream Kustomize URLs.
//
// This function (Phase 4 in particular) is only used by callers that need a
// raw-manifest FMC/Valkey stack alongside the gateway -- the dedicated
// fleetmetadatacache E2E lane (SetupFMCE2EInfrastructure), which deploys
// only DataStorage + Dex + this core alongside FMC. The full "fleet" suite
// (SetupFleetE2EInfrastructure) chart-manages FMC/Valkey instead (FMC's
// enabled state is derived by the chart itself from global.fleet.enabled,
// DD-TEST-015 / DD-PLATFORM-006 Decision Area 10) and calls
// DeployFleetGatewayInfra (Phases 1-3 only) directly.
//
// authConfig controls how kube-mcp-server authenticates to the target
// Kubernetes API server -- see KubeMCPServerAuthConfig. Both the "fleet"
// suite and the FMC E2E lane pass a passthrough+STS config (Keycloak +
// RFC 8693 token exchange) to validate the real token-exchange wiring.
//
// fmcOAuth2Config controls FMC's own OAuth2 client_credentials IdP endpoint
// -- see FMCOAuth2Config. Both lanes point this at Keycloak's token
// endpoint (issue #1554 retired the "fleet" suite's earlier Dex-based
// kubeconfig-mode config).
//
// Total memory: ~1.7-2.5 GB (passthrough mode, Keycloak).
func DeployFleetCoreInfra(ctx context.Context, namespace, kubeconfigPath, fmcImage string, authConfig KubeMCPServerAuthConfig, fmcOAuth2Config FMCOAuth2Config, enableCoverage bool, writer io.Writer) error {
	_, _ = fmt.Fprintln(writer, "🚀 Deploying Fleet Core E2E Infrastructure...")

	mcpGatewayEndpoint, err := DeployFleetGatewayInfra(ctx, namespace, kubeconfigPath, authConfig, writer)
	if err != nil {
		return err
	}

	// ── Phase 4: FMC Stack (Valkey + FMC) ───────────────────────────────
	return deployValkeyAndFMC(ctx, namespace, kubeconfigPath, fmcImage, mcpGatewayEndpoint, authConfig, fmcOAuth2Config, enableCoverage, writer)
}

// DeployFleetGatewayInfra deploys Phases 1-3 of DeployFleetCoreInfra --
// Gateway API CRDs + Istio (or Envoy AI Gateway), the Kuadrant/EAIGW MCP
// Gateway itself, and the kube-mcp-server backend + registrations -- WITHOUT
// Phase 4 (Valkey + FMC). Extracted (DD-TEST-015) so callers that
// chart-manage FMC/Valkey themselves via `helm install` (FMC's enabled state
// derived from global.fleet.enabled per DD-PLATFORM-006 Decision Area 10;
// valkey.enabled defaults true -- see SetupFleetE2EInfrastructure) can
// deploy just the gateway, instead of DeployFleetCoreInfra's Phase 4
// deploying a redundant, raw-manifest FMC/Valkey stack alongside the
// chart-managed one. DeployFleetCoreInfra remains the entry point for
// callers that still need Phase 4 (the standalone FMC E2E lane, which does
// not install the Helm chart at all).
//
// Returns mcpGatewayEndpoint for wiring into whatever consumes it
// (FleetDeployOptions, FMCOAuth2Config-adjacent callers, etc.).
func DeployFleetGatewayInfra(ctx context.Context, namespace, kubeconfigPath string, authConfig KubeMCPServerAuthConfig, writer io.Writer) (string, error) {
	return deployFleetGatewayInfraWithVersions(ctx, namespace, kubeconfigPath, authConfig, FleetGatewayVersionOverrides{}, writer)
}

// deployFleetGatewayInfraWithVersions is the version-aware implementation used
// by the demo path; legacy callers continue through DeployFleetGatewayInfra.
func deployFleetGatewayInfraWithVersions(ctx context.Context, namespace, kubeconfigPath string, authConfig KubeMCPServerAuthConfig, versionOverrides FleetGatewayVersionOverrides, writer io.Writer) (string, error) {
	mcpGatewayNamespace, err := prepareMCPGatewayNamespace(ctx, namespace, kubeconfigPath, authConfig, writer)
	if err != nil {
		return "", err
	}
	authConfig.MCPGatewayNamespace = mcpGatewayNamespace

	// ── Phase 1-2: Gateway (Kuadrant or Envoy AI Gateway) ────────────────
	if authConfig.GatewayType == "" {
		authConfig.GatewayType = registry.GatewayKuadrant // backward-compatible default
	}
	versions := resolveFleetGatewayVersions(versionOverrides)
	var mcpGatewayEndpoint string
	switch authConfig.GatewayType {
	case registry.GatewayEAIGW:
		_, _ = fmt.Fprintf(writer, "\n  🌐 Phase 1-2: Deploying Envoy AI Gateway (EAIGW, %s)...\n", versions.Report())
		svcFQDN, eaigwErr := deployEnvoyAIGatewayInfra(ctx, mcpGatewayNamespace, kubeconfigPath, versions, writer)
		if eaigwErr != nil {
			return "", fmt.Errorf("envoy AI Gateway deployment failed: %w", eaigwErr)
		}
		mcpGatewayEndpoint = fmt.Sprintf("https://%s:8080/mcp", svcFQDN)
	default:
		if kuadrantErr := deployKuadrantGatewayInfra(ctx, kubeconfigPath, mcpGatewayNamespace, writer); kuadrantErr != nil {
			return "", fmt.Errorf("kuadrant gateway deployment failed: %w", kuadrantErr)
		}
		mcpGatewayEndpoint = "https://mcp-gateway-istio.gateway-system.svc:8080/mcp"
	}

	// ── Phase 3: Backend MCP Server ─────────────────────────────────────
	_, _ = fmt.Fprintln(writer, "\n  🔌 Phase 3: Deploying kube-mcp-server backend...")
	if err := deployKubeMCPServerAndRegister(ctx, namespace, kubeconfigPath, mcpGatewayEndpoint, authConfig, writer); err != nil {
		return "", err
	}
	return mcpGatewayEndpoint, nil
}

// prepareMCPGatewayNamespace creates the local MCP namespace and places the
// namespace-local prerequisites needed by kube-mcp-server there. The chart's
// application namespace remains the source of the shared CA and the home of
// Kubernaut workloads; the MCP namespace receives a replicated trust bundle
// and a Keycloak ExternalName alias when the IdP is elsewhere.
func prepareMCPGatewayNamespace(ctx context.Context, appNamespace, kubeconfigPath string, authConfig KubeMCPServerAuthConfig, writer io.Writer) (string, error) {
	mcpGatewayNamespace := effectiveMCPGatewayNamespace(appNamespace, authConfig.MCPGatewayNamespace)
	if mcpGatewayNamespace == "" {
		return "", fmt.Errorf("mcp gateway namespace is required")
	}
	if err := CreateTestNamespace(ctx, mcpGatewayNamespace, kubeconfigPath, writer); err != nil {
		return "", fmt.Errorf("failed to create mcp gateway namespace %s: %w", mcpGatewayNamespace, err)
	}
	if mcpGatewayNamespace != appNamespace {
		if err := ReplicateInterServiceCAConfigMap(ctx, kubeconfigPath, mcpGatewayNamespace, writer); err != nil {
			return "", fmt.Errorf("failed to replicate inter-service CA to mcp gateway namespace %s: %w", mcpGatewayNamespace, err)
		}
		if err := ReplicateTLSSecret(ctx, kubeconfigPath, appNamespace, mcpGatewayNamespace, mcpGatewayTLSSecretName, writer); err != nil {
			return "", fmt.Errorf("failed to replicate MCP Gateway TLS Secret to namespace %s: %w", mcpGatewayNamespace, err)
		}
	}

	keycloakNamespace := authConfig.KeycloakNamespace
	if keycloakNamespace == "" {
		keycloakNamespace = appNamespace
	}
	if aliasManifest := buildKeycloakServiceAliasManifest(mcpGatewayNamespace, keycloakNamespace); aliasManifest != "" {
		if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, aliasManifest); err != nil {
			return "", fmt.Errorf("failed to create Keycloak alias in MCP Gateway namespace %s: %w", mcpGatewayNamespace, err)
		}
	}
	return mcpGatewayNamespace, nil
}

// deployKuadrantGatewayInfra installs the Istio-based Kuadrant MCP Gateway
// stack (CRDs, controller, broker) -- the default/original gateway for the
// FMC E2E lane. See deployEnvoyAIGatewayInfra for the EAIGW alternative
// (Spike S18). The upstream overlay is pinned to mcp-system, so its rendered
// namespace is rewritten before apply when callers select another namespace.
func deployKuadrantGatewayInfra(ctx context.Context, kubeconfigPath, mcpGatewayNamespace string, writer io.Writer) error {
	if err := installKuadrantIstioControlPlane(ctx, kubeconfigPath, writer); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(writer, "    ✅ Istio control plane ready")

	// ── Phase 2: Gateway and Kuadrant ───────────────────────────────────
	_, _ = fmt.Fprintln(writer, "\n  🌐 Phase 2: Creating Gateway and deploying Kuadrant...")

	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, `
apiVersion: v1
kind: Namespace
metadata:
  name: gateway-system
`); err != nil {
		return fmt.Errorf("gateway-system namespace creation failed: %w", err)
	}
	if err := ReplicateTLSSecret(ctx, kubeconfigPath, applicationNamespace, "gateway-system", mcpGatewayTLSSecretName, writer); err != nil {
		return fmt.Errorf("MCP Gateway TLS Secret replication failed: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "    Creating Istio Gateway (HTTPS listener mcp:8080)...")
	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: mcp-gateway
  namespace: gateway-system
  annotations:
    networking.istio.io/service-type: NodePort
spec:
  gatewayClassName: istio
  listeners:
  - name: mcp
    port: 8080
    protocol: HTTPS
    tls:
      mode: Terminate
      certificateRefs:
      - kind: Secret
        name: mcp-gateway-tls
    allowedRoutes:
      namespaces:
        from: All
`); err != nil {
		return fmt.Errorf("gateway resource creation failed: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "    Waiting for Istio gateway service...")
	if err := waitForResource(ctx, kubeconfigPath, "service", "mcp-gateway-istio", "gateway-system", 60*time.Second); err != nil {
		return fmt.Errorf("istio gateway service not found: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "    Patching NodePort to 31975 (MCP) and 31500 (status)...")
	if err := runKubectl(ctx, kubeconfigPath, writer,
		"patch", "service", "mcp-gateway-istio", "-n", "gateway-system",
		"--type=json",
		`-p=[{"op":"replace","path":"/spec/ports/0/nodePort","value":31500},{"op":"replace","path":"/spec/ports/1/nodePort","value":31975}]`,
	); err != nil {
		return fmt.Errorf("nodePort patch failed: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "    Installing Kuadrant CRDs...")
	if err := runKubectl(ctx, kubeconfigPath, writer, "apply", "-k", kuadrantCRDsKustomize); err != nil {
		return fmt.Errorf("kuadrant CRDs install failed: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "    Deploying Kuadrant MCP Gateway (controller + broker + HTTPRoute)...")
	if err := applyKuadrantOverlay(ctx, kubeconfigPath, mcpGatewayNamespace, writer); err != nil {
		return fmt.Errorf("kuadrant deployment failed: %w", err)
	}

	// ReferenceGrant: MCPGatewayExtension in the MCP namespace references a Gateway
	// in gateway-system. Without this grant the controller refuses to create
	// the broker deployment (status: ReferenceGrantRequired).
	// Authority: https://docs.kuadrant.io/dev/mcp-gateway/docs/guides/isolated-gateway-deployment/
	_, _ = fmt.Fprintf(writer, "    Creating ReferenceGrant (%s → gateway-system)...\n", mcpGatewayNamespace)
	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, fmt.Sprintf(`
apiVersion: gateway.networking.k8s.io/v1beta1
kind: ReferenceGrant
metadata:
  name: allow-mcp-extension
  namespace: gateway-system
spec:
  from:
  - group: mcp.kuadrant.io
    kind: MCPGatewayExtension
    namespace: %s
  to:
  - group: gateway.networking.k8s.io
    kind: Gateway
`, mcpGatewayNamespace)); err != nil {
		return fmt.Errorf("ReferenceGrant creation failed: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "    Waiting for Kuadrant controller...")
	if err := waitForDeployment(ctx, "mcp-gateway-controller", mcpGatewayNamespace, kubeconfigPath, 120*time.Second, writer); err != nil {
		return fmt.Errorf("kuadrant controller rollout failed: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "    Waiting for Kuadrant broker (created by controller)...")
	if err := waitForDeployment(ctx, "mcp-gateway", mcpGatewayNamespace, kubeconfigPath, 120*time.Second, writer); err != nil {
		return fmt.Errorf("kuadrant broker rollout failed: %w", err)
	}
	if err := configureKuadrantBrokerGatewayTLS(ctx, kubeconfigPath, mcpGatewayNamespace, writer); err != nil {
		return fmt.Errorf("kuadrant broker TLS configuration failed: %w", err)
	}
	_, _ = fmt.Fprintln(writer, "    ✅ Kuadrant MCP Gateway ready")
	return nil
}

// kuadrantBrokerGatewayCAPatch returns the JSON patch required by Kuadrant's
// broker/router when its targeted Gateway listener uses a private CA. The
// inter-service-ca ConfigMap is already replicated into mcpGatewayNamespace by
// prepareMCPGatewayNamespace; this patch makes the controller-created broker
// trust the HTTPS Gateway hairpin documented by Kuadrant v0.8.0.
func kuadrantBrokerGatewayCAPatch() string {
	return `[{"op":"add","path":"/spec/template/spec/volumes/-","value":{"name":"gateway-ca","configMap":{"name":"inter-service-ca"}}},{"op":"add","path":"/spec/template/spec/containers/0/volumeMounts/-","value":{"name":"gateway-ca","mountPath":"/certs/gateway-ca.crt","subPath":"ca.crt","readOnly":true}},{"op":"add","path":"/spec/template/spec/containers/0/command/-","value":"--gateway-ca-cert=/certs/gateway-ca.crt"}]`
}

func configureKuadrantBrokerGatewayTLS(ctx context.Context, kubeconfigPath, mcpGatewayNamespace string, writer io.Writer) error {
	_, _ = fmt.Fprintln(writer, "    Configuring Kuadrant broker trust for the private HTTPS Gateway listener...")
	if err := runKubectl(ctx, kubeconfigPath, writer,
		"patch", "deployment", "mcp-gateway", "-n", mcpGatewayNamespace,
		"--type=json", "-p="+kuadrantBrokerGatewayCAPatch(),
	); err != nil {
		return fmt.Errorf("patch Kuadrant broker Gateway CA: %w", err)
	}
	if err := waitForDeployment(ctx, "mcp-gateway", mcpGatewayNamespace, kubeconfigPath, 120*time.Second, writer); err != nil {
		return fmt.Errorf("wait for Kuadrant broker TLS rollout: %w", err)
	}
	return nil
}

func installKuadrantIstioControlPlane(ctx context.Context, kubeconfigPath string, writer io.Writer) error {
	_, _ = fmt.Fprintln(writer, "\n  📋 Phase 1: Installing CRDs and Istio control plane...")
	if err := runKubectl(ctx, kubeconfigPath, writer, "apply", "-f", gatewayAPICRDsURL); err != nil {
		return fmt.Errorf("gateway API CRDs install failed: %w", err)
	}
	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: istio-system\n"); err != nil {
		return fmt.Errorf("istio-system namespace creation failed: %w", err)
	}
	if err := runHelmTemplateApply(ctx, kubeconfigPath, writer, "istio-base", "base", "istio-system", istioHelmInstallArgs()...); err != nil {
		return fmt.Errorf("istio base install failed: %w", err)
	}
	if err := runHelmTemplateApply(ctx, kubeconfigPath, writer, "istiod", "istiod", "istio-system", append(istioHelmInstallArgs(), "--set", "global.proxy.autoInject=disabled", "--set", "sidecarInjectorWebhook.enableNamespacesByDefault=false")...); err != nil {
		return fmt.Errorf("istio istiod install failed: %w", err)
	}
	if err := waitForDeployment(ctx, "istiod", "istio-system", kubeconfigPath, 180*time.Second, writer); err != nil {
		return fmt.Errorf("istiod rollout failed: %w", err)
	}
	return nil
}

// applyKuadrantOverlay renders the pinned upstream overlay before applying it
// so the test harness can preserve its namespace configurability. The v0.8.0
// overlay intentionally hard-codes mcp-system in its namespace transformer,
// ClusterRoleBinding subject, and namespace resource; replacing the exact
// namespace literal in rendered YAML keeps those references aligned without
// maintaining a fork of the upstream manifests.
func applyKuadrantOverlay(ctx context.Context, kubeconfigPath, mcpGatewayNamespace string, writer io.Writer) error {
	cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath, "kustomize", kuadrantOverlayKustomize)
	cmd.Stderr = writer
	rendered, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("render kuadrant overlay: %w", err)
	}
	manifest := rewriteKuadrantOverlayNamespace(string(rendered), mcpGatewayNamespace)
	return kubectlApplyManifest(ctx, kubeconfigPath, writer, manifest)
}

func rewriteKuadrantOverlayNamespace(renderedManifest, mcpGatewayNamespace string) string {
	return strings.ReplaceAll(renderedManifest, DefaultMCPGatewayNamespace, mcpGatewayNamespace)
}

func istioHelmInstallArgs() []string {
	// global.hub moves the istiod images off the retired gcr.io/istio-release
	// registry to docker.io/istio (chart 1.30.x still defaults to the dead
	// gcr.io hub; docker.io/istio carries the 1.30.2 tags).
	return []string{"--repo", istioHelmRepoURL, "--version", istioHelmVersion, "--set", "global.hub=docker.io/istio"}
}

func traefikHelmInstallArgs() []string {
	return []string{
		"--repo", traefikHelmRepoURL,
		"--set", "service.spec.type=NodePort",
		fmt.Sprintf("--set=ports.web.nodePort=%d", traefikWebNodePort),
		fmt.Sprintf("--set=ports.websecure.nodePort=%d", traefikWebsecureNodePort),
		"--set", "ingressClass.enabled=true",
		"--set", "ingressClass.isDefaultClass=true",
	}
}

// deployTraefikForKind installs Traefik as the hub cluster's Ingress
// controller, exposed via a fixed-NodePort Service matching the
// kind-fullpipeline-config.yaml host port mappings (8880/8843, deliberately
// unprivileged -- most CI runners can't bind a non-root process to 80/443).
// the operator-exposure console port (see console.yaml's
// oauth2-proxy --redirect-url) tells the chart to render the OIDC redirect
// URL with the matching ":8843" suffix instead of assuming port-less HTTPS.
//
// Manual setup-e2e-fleet-infra (Console) use only -- called from
// SetupFleetCoreInfrastructure, never from provisionFleetCoreInfra (shared
// with the "fleet"/"fullpipeline" Ginkgo suites, which don't use Console).
func deployTraefikForKind(ctx context.Context, kubeconfigPath string, writer io.Writer) error {
	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, `
apiVersion: v1
kind: Namespace
metadata:
  name: traefik-system
`); err != nil {
		return fmt.Errorf("traefik-system namespace creation failed: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "    Installing Traefik (web→NodePort "+fmt.Sprint(traefikWebNodePort)+"→host 8880, websecure→NodePort "+fmt.Sprint(traefikWebsecureNodePort)+"→host 8843)...")
	if err := runHelmTemplateApply(ctx, kubeconfigPath, writer,
		"traefik", "traefik", "traefik-system",
		traefikHelmInstallArgs()...,
	); err != nil {
		return fmt.Errorf("traefik install failed: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "    Waiting for Traefik to be ready...")
	if err := waitForDeployment(ctx, "traefik", "traefik-system", kubeconfigPath, 120*time.Second, writer); err != nil {
		return fmt.Errorf("traefik rollout failed: %w", err)
	}
	_, _ = fmt.Fprintln(writer, "    ✅ Traefik ready (ingressClassName: traefik)")
	return nil
}

// deployEnvoyAIGatewayInfra installs the Envoy AI Gateway (EAIGW) stack --
// CNCF Envoy Gateway + the AI Gateway layer on top -- as an alternative to
// Kuadrant, per Spike S18 (Phase A spike + Phase B mini-spike). Returns the
// in-cluster FQDN of Envoy Gateway's dynamically-named generated Service
// (envoy-<gw-namespace>-<gw-name>-<8-char-hash>, discovered via label
// selector -- there is no static Service name to hardcode, unlike Kuadrant's
// Istio-provisioned mcp-gateway-istio).
func deployEnvoyAIGatewayInfra(ctx context.Context, namespace, kubeconfigPath string, versions FleetGatewayVersions, writer io.Writer) (string, error) {
	const (
		egNamespace   = "envoy-gateway-system"
		aiegNamespace = "envoy-ai-gateway-system"
		gatewayName   = "mcp-gateway"
	)

	if err := installEnvoyAIGatewayCharts(ctx, kubeconfigPath, versions, writer); err != nil {
		return "", err
	}

	// Spike S18 mini-spike gap #5: neither Helm chart grants the
	// envoy-gateway ServiceAccount RBAC to watch MCPRoute, even though
	// extensionManager.resources (below) declares it as a watched extension
	// resource. Without this, the envoy-gateway controller's cache sync
	// never completes and the data-plane pod never becomes ready.
	_, _ = fmt.Fprintln(writer, "    Granting envoy-gateway RBAC for MCPRoute (Spike S18 gap #5)...")
	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, fmt.Sprintf(`
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: envoy-gateway-mcproute-reader
rules:
- apiGroups: ["aigateway.envoyproxy.io"]
  resources: ["mcproutes", "mcproutes/status"]
  verbs: ["get", "list", "watch", "patch", "update"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: envoy-gateway-mcproute-reader-binding
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: envoy-gateway-mcproute-reader
subjects:
- kind: ServiceAccount
  name: envoy-gateway
  namespace: %[1]s
`, egNamespace)); err != nil {
		return "", fmt.Errorf("envoy-gateway MCPRoute RBAC creation failed: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "    Installing Envoy Gateway with MCPRoute extension configuration...")
	egControllerChart, egControllerLocal := fleetLocalChartSource(envoyGatewayHelmChart, "KUBERNAUT_ENVOY_GATEWAY_CHART_PATH")
	_, _ = fmt.Fprintf(writer, "      Envoy Gateway controller chart source: %s (local=%t)\n", egControllerChart, egControllerLocal)
	egControllerArgs := buildEnvoyGatewayHelmArgs(versions)
	if egControllerLocal {
		egControllerArgs = fleetLocalChartArgs(egControllerArgs, egControllerChart, strings.TrimSpace(os.Getenv("KUBERNAUT_AGENT_ROUTER_VALUES_PATH")))
	}
	var egErr error
	if egControllerLocal {
		// The rendered Envoy Gateway controller release metadata exceeds the
		// Kubernetes 1 MiB Secret/ConfigMap limit in this isolated qualification
		// profile. Apply the same chart output without persisting Helm release
		// state; the resources and version remain identical.
		egErr = runHelmTemplateApplyWithKubectlArgs(ctx, kubeconfigPath, writer, "eg", egControllerChart, egNamespace,
			[]string{"--server-side", "--force-conflicts"}, egControllerArgs...)
	} else {
		egErr = runHelmUpgradeInstall(ctx, kubeconfigPath, writer, "eg", envoyGatewayHelmChart, egNamespace, egControllerArgs...)
	}
	if egErr != nil {
		return "", fmt.Errorf("envoy gateway helm install failed: %w", egErr)
	}
	if err := waitForDeployment(ctx, "envoy-gateway", egNamespace, kubeconfigPath, 180*time.Second, writer); err != nil {
		return "", fmt.Errorf("envoy-gateway controller rollout failed: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "    Creating GatewayClass + Gateway...")
	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, fmt.Sprintf(`
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: envoy-ai-gateway
spec:
  controllerName: gateway.envoyproxy.io/gatewayclass-controller
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: %[2]s
  namespace: %[1]s
spec:
  gatewayClassName: envoy-ai-gateway
  listeners:
  - name: mcp
    port: 8080
    protocol: HTTPS
    tls:
      mode: Terminate
      certificateRefs:
      - kind: Secret
        name: %[3]s
`, namespace, gatewayName, mcpGatewayTLSSecretName)); err != nil {
		return "", fmt.Errorf("GatewayClass/Gateway creation failed: %w", err)
	}

	// Spike S18 mini-spike finding: Envoy Gateway's own generated Service
	// name (envoy-<gw-namespace>-<gw-name>-<8-char-hash>) cannot be
	// predicted ahead of time -- discover it via the owning-gateway labels
	// Envoy Gateway stamps on it, always created in egNamespace regardless
	// of which namespace the Gateway itself lives in.
	_, _ = fmt.Fprintln(writer, "    Discovering generated Gateway Service...")
	svcName, err := waitForLabeledService(ctx, kubeconfigPath, egNamespace,
		fmt.Sprintf("gateway.envoyproxy.io/owning-gateway-name=%s,gateway.envoyproxy.io/owning-gateway-namespace=%s", gatewayName, namespace),
		120*time.Second)
	if err != nil {
		return "", fmt.Errorf("gateway service discovery failed: %w", err)
	}

	_, _ = fmt.Fprintf(writer, "    Patching NodePort to %d on generated service %s...\n", eaigwGatewayNodePort, svcName)
	if err := runKubectl(ctx, kubeconfigPath, writer,
		"patch", "service", svcName, "-n", egNamespace,
		"--type=json",
		fmt.Sprintf(`-p=[{"op":"replace","path":"/spec/type","value":"NodePort"},{"op":"replace","path":"/spec/ports/0/nodePort","value":%d}]`, eaigwGatewayNodePort),
	); err != nil {
		return "", fmt.Errorf("gateway service NodePort patch failed: %w", err)
	}

	svcFQDN := fmt.Sprintf("%s.%s.svc.cluster.local", svcName, egNamespace)
	_, _ = fmt.Fprintf(writer, "    ✅ Envoy AI Gateway ready (service: %s)\n", svcFQDN)

	// Envoy Gateway's generated Service name is intentionally opaque. Create a
	// stable, harness-owned alias so the operator CR can remain static while
	// the alias follows the generated proxy through upgrades/reconciliation.
	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, BuildEAIGWStableServiceManifest(namespace)); err != nil {
		return "", fmt.Errorf("stable EAIGW Service alias creation failed: %w", err)
	}
	if err := waitForServiceEndpointReady(ctx, eaigwStableServiceNamespace, kubeconfigPath, eaigwStableServiceName, 120*time.Second, writer); err != nil {
		return "", fmt.Errorf("stable EAIGW Service alias not ready: %w", err)
	}
	stableFQDN := fmt.Sprintf("%s.%s.svc.cluster.local", eaigwStableServiceName, eaigwStableServiceNamespace)
	_, _ = fmt.Fprintf(writer, "    ✅ Stable EAIGW Service alias ready: %s\n", stableFQDN)
	return stableFQDN, nil
}

// BuildEAIGWStableServiceManifest returns the static Service alias used by
// in-cluster Fleet clients. The generated proxy Service is selected by the
// stable Gateway ownership labels rather than its hashed Service name.

func installEnvoyAIGatewayCharts(ctx context.Context, kubeconfigPath string, versions FleetGatewayVersions, writer io.Writer) error {
	const (
		egNamespace   = "envoy-gateway-system"
		aiegNamespace = "envoy-ai-gateway-system"
	)
	_, _ = fmt.Fprintln(writer, "    Installing Gateway API + Envoy Gateway CRDs...")
	egChart, egLocal := fleetLocalChartSource(envoyGatewayCRDsHelmChart, "KUBERNAUT_ENVOY_GATEWAY_CRDS_CHART_PATH")
	egArgs := buildEnvoyGatewayCRDsHelmArgs(versions)
	if egLocal {
		egArgs = fleetLocalChartArgs(egArgs, egChart, "")
	}
	if err := runHelmTemplateApplyWithKubectlArgs(ctx, kubeconfigPath, writer,
		"eg-crds", func() string {
			if egLocal {
				return egChart
			}
			return envoyGatewayCRDsHelmChart
		}(), egNamespace,
		[]string{"--server-side", "--force-conflicts"},
		egArgs...,
	); err != nil {
		return fmt.Errorf("envoy gateway CRDs install failed: %w", err)
	}

	// Agent Router does NOT bundle its own CRDs (Spike S18 gap #2)
	// -- the CRDs chart must be installed explicitly first.
	_, _ = fmt.Fprintln(writer, "    Installing Envoy AI Gateway CRDs + controller...")
	aiCRDsChart, aiCRDsLocal := fleetLocalChartSource(aiGatewayCRDsHelmChart, "KUBERNAUT_AI_GATEWAY_CRDS_CHART_PATH")
	aiCRDsArgs := buildAgentRouterCRDsHelmArgs(versions)
	if aiCRDsLocal {
		aiCRDsArgs = fleetLocalChartArgs(aiCRDsArgs, aiCRDsChart, "")
	}
	if err := runHelmUpgradeInstall(ctx, kubeconfigPath, writer, "aieg-crds", func() string {
		if aiCRDsLocal {
			return aiCRDsChart
		}
		return aiGatewayCRDsHelmChart
	}(), aiegNamespace,
		aiCRDsArgs...); err != nil {
		return fmt.Errorf("ai-gateway CRDs helm install failed: %w", err)
	}
	if err := ensureFleetMCPSessionSeedSecret(ctx, aiegNamespace, kubeconfigPath, writer); err != nil {
		return err
	}
	aiChart, aiLocal := fleetLocalChartSource(aiGatewayHelmChart, "KUBERNAUT_AI_GATEWAY_CHART_PATH")
	aiArgs := buildAgentRouterHelmArgs(versions)
	if aiLocal {
		aiArgs = fleetLocalChartArgs(aiArgs, aiChart, strings.TrimSpace(os.Getenv("KUBERNAUT_AGENT_ROUTER_VALUES_PATH")))
	}
	if err := runHelmUpgradeInstall(ctx, kubeconfigPath, writer, "aieg", func() string {
		if aiLocal {
			return aiChart
		}
		return aiGatewayHelmChart
	}(), aiegNamespace,
		aiArgs...); err != nil {
		return fmt.Errorf("ai-gateway helm install failed: %w", err)
	}
	if err := waitForDeployment(ctx, "ai-gateway-controller", aiegNamespace, kubeconfigPath, 180*time.Second, writer); err != nil {
		return fmt.Errorf("ai-gateway-controller rollout failed: %w", err)
	}

	return nil
}

func BuildEAIGWStableServiceManifest(gatewayNamespace string) string {
	if gatewayNamespace == "" {
		gatewayNamespace = eaigwStableGatewayNamespace
	}
	return fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: %s
  namespace: %s
  labels:
    kubernaut.ai/e2e-owner: %s
spec:
  ports:
  - name: https
    port: 8080
    protocol: TCP
    targetPort: 8080
  selector:
    app.kubernetes.io/component: proxy
    app.kubernetes.io/managed-by: envoy-gateway
    app.kubernetes.io/name: envoy
    gateway.envoyproxy.io/owning-gateway-name: mcp-gateway
    gateway.envoyproxy.io/owning-gateway-namespace: %s
`, eaigwStableServiceName, eaigwStableServiceNamespace, operatorOwnerLabel, gatewayNamespace)
}

// fleetClusterRegistrationIdentity returns the primary registration identity
// for the selected topology. A remote-only fleet deliberately keeps its
// historical remote-cluster name; the optional hub identity is handled by
// fleetHubRegistrationIdentity.
func fleetClusterRegistrationIdentity(authConfig KubeMCPServerAuthConfig) (string, string) {
	if authConfig.AllRegistrationsRemote {
		if authConfig.GatewayType == registry.GatewayEAIGW {
			return fleetRemoteClusterID, fleetRemoteClusterID + "__"
		}
		return fleetRemoteClusterID, "remote_cluster_"
	}

	clusterID := authConfig.HubClusterID
	if clusterID == "" {
		clusterID = "loopback-cluster"
	}
	if authConfig.GatewayType == registry.GatewayEAIGW {
		return clusterID, clusterID + "__"
	}
	return clusterID, strings.ReplaceAll(clusterID, "-", "_") + "_"
}

// fleetHubRegistrationIdentity returns the optional additional hub identity.
// It is deliberately separate from fleetClusterRegistrationIdentity so the
// existing remote-cluster registration remains unchanged in demo and CI.
func fleetHubRegistrationIdentity(authConfig KubeMCPServerAuthConfig) (string, string) {
	if authConfig.HubClusterID == "" {
		return "", ""
	}
	if authConfig.GatewayType == registry.GatewayEAIGW {
		return authConfig.HubClusterID, authConfig.HubClusterID + "__"
	}
	return authConfig.HubClusterID, strings.ReplaceAll(authConfig.HubClusterID, "-", "_") + "_"
}

// isHubOnlyRegistration identifies the single-cluster Fleet topology used by
// AF E2E: the local kube-mcp-server is exposed only as its registered hub
// identity, with no implicit loopback or spoke aliases.
func isHubOnlyRegistration(authConfig KubeMCPServerAuthConfig) bool {
	return authConfig.HubClusterID != "" && !authConfig.AllRegistrationsRemote && authConfig.RemoteBridge == nil
}

// deployEnvoyAIGatewayRegistrations creates the three Backends
// (hub/remote-cluster/prod-east/prod-west in the demo,
// remote-cluster/prod-east/prod-west in the full-pipeline suite) plus the
// shared MCPRoute that aggregates them.
// EAIGW auto-prefixes each backend's tools with "{backend name}__".

func deployEnvoyAIGatewayRegistrations(ctx context.Context, namespace, kubeconfigPath, mcpGatewayEndpoint string, authConfig KubeMCPServerAuthConfig, writer io.Writer) error {
	namespace = effectiveMCPGatewayNamespace(namespace, authConfig.MCPGatewayNamespace)
	_, _ = fmt.Fprintln(writer, "    Creating Backends + MCPRoute (with OAuth SecurityPolicy)...")
	if isHubOnlyRegistration(authConfig) {
		return deployEnvoyAIGatewayHubOnlyRegistration(ctx, namespace, kubeconfigPath, mcpGatewayEndpoint, authConfig, writer)
	}

	kubeMCPHostname := fmt.Sprintf("kube-mcp-server.%s.svc.cluster.local", namespace)
	keycloakNamespace := authConfig.KeycloakNamespace
	if keycloakNamespace == "" {
		keycloakNamespace = namespace
	}
	keycloakHostname := fmt.Sprintf("keycloak.%s.svc.cluster.local", keycloakNamespace)
	jwksURI := authConfig.AuthorizationURL + "/protocol/openid-connect/certs"

	// The bridged Backend targets a genuinely separate Kind cluster's
	// kube-mcp-server when RemoteBridge is set (DD-TEST-013, Spike S19).
	// The first registration remains remote-cluster for the fleet topology;
	// prod-east is the bridged secondary registration and the optional hub
	// registration targets the local server.
	loopbackHostname := kubeMCPHostname
	prodEastHostname, prodEastPort := kubeMCPHostname, 8080
	prodWestHostname := kubeMCPHostname

	// The first Backend is named/prefixed "loopback-cluster" EXCEPT when
	// AllRegistrationsRemote is set (the "fleet" suite): there, it is backed
	// by the genuinely remote bridge cluster, so it is renamed
	// "remote-cluster" (tool prefix becomes "remote-cluster__") to match
	// deployKuadrantRegistrations' identical loopbackClusterName renaming --
	// every fleet test hardcodes "remote-cluster" as its target identity, so
	// both gateway implementations must expose that same cluster name.
	loopbackClusterName, _ := fleetClusterRegistrationIdentity(authConfig)
	hubClusterName, _ := fleetHubRegistrationIdentity(authConfig)
	if rb := authConfig.RemoteBridge; rb != nil {
		_, _ = fmt.Fprintln(writer, "    Bridging prod-east to remote cluster's kube-mcp-server (DD-TEST-013)...")
		if err := CreateServiceBridge(ctx, kubeconfigPath, namespace, rb.BridgeServiceName, rb.BridgeServicePort, rb.RemoteNodeIP, rb.RemoteNodePort, writer); err != nil {
			return fmt.Errorf("prod-east remote bridge Service creation failed: %w", err)
		}
		prodEastHostname = fmt.Sprintf("%s.%s.svc.cluster.local", rb.BridgeServiceName, namespace)
		prodEastPort = rb.BridgeServicePort
		if authConfig.AllRegistrationsRemote {
			loopbackHostname = prodEastHostname
			prodWestHostname = prodEastHostname
		}
	}
	hubBackendManifest := ""
	hubBackendRef := ""
	if hubClusterName != "" {
		hubBackendManifest = fmt.Sprintf(`---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: Backend
metadata:
  name: %s
  namespace: %s
  labels:
    kubernaut.ai/managed: "true"
    environment: "hub"
spec:
  endpoints:
  - fqdn:
      hostname: %s
      port: 8080
`, hubClusterName, namespace, kubeMCPHostname)
		hubBackendRef = fmt.Sprintf(`  - group: gateway.envoyproxy.io
    kind: Backend
    name: %s
    forwardHeaders:
    - name: Authorization
`, hubClusterName)
	}

	manifest := strings.TrimSpace(fmt.Sprintf(`---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: Backend
metadata:
  name: keycloak-jwks
  namespace: %[1]s
spec:
  endpoints:
  - fqdn:
      hostname: %[2]s
      port: 8443
---
apiVersion: gateway.networking.k8s.io/v1alpha3
kind: BackendTLSPolicy
metadata:
  name: keycloak-jwks-tls
  namespace: %[1]s
spec:
  targetRefs:
  - group: gateway.envoyproxy.io
    kind: Backend
    name: keycloak-jwks
  validation:
    caCertificateRefs:
    - name: inter-service-ca
      group: ""
      kind: ConfigMap
    hostname: keycloak
%[13]s---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: Backend
metadata:
  name: %[12]s
  namespace: %[1]s
  labels:
    kubernaut.ai/managed: "true"
    # BR-FLEET-003 (#1511): fleet onboarding label consumed by SP's Rego
    # cluster rule (input.cluster.labels.environment) via ClusterRegistry --
    # mirrors deployKuadrantRegistrations' identical label on its renamed
    # "remote-cluster" MCPServerRegistration.
    environment: "production"
spec:
  endpoints:
  - fqdn:
      hostname: %[10]s
      port: 8080
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: Backend
metadata:
  name: prod-east
  namespace: %[1]s
  labels:
    kubernaut.ai/managed: "true"
spec:
  endpoints:
  - fqdn:
      hostname: %[8]s
      port: %[9]d
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: Backend
metadata:
  name: prod-west
  namespace: %[1]s
  labels:
    kubernaut.ai/managed: "true"
spec:
  endpoints:
  - fqdn:
      hostname: %[11]s
      port: 8080
---
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: MCPRoute
metadata:
  name: kube-mcp-server-route
  namespace: %[1]s
spec:
  parentRefs:
  - name: mcp-gateway
  path: /mcp
  # forwardHeaders is mandatory per backend: EAIGW's mcp-proxy does NOT
  # forward the client's validated Authorization header to backend MCP
  # servers by default (securityPolicy.oauth only authenticates the
  # downstream/edge hop) -- without it, kube-mcp-server's passthrough+STS
  # mode 401s with "Bearer token required" on every backend session the
  # proxy establishes (Spike S18 gap #7).
  backendRefs:
  - group: gateway.envoyproxy.io
    kind: Backend
    name: %[12]s
    forwardHeaders:
    - name: Authorization
  - group: gateway.envoyproxy.io
    kind: Backend
    name: prod-east
    forwardHeaders:
    - name: Authorization
  - group: gateway.envoyproxy.io
    kind: Backend
    name: prod-west
    forwardHeaders:
    - name: Authorization
%[14]s  securityPolicy:
    oauth:
      issuer: %[4]q
      audiences: [%[5]q]
      jwks:
        remoteJWKS:
          uri: %[6]q
          backendRefs:
          - group: gateway.envoyproxy.io
            kind: Backend
            name: keycloak-jwks
            port: 8443
      protectedResourceMetadata:
        resource: %[7]q
	`, namespace, keycloakHostname, kubeMCPHostname, authConfig.AuthorizationURL, authConfig.OAuthAudience, jwksURI, mcpGatewayEndpoint, prodEastHostname, prodEastPort, loopbackHostname, prodWestHostname, loopbackClusterName, hubBackendManifest, hubBackendRef))

	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, manifest); err != nil {
		return fmt.Errorf("backend/MCPRoute creation failed: %w", err)
	}
	_, _ = fmt.Fprintf(writer, "    ✅ Backends + MCPRoute created (%s, prod-east, prod-west, %s)\n", loopbackClusterName, hubClusterName)
	return nil
}

// deployEnvoyAIGatewayHubOnlyRegistration creates the single logical hub
// backend used by isolated Fleet AF E2E topology. The backend intentionally
// points at this cluster's kube-mcp-server; cluster identity is still explicit
// (`hub`) and requests reach it through the Gateway, not a local AF client.
func deployEnvoyAIGatewayHubOnlyRegistration(ctx context.Context, namespace, kubeconfigPath, mcpGatewayEndpoint string, authConfig KubeMCPServerAuthConfig, writer io.Writer) error {
	namespace = effectiveMCPGatewayNamespace(namespace, authConfig.MCPGatewayNamespace)
	hubClusterName, _ := fleetHubRegistrationIdentity(authConfig)
	if hubClusterName == "" {
		return fmt.Errorf("hub cluster identity is required for hub-only Gateway registration")
	}

	kubeMCPHostname := fmt.Sprintf("kube-mcp-server.%s.svc.cluster.local", namespace)
	keycloakNamespace := authConfig.KeycloakNamespace
	if keycloakNamespace == "" {
		keycloakNamespace = namespace
	}
	keycloakHostname := fmt.Sprintf("keycloak.%s.svc.cluster.local", keycloakNamespace)
	jwksURI := authConfig.AuthorizationURL + "/protocol/openid-connect/certs"

	manifest := strings.TrimSpace(fmt.Sprintf(`---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: Backend
metadata:
  name: keycloak-jwks
  namespace: %[1]s
spec:
  endpoints:
  - fqdn:
      hostname: %[2]s
      port: 8443
---
apiVersion: gateway.networking.k8s.io/v1alpha3
kind: BackendTLSPolicy
metadata:
  name: keycloak-jwks-tls
  namespace: %[1]s
spec:
  targetRefs:
  - group: gateway.envoyproxy.io
    kind: Backend
    name: keycloak-jwks
  validation:
    caCertificateRefs:
    - name: inter-service-ca
      group: ""
      kind: ConfigMap
    hostname: keycloak
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: Backend
metadata:
  name: %[3]s
  namespace: %[1]s
  labels:
    kubernaut.ai/managed: "true"
    environment: "hub"
spec:
  endpoints:
  - fqdn:
      hostname: %[4]s
      port: 8080
---
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: MCPRoute
metadata:
  name: kube-mcp-server-route
  namespace: %[1]s
spec:
  parentRefs:
  - name: mcp-gateway
  path: /mcp
  backendRefs:
  - group: gateway.envoyproxy.io
    kind: Backend
    name: %[3]s
    forwardHeaders:
    - name: Authorization
  securityPolicy:
    oauth:
      issuer: %[5]q
      audiences: [%[6]q]
      jwks:
        remoteJWKS:
          uri: %[7]s
          backendRefs:
          - group: gateway.envoyproxy.io
            kind: Backend
            name: keycloak-jwks
            port: 8443
      protectedResourceMetadata:
        resource: %[8]q
`, namespace, keycloakHostname, hubClusterName, kubeMCPHostname,
		authConfig.AuthorizationURL, authConfig.OAuthAudience, jwksURI, mcpGatewayEndpoint))

	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, manifest); err != nil {
		return fmt.Errorf("hub-only Gateway registration failed: %w", err)
	}
	_, _ = fmt.Fprintf(writer, "    ✅ Single hub Gateway registration created (%s)\n", hubClusterName)
	return nil
}

// deployKubeMCPServerAndRegister deploys kube-mcp-server (gateway-agnostic)
// and then registers the hub, bridged spoke, and secondary logical cluster
// identities via the gateway-specific registration mechanism selected by
// authConfig.GatewayType: Kuadrant's HTTPRoute+MCPServerRegistration or
// EAIGW's Backend+MCPRoute (Spike S18).
func deployKubeMCPServerAndRegister(ctx context.Context, namespace, kubeconfigPath, mcpGatewayEndpoint string, authConfig KubeMCPServerAuthConfig, writer io.Writer) error {
	mcpGatewayNamespace := effectiveMCPGatewayNamespace(namespace, authConfig.MCPGatewayNamespace)
	authConfig.MCPGatewayNamespace = mcpGatewayNamespace
	// AllRegistrationsRemote means every registration targets the remote
	// bridge (see registration deploy functions below), so a local
	// kube-mcp-server would be deployed but never referenced by any
	// registration -- skip it entirely (Issue #54: "remove the kube mcp
	// for the local cluster").
	if !authConfig.AllRegistrationsRemote || authConfig.HubClusterID != "" {
		if err := deployKubeMCPServer(ctx, mcpGatewayNamespace, kubeconfigPath, authConfig, writer); err != nil {
			return err
		}
	} else {
		_, _ = fmt.Fprintln(writer, "    Skipping local kube-mcp-server (no hub registration requested)...")
	}

	if authConfig.GatewayType == registry.GatewayEAIGW {
		return deployEnvoyAIGatewayRegistrations(ctx, mcpGatewayNamespace, kubeconfigPath, mcpGatewayEndpoint, authConfig, writer)
	}
	return deployKuadrantRegistrations(ctx, mcpGatewayNamespace, kubeconfigPath, authConfig, writer)
}

// deployKubeMCPServer deploys the gateway-agnostic kube-mcp-server
// Deployment+Service (ServiceAccount, RBAC, ConfigMap, Deployment, Service)
// into the given cluster/namespace and waits for its rollout, without
// creating any gateway registration (HTTPRoute/MCPServerRegistration or
// Backend/MCPRoute -- see deployKubeMCPServerAndRegister for that).
//
// Extracted so SetupRemoteClusterForFMC (DD-TEST-013) can deploy a second,
// independent kube-mcp-server into a remote Kind cluster using the exact
// same manifest/auth-config logic as the primary cluster's loopback
// instance, without registering it as a local Gateway backend (the primary
// cluster's registration functions bridge to it instead -- see
// KubeMCPServerAuthConfig.RemoteBridge).
func deployKubeMCPServer(ctx context.Context, namespace, kubeconfigPath string, authConfig KubeMCPServerAuthConfig, writer io.Writer) error {
	// Issue #54 RCA background: kube-mcp-server v0.0.63 defaults
	// cluster_auth_mode to "passthrough", which forwards any incoming
	// Authorization: Bearer header straight to the Kubernetes API. FMC's
	// syncer authenticates to the Kuadrant MCP Gateway with an OAuth2
	// client_credentials JWT (Boundary 1, ADR-068); Kuadrant/Authorino does
	// not strip that header before proxying to this backend. ADR-068
	// Decision #9 / "Boundary 2: MCP Gateway -> Backend MCP Server" mandates
	// "no token delegation" by default -- see KubeMCPServerAuthModeKubeconfig.
	// The FMC E2E lane opts into KubeMCPServerAuthModePassthrough +
	// RFC 8693 token exchange instead, to validate that wiring for real
	// (Spike S17/S18); see KubeMCPServerAuthConfig.
	kubeMCPTOMLConfig := authConfig.tomlString()
	imageReference := kubeMCPServerImageReference(authConfig)

	var kubeMCPExtraVolume, kubeMCPExtraVolumeMount string
	if authConfig.Mode == KubeMCPServerAuthModePassthrough {
		kubeMCPExtraVolume = TLSCAVolumeYAML(6)
		kubeMCPExtraVolumeMount = TLSCAVolumeMountYAML(8)
	}

	kubeMCPManifest := fmt.Sprintf(`---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: kube-mcp-server
  namespace: %[1]s
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: kube-mcp-server-binding
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: view
subjects:
- kind: ServiceAccount
  name: kube-mcp-server
  namespace: %[1]s
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: kube-mcp-server-config
  namespace: %[1]s
  labels:
    app: kube-mcp-server
    component: fleet
data:
  config.toml: |
%[3]s
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: kube-mcp-server
  namespace: %[1]s
  labels:
    app: kube-mcp-server
    component: fleet
spec:
  replicas: 1
  selector:
    matchLabels:
      app: kube-mcp-server
  template:
    metadata:
      labels:
        app: kube-mcp-server
        component: fleet
    spec:
      serviceAccountName: kube-mcp-server
      containers:
      - name: kube-mcp-server
        image: %[2]s
        args:
        # kubernetes-mcp-server v0.1.2 moved runtime flags into TOML.
        - "--config=/etc/kubernetes-mcp-server/config.toml"
        ports:
        - name: http
          containerPort: 8080
        volumeMounts:
        - name: config
          mountPath: /etc/kubernetes-mcp-server
          readOnly: true%[4]s
        readinessProbe:
          httpGet:
            path: /healthz
            port: 8080
          initialDelaySeconds: 3
          periodSeconds: 5
        livenessProbe:
          httpGet:
            path: /healthz
            port: 8080
          initialDelaySeconds: 5
          periodSeconds: 10
        resources:
          requests:
            memory: "32Mi"
            cpu: "50m"
          limits:
            memory: "128Mi"
            cpu: "250m"
      volumes:
      - name: config
        configMap:
          name: kube-mcp-server-config%[5]s
---
apiVersion: v1
kind: Service
metadata:
  name: kube-mcp-server
  namespace: %[1]s
  labels:
    app: kube-mcp-server
    component: fleet
spec:
  ports:
  - name: http
    port: 8080
    targetPort: 8080
  selector:
    app: kube-mcp-server
`, namespace, imageReference, indentPEM(kubeMCPTOMLConfig), kubeMCPExtraVolumeMount, kubeMCPExtraVolume)

	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, kubeMCPManifest); err != nil {
		return fmt.Errorf("kube-mcp-server deployment failed: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "    Waiting for kube-mcp-server...")
	if err := waitForDeployment(ctx, "kube-mcp-server", namespace, kubeconfigPath, 120*time.Second, writer); err != nil {
		return fmt.Errorf("kube-mcp-server rollout failed: %w", err)
	}
	_, _ = fmt.Fprintln(writer, "    ✅ kube-mcp-server ready")
	return nil
}

func kubeMCPServerImageReference(authConfig KubeMCPServerAuthConfig) string {
	if strings.TrimSpace(authConfig.ImageReference) != "" {
		return authConfig.ImageReference
	}
	return KubeMCPServerImage
}

// deployKuadrantRegistrations creates the HTTPRoute + three
// MCPServerRegistrations (loopback-cluster, prod-east, prod-west) that
// register kube-mcp-server with the Kuadrant MCP Gateway broker.
func deployKuadrantRegistrations(ctx context.Context, namespace, kubeconfigPath string, authConfig KubeMCPServerAuthConfig, writer io.Writer) error {
	namespace = effectiveMCPGatewayNamespace(namespace, authConfig.MCPGatewayNamespace)
	_, _ = fmt.Fprintln(writer, "    Creating HTTPRoute + MCPServerRegistration...")

	// The broker maintains its own upstream tool-discovery/session-management
	// connection to kube-mcp-server, separate from per-request tools/call
	// proxying (which forwards the caller's own Authorization header
	// unmodified). When RequireOAuth=true, that discovery connection is
	// itself subject to kube-mcp-server's OAuth resource-server check, so the
	// broker needs its own static credential -- see BrokerCredentialToken doc
	// comment and https://docs.kuadrant.io/dev/mcp-gateway/docs/reference/mcpserverregistration/.
	var brokerCredSecretManifest, brokerCredRefYAML string
	if authConfig.BrokerCredentialToken != "" {
		// Kuadrant uses this Secret's value verbatim as the Authorization
		// header sent to the upstream MCP server -- it does not prepend the
		// "Bearer " scheme itself (confirmed against the "Bearer $GITHUB_PAT"
		// example in docs/guides/external-mcp-server.md, Step 4).
		brokerCredSecretManifest = fmt.Sprintf(`---
apiVersion: v1
kind: Secret
metadata:
  name: kube-mcp-server-broker-cred
  namespace: %s
  labels:
    mcp.kuadrant.io/secret: "true"
type: Opaque
stringData:
  token: "Bearer %s"
`, namespace, authConfig.BrokerCredentialToken)
		brokerCredRefYAML = "  credentialRef:\n    name: kube-mcp-server-broker-cred\n"
	}

	// The bridged registration routes through a dedicated HTTPRoute to a
	// genuinely separate Kind cluster's kube-mcp-server when RemoteBridge is
	// set (DD-TEST-013, Spike S19). Demo mode names it remote-cluster to match
	// the spoke identity; existing callers retain prod-east. With
	// AllRegistrationsRemote, the first registration (renamed remote-cluster)
	// and prod-west also use that remote route so every fleet test exercises a
	// genuinely remote control plane.
	loopbackRouteName := kubeMcpServerRoute
	prodEastRouteName := kubeMcpServerRoute
	prodWestRouteName := kubeMcpServerRoute
	var remoteRouteManifest string
	if rb := authConfig.RemoteBridge; rb != nil {
		_, _ = fmt.Fprintln(writer, "    Bridging prod-east to remote cluster's kube-mcp-server (DD-TEST-013)...")
		if err := CreateServiceBridge(ctx, kubeconfigPath, namespace, rb.BridgeServiceName, rb.BridgeServicePort, rb.RemoteNodeIP, rb.RemoteNodePort, writer); err != nil {
			return fmt.Errorf("prod-east remote bridge Service creation failed: %w", err)
		}
		prodEastRouteName = kubeMcpServerRemoteRoute
		if authConfig.AllRegistrationsRemote {
			loopbackRouteName = kubeMcpServerRemoteRoute
			prodWestRouteName = kubeMcpServerRemoteRoute
		}
		remoteRouteManifest = fmt.Sprintf(`---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: %[3]s
  namespace: %[1]s
spec:
  hostnames:
  - kube-mcp-server-remote.127-0-0-1.sslip.io
  parentRefs:
  - name: mcp-gateway
    namespace: gateway-system
    sectionName: mcp
  rules:
  - backendRefs:
    - name: %[2]s
      port: %[4]d
`, namespace, rb.BridgeServiceName, prodEastRouteName, rb.BridgeServicePort)
	}

	// The local kube-mcp-server-route HTTPRoute backs the local
	// kube-mcp-server Service; when AllRegistrationsRemote skips deploying
	// that Service (deployKubeMCPServerAndRegister), skip creating this
	// dangling route too -- no registration references it in that mode
	// (loopbackRouteName/prodWestRouteName are both the remote route then).
	var localRouteManifest string
	if !authConfig.AllRegistrationsRemote || authConfig.HubClusterID != "" {
		localRouteManifest = fmt.Sprintf(`---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: kube-mcp-server-route
  namespace: %[1]s
spec:
  hostnames:
  - kube-mcp-server.127-0-0-1.sslip.io
  parentRefs:
  - name: mcp-gateway
    namespace: gateway-system
    sectionName: mcp
  rules:
  - backendRefs:
    - name: kube-mcp-server
      port: 8080
`, namespace)
	}

	// The first registration is named/prefixed "loopback-cluster" /
	// "loopback_cluster_" everywhere EXCEPT when AllRegistrationsRemote is
	// set (the "fleet" suite): there, it is backed by the genuinely remote
	// bridge cluster (loopbackRouteName above), so it is renamed
	// "remote-cluster" / "remote_cluster_" to avoid implying it's the local
	// loopback cluster it named for every other caller of this shared
	// function (FMC E2E lanes).
	loopbackClusterName, loopbackClusterPrefix := fleetClusterRegistrationIdentity(authConfig)
	hubClusterName, hubClusterPrefix := fleetHubRegistrationIdentity(authConfig)
	hubRegistrationManifest := ""
	if hubClusterName != "" {
		hubRegistrationManifest = fmt.Sprintf(`---
apiVersion: mcp.kuadrant.io/v1
kind: MCPServerRegistration
metadata:
  name: %s
  namespace: %s
  labels:
    kubernaut.ai/managed: "true"
    environment: "hub"
spec:
  prefix: %q
%s  targetRef:
    group: gateway.networking.k8s.io
    kind: HTTPRoute
    name: %s
    namespace: %s
`, hubClusterName, namespace, hubClusterPrefix, brokerCredRefYAML, kubeMcpServerRoute, namespace)
	}
	if isHubOnlyRegistration(authConfig) {
		manifestDocuments := make([]string, 0, 3)
		for _, document := range []string{brokerCredSecretManifest, localRouteManifest, hubRegistrationManifest} {
			if trimmed := strings.TrimSpace(document); trimmed != "" {
				manifestDocuments = append(manifestDocuments, trimmed)
			}
		}
		manifest := strings.Join(manifestDocuments, "\n")
		if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, manifest); err != nil {
			return fmt.Errorf("hub-only Gateway registration failed: %w", err)
		}
		_, _ = fmt.Fprintf(writer, "    ✅ Single hub MCPServerRegistration created (%s)\n", hubClusterName)
		return nil
	}

	routeManifest := strings.TrimSpace(fmt.Sprintf(`%[2]s%[5]s%[8]s%[11]s---
apiVersion: mcp.kuadrant.io/v1
kind: MCPServerRegistration
metadata:
  name: %[9]s
  namespace: %[1]s
  labels:
    kubernaut.ai/managed: "true"
    # BR-FLEET-003 (#1511): fleet onboarding label consumed by SP's Rego
    # cluster rule (input.cluster.labels.environment) via ClusterRegistry.
    environment: "production"
spec:
  prefix: %[10]q
%[3]s  targetRef:
    group: gateway.networking.k8s.io
    kind: HTTPRoute
    name: %[6]s
    namespace: %[1]s
---
apiVersion: mcp.kuadrant.io/v1
kind: MCPServerRegistration
metadata:
  name: %[12]s
  namespace: %[1]s
  labels:
    kubernaut.ai/managed: "true"
spec:
  prefix: %[13]q
%[3]s  targetRef:
    group: gateway.networking.k8s.io
    kind: HTTPRoute
    name: %[4]s
    namespace: %[1]s
---
apiVersion: mcp.kuadrant.io/v1
kind: MCPServerRegistration
metadata:
  name: prod-west
  namespace: %[1]s
  labels:
    kubernaut.ai/managed: "true"
spec:
  prefix: "prod_west_"
%[3]s  targetRef:
    group: gateway.networking.k8s.io
    kind: HTTPRoute
    name: %[7]s
    namespace: %[1]s
	`, namespace, brokerCredSecretManifest, brokerCredRefYAML, prodEastRouteName, remoteRouteManifest, loopbackRouteName, prodWestRouteName, localRouteManifest, loopbackClusterName, loopbackClusterPrefix, hubRegistrationManifest, "prod-east", "prod_east_"))

	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, routeManifest); err != nil {
		return fmt.Errorf("httpRoute/MCPServerRegistration creation failed: %w", err)
	}
	_, _ = fmt.Fprintf(writer, "    ✅ MCPServerRegistrations created (%s, prod-east, prod-west)\n", loopbackClusterName)
	return nil
}

// deployValkeyAndFMC deploys Valkey and FMC itself, wiring FMC's
// mcpGateway.endpoint/gatewayType to whichever gateway was deployed in
// Phase 1-2.
//
// Valkey is deployed conditionally (Issue #1737 regression): this function
// is now ONLY reached via DeployFleetCoreInfra's Phase 4, used by the
// standalone FMC E2E lane (SetupFMCE2EInfrastructure), which deploys only
// DataStorage + Dex + this core -- no chart-managed Valkey exists there.
// (The full "fleet" suite, SetupFleetE2EInfrastructure, chart-manages both
// Valkey and FMC via `helm install` instead -- DD-TEST-015 -- and calls
// DeployFleetGatewayInfra directly, never reaching this function at all.)
// The check below guards against the case where a chart-managed Valkey
// Deployment/Service already exists in the target namespace regardless
// (operator-managed manifests/infrastructure/valkey.yaml, valkey.enabled
// defaults true, backing APIFrontend's session/rate-limit cache): applying
// this function's own minimal valkey manifest on top of the chart's richer
// one (ServiceAccount, PVC, exec readinessProbe) previously caused a
// strategic-merge-patch collision -- the API server rejected the merged
// Deployment ("readinessProbe.tcpSocket: Forbidden: may not specify more
// than 1 handler type") since the object lacks the
// kubectl.kubernetes.io/last-applied-configuration annotation Helm-created
// resources don't carry. Same instance, same port 6379, no auth on either
// side -- safe to reuse as-is.
// applyStandaloneValkeyManifest creates a minimal, unauthenticated Valkey
// Deployment+Service for E2E lanes that don't install the Helm chart (see
// deployValkeyAndFMC's doc comment for why this is only called conditionally).
func applyStandaloneValkeyManifest(ctx context.Context, namespace, kubeconfigPath string, writer io.Writer) error {
	valkeyManifest := fmt.Sprintf(`---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: valkey
  namespace: %[1]s
  labels:
    app: valkey
    component: fleet
spec:
  replicas: 1
  selector:
    matchLabels:
      app: valkey
  template:
    metadata:
      labels:
        app: valkey
        component: fleet
    spec:
      containers:
      - name: valkey
        image: %[2]s
        ports:
        - name: valkey
          containerPort: 6379
        readinessProbe:
          tcpSocket:
            port: 6379
          initialDelaySeconds: 3
          periodSeconds: 5
        resources:
          requests:
            memory: "30Mi"
            cpu: "25m"
          limits:
            memory: "64Mi"
            cpu: "100m"
---
apiVersion: v1
kind: Service
metadata:
  name: valkey
  namespace: %[1]s
  labels:
    app: valkey
    component: fleet
spec:
  ports:
  - name: valkey
    port: 6379
    targetPort: 6379
  selector:
    app: valkey
`, namespace, valkeyImage)

	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, valkeyManifest); err != nil {
		return fmt.Errorf("valkey deployment failed: %w", err)
	}
	return nil
}

func deployValkeyAndFMC(ctx context.Context, namespace, kubeconfigPath, fmcImage, mcpGatewayEndpoint string, authConfig KubeMCPServerAuthConfig, fmcOAuth2Config FMCOAuth2Config, enableCoverage bool, writer io.Writer) error {
	// ── Phase 4: FMC Stack (Valkey + FMC) ───────────────────────────────
	_, _ = fmt.Fprintln(writer, "\n  💾 Phase 4: Deploying FMC stack (Valkey + FMC)...")
	mcpGatewayNamespace := effectiveMCPGatewayNamespace(namespace, authConfig.MCPGatewayNamespace)

	checkCmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath, "-n", namespace,
		"get", "deployment", "valkey", "-o", "name")
	if checkErr := checkCmd.Run(); checkErr == nil {
		_, _ = fmt.Fprintln(writer, "    Valkey already deployed (chart-managed, shared with APIFrontend) -- skipping redundant apply")
	} else if err := applyStandaloneValkeyManifest(ctx, namespace, kubeconfigPath, writer); err != nil {
		return err
	}

	_, _ = fmt.Fprintln(writer, "    Waiting for Valkey...")
	if err := waitForDeployment(ctx, "valkey", namespace, kubeconfigPath, 60*time.Second, writer); err != nil {
		return fmt.Errorf("valkey rollout failed: %w", err)
	}
	_, _ = fmt.Fprintln(writer, "    ✅ Valkey ready")

	var fmcOAuth2ScopesYAML string
	if len(fmcOAuth2Config.Scopes) > 0 {
		var b strings.Builder
		b.WriteString("\n      scopes:")
		for _, s := range fmcOAuth2Config.Scopes {
			_, _ = fmt.Fprintf(&b, "\n        - %q", s)
		}
		fmcOAuth2ScopesYAML = b.String()
	}

	// FMC's ClusterRole is scoped to the specific gateway CRD it watches
	// (registry.MCPGatewayType, discovery.go): Kuadrant's
	// MCPServerRegistration+Gateway/HTTPRoute, or EAIGW's Backend
	// (gateway.envoyproxy.io/v1alpha1, eaigw_registry.go BackendGVR --
	// MCPRoute itself is not watched by FMC, only Backends).
	//
	// Issue #1993 (ADR-068 gap closure, IA-2/AC-3): tokenreviews/
	// subjectaccessreviews are appended unconditionally (gateway-agnostic)
	// -- FMC's own auth middleware (wireFMCDependencies,
	// cmd/fleetmetadatacache/main.go) needs these to validate the bearer
	// token GW/RO present on every scope-check request. Mirrors
	// operator-managed manifests/rbac/fmc-scope-check-client-rbac.yaml's
	// fleetmetadatacache-auth-middleware ClusterRole (this lane deploys raw
	// manifests, not the Helm chart, so that template never renders here).
	fmcGatewayRBACRules := `
- apiGroups: ["mcp.kuadrant.io"]
  resources: ["mcpserverregistrations"]
  verbs: ["get", "list", "watch"]
- apiGroups: ["gateway.networking.k8s.io"]
  resources: ["gateways", "httproutes"]
  verbs: ["get", "list", "watch"]
- apiGroups: ["authentication.k8s.io"]
  resources: ["tokenreviews"]
  verbs: ["create"]
- apiGroups: ["authorization.k8s.io"]
  resources: ["subjectaccessreviews"]
  verbs: ["create"]`
	if authConfig.GatewayType == registry.GatewayEAIGW {
		fmcGatewayRBACRules = `
- apiGroups: ["gateway.envoyproxy.io"]
  resources: ["backends"]
  verbs: ["get", "list", "watch"]
- apiGroups: ["authentication.k8s.io"]
  resources: ["tokenreviews"]
  verbs: ["create"]
- apiGroups: ["authorization.k8s.io"]
  resources: ["subjectaccessreviews"]
  verbs: ["create"]`
	}

	// DD-TEST-007 coverage instrumentation (#2300 Gap 4b): FMC's Dockerfile
	// already builds a GOFLAGS=-cover binary when requested
	// (docker/fleetmetadatacache.Dockerfile), but until now this manifest
	// never mounted a /coverdata volume or set GOCOVERDIR, so the
	// instrumented binary had nowhere to flush counters -- E2E runs with
	// E2E_COVERAGE=true silently produced zero FMC E2E coverage data.
	// Mirrors notificationControllerManifest's injection pattern
	// (notification_e2e.go) using the same shared fixtures.
	coverageEnvYAML := ""
	coverageVolumeMountYAML := ""
	coverageVolumeYAML := ""
	coverageSecurityContextYAML := ""
	if enableCoverage {
		coverageEnvYAML = `
        env:` + coverageEnvYAMLFixture
		coverageVolumeMountYAML = `
        - name: coverdata
          mountPath: /coverdata`
		coverageVolumeYAML = `
      - name: coverdata
        hostPath:
          path: /coverdata
          type: DirectoryOrCreate`
		coverageSecurityContextYAML = coverageSecurityContextYAMLFixture
	}

	fmcManifest := fmt.Sprintf(`---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: fleetmetadatacache
  namespace: %[1]s
  labels:
    app: fleetmetadatacache
    component: fleet
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: fleetmetadatacache
  labels:
    app: fleetmetadatacache
rules:%[9]s
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: fleetmetadatacache
  labels:
    app: fleetmetadatacache
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: fleetmetadatacache
subjects:
- kind: ServiceAccount
  name: fleetmetadatacache
  namespace: %[1]s
---
# Issue #1993 (ADR-068 gap closure, IA-2/AC-3): dedicated identity for the E2E
# test harness itself to call FMC's now-authenticated scope-check API as a
# real, RBAC-authorized caller -- structurally mirrors
# operator-managed manifests/rbac/fmc-scope-check-client-rbac.yaml's
# fmc-scope-check-client (gateway/remediationorchestrator-controller
# bindings), but this lane deploys raw manifests, not the Helm chart, and
# has no gateway/RO ServiceAccount of its own to reuse (see
# SetupFMCE2EInfrastructure's doc comment: this lane deploys FMC in
# isolation). See suite_test.go's SynchronizedBeforeSuite for the
# TokenRequest + testauth.NewStaticTokenTransport wiring that consumes this
# identity.
apiVersion: v1
kind: ServiceAccount
metadata:
  name: fmc-e2e-scope-check-client
  namespace: %[1]s
  labels:
    app: fleetmetadatacache
    component: fleet-test-client
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: fmc-e2e-scope-check-client
  labels:
    app: fleetmetadatacache
rules:
- apiGroups: [""]
  resources: ["services"]
  resourceNames: ["fleetmetadatacache-service"]
  verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: fmc-e2e-scope-check-client
  labels:
    app: fleetmetadatacache
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: fmc-e2e-scope-check-client
subjects:
- kind: ServiceAccount
  name: fmc-e2e-scope-check-client
  namespace: %[1]s
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: fleetmetadatacache-config
  namespace: %[1]s
  labels:
    app: fleetmetadatacache
    component: fleet
data:
  config.yaml: |
    server:
      apiAddr: ":8080"
      healthAddr: ":8081"
      metricsAddr: ":9090"
      tls:
        certDir: /etc/tls
    # Issue #1683: proves SC-13 cipher/version restriction end-to-end against
    # a real Kind-deployed pod (E2E-FMC-1683-016). Not exposed via Helm
    # (operator-managed in production, Section 4.3 design decision) -- set
    # directly here since this lane deploys raw manifests, not the chart.
    tlsProfile: Intermediate
    mcpGateway:
      endpoint: "%[7]s"
      gatewayType: "%[8]s"
      namespace: "%[14]s"
      tlsCAFile: "/etc/fleetmetadatacache/tls-ca/ca.crt"
    valkey:
      addr: "valkey.%[1]s.svc:6379"
    sync:
      interval: "10s"
      keyTtl: "30s"
    oauth2:
      tokenUrl: "%[3]s"
      credentialsDir: "/etc/fleetmetadatacache/fleet-oauth2"
      tlsCaFile: "/etc/fleetmetadatacache/tls-ca/ca.crt"%[6]s
---
apiVersion: v1
kind: Secret
metadata:
  name: fleetmetadatacache-oauth2
  namespace: %[1]s
  labels:
    app: fleetmetadatacache
    component: fleet
type: Opaque
stringData:
  client-id: %[4]s
  client-secret: %[5]s
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: fleetmetadatacache
  namespace: %[1]s
  labels:
    app: fleetmetadatacache
    component: fleet
spec:
  replicas: 1
  selector:
    matchLabels:
      app: fleetmetadatacache
  template:
    metadata:
      labels:
        app: fleetmetadatacache
        component: fleet
    spec:
      serviceAccountName: fleetmetadatacache%[10]s
      containers:
      - name: fleetmetadatacache
        image: %[2]s
        imagePullPolicy: IfNotPresent%[11]s
        volumeMounts:
        - name: config
          mountPath: /etc/fleetmetadatacache
          readOnly: true
        - name: oauth2-creds
          mountPath: /etc/fleetmetadatacache/fleet-oauth2
          readOnly: true
        - name: tls-ca
          mountPath: /etc/fleetmetadatacache/tls-ca
          readOnly: true
        - name: tls-certs
          mountPath: /etc/tls
          readOnly: true%[12]s
        ports:
        - name: api
          containerPort: 8080
        - name: health
          containerPort: 8081
        - name: metrics
          containerPort: 9090
        livenessProbe:
          httpGet:
            path: /healthz
            port: health
          initialDelaySeconds: 5
          periodSeconds: 10
        readinessProbe:
          httpGet:
            path: /readyz
            port: health
          initialDelaySeconds: 3
          periodSeconds: 5
        resources:
          requests:
            memory: "64Mi"
            cpu: "50m"
          limits:
            # Issue #54 fleet E2E RCA (CI run 30464667745): 64Mi/100m was too
            # tight for FMC's actual workload (TLS/mTLS termination, OAuth2
            # token refresh, MCP client, concurrent scope-check serving under
            # ~12 parallel Ginkgo processes). Under load the process couldn't
            # service its own /healthz probe (default 1s timeout) in time,
            # kubelet killed+restarted the container (exitCode 137, liveness
            # probe "context deadline exceeded"), and every scope check
            # in-flight during that window failed with "context canceled" --
            # which the (pre-fix) handler indistinguishably reported as
            # managed=false, causing Gateway to reject alerts as unmanaged.
            # Raised to match/exceed the production Helm chart's default
            # (the operator's former persona-shaped qualification contract fleetmetadatacache.resources:
            # 128Mi/200m) since this test infra was actually *tighter* than
            # production.
            memory: "128Mi"
            cpu: "200m"
      volumes:
      - name: config
        configMap:
          name: fleetmetadatacache-config
      - name: oauth2-creds
        secret:
          secretName: fleetmetadatacache-oauth2
      - name: tls-ca
        configMap:
          name: inter-service-ca
      - name: tls-certs
        secret:
          secretName: fleetmetadatacache-tls
       %[13]s
---
apiVersion: v1
kind: Service
metadata:
  name: fleetmetadatacache-service
  namespace: %[1]s
  labels:
    app: fleetmetadatacache
    component: fleet
spec:
  ports:
  - name: api
    port: 8080
    targetPort: api
  - name: health
    port: 8081
    targetPort: health
  - name: metrics
    port: 9090
    targetPort: metrics
  selector:
    app: fleetmetadatacache
`, namespace, fmcImage, fmcOAuth2Config.TokenURL, fmcOAuth2Config.ClientID, fmcOAuth2Config.ClientSecret, fmcOAuth2ScopesYAML, mcpGatewayEndpoint, string(authConfig.GatewayType), fmcGatewayRBACRules, coverageSecurityContextYAML, coverageEnvYAML, coverageVolumeMountYAML, coverageVolumeYAML, mcpGatewayNamespace)

	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, fmcManifest); err != nil {
		return fmt.Errorf("fmc deployment failed: %w", err)
	}

	_, _ = fmt.Fprintln(writer, "    Waiting for FMC...")
	if err := waitForDeployment(ctx, "fleetmetadatacache", namespace, kubeconfigPath, 120*time.Second, writer); err != nil {
		return fmt.Errorf("fmc rollout failed: %w", err)
	}
	_, _ = fmt.Fprintln(writer, "    ✅ FMC ready")

	_, _ = fmt.Fprintln(writer, "✅ Fleet Core E2E infrastructure deployed (~388 MB)")
	return nil
}

// fleetGatewayHostPort maps a Kubernetes NodePort to the host port used by
// the isolated demo while leaving the in-cluster NodePort unchanged.
func fleetGatewayHostPort(nodePort int) int {
	return DemoHostPort(nodePort)
}

// WaitForFleetReady verifies the MCP Gateway (Kuadrant or EAIGW) is reachable
// via NodePort by performing an MCP initialize handshake, then a real
// authenticated tools/call using tokenFunc (the FMC lane's Keycloak-based
// token func in fleetmetadatacache_e2e.go).
// nodePort/toolPrefix select the gateway-specific NodePort (Kuadrant 31975 /
// EAIGW 31976 per DD-TEST-001) and loopback-cluster tool-name prefix
// (Kuadrant's MCPServerRegistration "loopback_cluster_" vs EAIGW's
// auto-generated "loopback-cluster__", Spike S18).
func WaitForFleetReady(ctx context.Context, tokenFunc func() (string, error), nodePort int, toolPrefix, kubeconfigPath string, writer io.Writer) error {
	_, _ = fmt.Fprintln(writer, "  ⏳ Verifying MCP Gateway reachability via NodePort...")

	gatewayURL := fmt.Sprintf("https://localhost:%d/mcp", nodePort)
	deadline := time.Now().Add(120 * time.Second)
	tlsTransport, err := NewTLSAwareTransport(kubeconfigPath)
	if err != nil {
		return fmt.Errorf("create MCP Gateway TLS transport: %w", err)
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: tlsTransport}

	initReq := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]interface{}{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]interface{}{},
			"clientInfo": map[string]string{
				"name":    "fleet-e2e-healthcheck",
				"version": "0.1",
			},
		},
	}
	body, _ := json.Marshal(initReq)

	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gatewayURL, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")

		resp, err := client.Do(req)
		if err == nil {
			// EAIGW's SecurityPolicy.oauth enforces auth on the entire MCPRoute,
			// including the `initialize` handshake (unlike Kuadrant's AuthPolicy,
			// which lets an unauthenticated `initialize` through) -- a 401 here
			// still proves the Gateway is up and the route has converged (Spike
			// S18); the authenticated tools/call probe below is the real
			// convergence check in both cases.
			if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusUnauthorized {
				_ = resp.Body.Close()
				_, _ = fmt.Fprintf(writer, "  ✅ MCP Gateway reachable (initialize → %d)\n", resp.StatusCode)
				return waitForAuthenticatedMCPGateway(ctx, tokenFunc, gatewayURL, toolPrefix, kubeconfigPath, writer)
			}
			_ = resp.Body.Close()
		}
		time.Sleep(3 * time.Second)
	}
	return fmt.Errorf("mcp gateway not responsive at %s after 120 seconds", gatewayURL)
}

// waitForAuthenticatedMCPGateway performs a real authenticated tools/call against
// the Kuadrant MCP Gateway to verify Kuadrant's AuthPolicy/Envoy config has fully
// converged -- not just that the gateway pod is Ready and answers a bare,
// unauthenticated `initialize` (see the check above).
//
// Issue #54 FMC E2E RCA: fleetmetadatacache's syncer failed every syncKind call
// with `unsupported content type ""` -- the modelcontextprotocol/go-sdk client's
// error for a response with no Content-Type header, the signature of an Envoy
// local-reply auth denial rather than a real backend response -- even though
// WaitForFleetReady's plain `initialize` probe had already succeeded. kube-mcp-server's
// own logs showed zero resources_list invocations reaching it, confirming the calls
// were rejected upstream at Kuadrant/Envoy. The dedicated fleetmetadatacache E2E lane
// reaches FMC's first sync tick far sooner than the "fleet" suite (which spends ~10
// extra minutes deploying 10+ other services first), exposing a readiness race that
// "fleet" was accidentally masking via its longer boot time.
//
// This probe mirrors the real call FMC's syncer makes (pkg/fleet/fmc/syncer.go):
// an OAuth2 client_credentials token via tokenFunc, then a tools/call against
// the "loopback-cluster" MCPServerRegistration created earlier in Phase 3.
func waitForAuthenticatedMCPGateway(ctx context.Context, tokenFunc func() (string, error), gatewayURL, toolPrefix, kubeconfigPath string, writer io.Writer) error {
	_, _ = fmt.Fprintln(writer, "  ⏳ Verifying authenticated tools/call succeeds (gateway AuthPolicy/SecurityPolicy convergence)...")

	// 180s (not the original 90s): PR #1755's CI run hit this exact timeout once
	// ("unsupported content type \"\"" -- Envoy local-reply, AuthPolicy not yet
	// converged) while an identical local run against the same CI-built images
	// converged well within 90s -- a CI-runner-resource-contention timing gap,
	// not a code defect, for the same reason DD-PLATFORM-008 gives fleet-aware
	// services a generous startupProbe budget instead of tightening a probe
	// that's occasionally-but-not-reliably fast enough.
	deadline := time.Now().Add(180 * time.Second)
	tlsTransport, err := NewTLSAwareTransport(kubeconfigPath)
	if err != nil {
		return fmt.Errorf("create MCP Gateway TLS transport: %w", err)
	}
	var lastErr error
	for time.Now().Before(deadline) {
		if err := probeAuthenticatedResourcesList(ctx, tokenFunc, gatewayURL, toolPrefix, tlsTransport); err != nil {
			lastErr = err
			time.Sleep(3 * time.Second)
			continue
		}
		_, _ = fmt.Fprintln(writer, "  ✅ Authenticated tools/call succeeded (gateway AuthPolicy/SecurityPolicy converged)")
		return nil
	}
	return fmt.Errorf("authenticated MCP tools/call did not succeed within 180s (gateway convergence failure): %w", lastErr)
}

// probeAuthenticatedResourcesList performs a single authenticated resources_list
// call against the loopback-cluster MCPServerRegistration, returning nil only on
// a genuinely successful (non-error) MCP response.
//
// Queries Pod across all namespaces (unfiltered) rather than mirroring FMC's
// actual kubernaut.ai/managed=true-filtered queries: this probe runs during
// infrastructure setup, before any test has labeled a resource, so a
// label-filtered query would legitimately return zero items. kube-mcp-server
// (with --list-output=yaml) omits structuredContent for empty result sets, and
// pkg/fleet/mcpclient.Client.List requires it -- an empty-but-successful result
// would otherwise be indistinguishable from an unconverged AuthPolicy here.
// Pod is always non-empty in a Kind cluster (kube-system's coredns/kube-proxy)
// and, unlike Node, is included in kube-mcp-server's bound "view" ClusterRole
// (the built-in "view" role does not grant list access to cluster-scoped Node
// resources -- confirmed by a prior run of this probe against Node, which
// failed with a clear RBAC "forbidden" error, not a convergence timeout).
func probeAuthenticatedResourcesList(ctx context.Context, tokenFunc func() (string, error), gatewayURL, toolPrefix string, baseTransport http.RoundTripper) error {
	token, err := tokenFunc()
	if err != nil {
		return fmt.Errorf("acquire IdP token: %w", err)
	}

	authClient := &http.Client{
		Timeout:   10 * time.Second,
		Transport: &bearerTokenTransport{token: token, base: baseTransport},
	}

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	mcpConn, err := mcpclient.New(ctx, gatewayURL,
		mcpclient.WithToolPrefix(toolPrefix),
		mcpclient.WithHTTPClient(authClient),
	)
	if err != nil {
		return fmt.Errorf("connect to MCP Gateway: %w", err)
	}
	defer func() { _ = mcpConn.Close() }()

	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "PodList"})
	if err := mcpConn.List(ctx, list); err != nil {
		return fmt.Errorf("authenticated resources_list call: %w", err)
	}
	if len(list.Items) == 0 {
		return fmt.Errorf("authenticated resources_list call: succeeded but returned zero Pods (unexpected)")
	}
	return nil
}

// bearerTokenTransport injects a static Authorization: Bearer header into every
// outbound request. Used for the short-lived readiness probe above, where a
// single fetched token is sufficient (unlike production's WithReloadableOAuth2Transport,
// which refreshes on expiry for a long-running process).
type bearerTokenTransport struct {
	token string
	base  http.RoundTripper
}

func (t *bearerTokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(cloned)
}

// OIDCPatchConfig configures the OIDC flags patchAPIServerForOIDCConfig
// inserts into the Kind node's static kube-apiserver manifest.
type OIDCPatchConfig struct {
	// IssuerURL must match the IdP's configured issuer exactly so the `iss`
	// claim in JWTs matches the API server's expected value.
	// e.g. "https://dex:5556/dex" or "https://keycloak:8443/realms/kubernaut-demo".
	IssuerURL string
	// ClientID must match a value present in the `aud` claim of tokens the
	// API server will see. For Dex (no token exchange) this is the caller's
	// own client ID; for Keycloak (with token exchange) this must be the
	// *exchanged* token's audience (e.g. "k8s-api"), not the original caller.
	ClientID string
	// UsernameClaim/UsernamePrefix select and namespace the K8s username.
	UsernameClaim  string
	UsernamePrefix string
	// GroupsClaim/GroupsPrefix are optional; leave both empty to omit
	// group-based RBAC entirely (e.g. Keycloak's exchanged identity is bound
	// directly by username, not by group).
	GroupsClaim  string
	GroupsPrefix string
}

// apiServerProcessFlagCheckCommand is the Phase-1 restart-wait predicate:
// the RUNNING kube-apiserver process must carry the flags this run requires.
// On a retained cluster the pre-restart process already carries
// --oidc-issuer-url and keeps answering readyz, so when a groups claim is
// requested it must also appear in the process command line before readiness
// is accepted — otherwise setup returns while the old flags are still active.
// grep -F matches the claim literally; single quotes keep it one shell word,
// with embedded quotes escaped so the value cannot terminate the word.
// The intermediate grep must not be -q: -q exits after the first match and
// truncates the pipe, losing later flags to SIGPIPE.
func apiServerProcessFlagCheckCommand(cfg OIDCPatchConfig) string {
	if cfg.GroupsClaim == "" {
		return "pgrep -a kube-apiserver | grep -q oidc-issuer-url"
	}
	escaped := strings.ReplaceAll(cfg.GroupsClaim, "'", `'\''`)
	return fmt.Sprintf("pgrep -a kube-apiserver | grep oidc-issuer-url | grep -qF -- --oidc-groups-claim='%s'", escaped)
}

// The static API-server restart can make host-facing readyz stable before
// kube-proxy repopulates the well-known in-cluster Service VIP. Keep this
// bounded, but allow the Kind control plane enough time to converge on CI.
const inClusterAPIServerReadinessTimeout = 3 * time.Minute

// patchAPIServerForOIDCConfig adds OIDC flags to the API server static pod
// manifest on the Kind node per the given OIDCPatchConfig, enabling the K8s
// API server to accept JWTs from the configured issuer.
//
// This must be called AFTER the issuer (Dex or Keycloak) is deployed and
// running (the API server performs OIDC discovery on restart, requiring the
// issuer to be reachable). The kubelet detects the manifest change and
// automatically restarts the API server pod.
//
// issuerServiceNamespace is where the issuer's Service (e.g. "keycloak")
// lives, used to resolve its ClusterIP for the hostNetwork static pod's
// hostAliases patch (see patchAPIServerPodHostsForIssuer) -- callers must
// pass whatever namespace ACTUALLY holds that Service, which can differ
// from the app namespace (the fleet DEMO entry point's idpNamespace) or
// even from cfg's own cluster context (SetupRemoteClusterForFMC's remote
// cluster resolves its *local* "keycloak" bridge Service, not the primary
// cluster's real one).
//
// Re-run requirement: this function is only invoked once, during initial
// provisioning. The oidc-ca.crt file it writes below IS durable across API
// server restarts (a real file on the node's persistent filesystem, unlike
// the hostAliases patch's target which is baked into the manifest for the
// same reason) -- but it is NOT automatically kept in sync if the issuer's
// signing CA is ever regenerated later (e.g. the authwebhook-tls Secret,
// see provisionInterServiceCA, being deleted and recreated outside this
// function's control). If that ever happens post-provisioning, re-invoke
// this function to refresh both the CA file and the hostAliases ClusterIP
// entry in one pass -- there is no drift-detection/auto-refresh mechanism.
func patchAPIServerForOIDCConfig(ctx context.Context, clusterName, kubeconfigPath string, cfg OIDCPatchConfig, issuerServiceNamespace string, writer io.Writer) error {
	_, _ = fmt.Fprintln(writer, "\n🔑 Patching API server for OIDC (fleet kube-mcp-server passthrough auth)...")
	nodeName := clusterName + "-control-plane"

	// Copy the inter-service CA to the Kind node so the API server can verify
	// the issuer's TLS certificate during OIDC discovery. Dex and Keycloak
	// leaf certs are both signed by the same inter-service CA (interservice_tls.go),
	// so this file is shared regardless of which issuer is configured.
	caPEMPath := InterServiceCAPath(kubeconfigPath)
	caPEM, err := os.ReadFile(caPEMPath)
	if err != nil {
		return fmt.Errorf("failed to read inter-service CA from %s: %w", caPEMPath, err)
	}
	if apiServerOIDCConfigurationIsCurrent(ctx, nodeName, kubeconfigPath, issuerServiceNamespace, cfg, caPEM) {
		_, _ = fmt.Fprintln(writer, "  ✅ Existing API server OIDC config and trust root already match; reusing retained cluster")
		if err := waitForInClusterAPIServer(ctx, nodeName, kubeconfigPath, inClusterAPIServerReadinessTimeout, writer); err != nil {
			return fmt.Errorf("in-cluster API server readiness failed: %w", err)
		}
		return nil
	}

	const nodeCAPath = "/etc/kubernetes/pki/oidc-ca.crt"
	writeCACmd := fmt.Sprintf("cat > %s << 'CAPEM'\n%sCAPEM", nodeCAPath, string(caPEM))
	cpCmd := exec.CommandContext(ctx, "podman", "exec", nodeName, "bash", "-c", writeCACmd)
	cpCmd.Stdout = writer
	cpCmd.Stderr = writer
	if err := cpCmd.Run(); err != nil {
		return fmt.Errorf("failed to write CA to Kind node at %s: %w", nodeCAPath, err)
	}
	_, _ = fmt.Fprintf(writer, "  CA certificate written to Kind node at %s\n", nodeCAPath)

	// Resolve the issuer Service while the API server is still stable, then
	// persist its host alias before restarting the static pod. A post-restart
	// lookup can race the API/RBAC cache and incorrectly report the bridged
	// Keycloak Service as missing on retained remote clusters.
	if err := patchAPIServerPodHostsForIssuer(ctx, nodeName, kubeconfigPath, cfg.IssuerURL, issuerServiceNamespace, writer); err != nil {
		return fmt.Errorf("failed to patch API server pod hosts for OIDC issuer resolution: %w", err)
	}

	// Values ending with ':' must be quoted in YAML (otherwise parsed as mapping keys)
	oidcFlags := []string{
		fmt.Sprintf(`"--oidc-username-prefix=%s"`, cfg.UsernamePrefix),
		fmt.Sprintf("--oidc-username-claim=%s", cfg.UsernameClaim),
		fmt.Sprintf("--oidc-client-id=%s", cfg.ClientID),
		fmt.Sprintf("--oidc-ca-file=%s", nodeCAPath),
		fmt.Sprintf(`"--oidc-issuer-url=%s"`, cfg.IssuerURL),
	}
	if cfg.GroupsClaim != "" {
		oidcFlags = append(oidcFlags,
			fmt.Sprintf(`"--oidc-groups-prefix=%s"`, cfg.GroupsPrefix),
			fmt.Sprintf("--oidc-groups-claim=%s", cfg.GroupsClaim),
		)
	}

	// Insert flags one at a time (reverse order) so they appear in correct order
	// after the anchor line. Each `sed -i` appends one line after --tls-private-key-file.
	manifest := "/etc/kubernetes/manifests/kube-apiserver.yaml"
	for _, flag := range oidcFlags {
		sedCmd := fmt.Sprintf(`sed -i '/--tls-private-key-file/a\    - %s' %s`, flag, manifest)
		cmd := exec.CommandContext(ctx, "podman", "exec", nodeName, "bash", "-c", sedCmd)
		cmd.Stdout = writer
		cmd.Stderr = writer
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("failed to insert %s: %w", flag, err)
		}
	}
	_, _ = fmt.Fprintln(writer, "  Manifest patched, waiting for API server restart...")

	// The kubelet detects the manifest change and restarts the API server.
	// It can take multiple restart cycles, so we wait for the OIDC flags to
	// appear in the running API server process, then confirm readyz stability.
	_, _ = fmt.Fprintln(writer, "  Waiting for API server to restart with OIDC flags...")

	deadline := time.Now().Add(120 * time.Second)

	// Phase 1: Wait until the OIDC flags appear in the running kube-apiserver process
	for time.Now().Before(deadline) {
		checkCmd := exec.CommandContext(ctx, "podman", "exec", nodeName, "bash", "-c",
			apiServerProcessFlagCheckCommand(cfg))
		if err := checkCmd.Run(); err == nil {
			_, _ = fmt.Fprintln(writer, "  OIDC flags detected in running API server process")
			break
		}
		time.Sleep(3 * time.Second)
	}

	// Phase 2: Wait for the new API server to become fully ready (5 consecutive readyz)
	consecutiveOK := 0
	for time.Now().Before(deadline) {
		checkCmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
			"get", "--raw", "/readyz")
		if err := checkCmd.Run(); err == nil {
			consecutiveOK++
			if consecutiveOK >= 5 {
				_, _ = fmt.Fprintln(writer, "  ✅ API server restarted with OIDC enabled (readyz stable)")
				if err := waitForInClusterAPIServer(ctx, nodeName, kubeconfigPath, inClusterAPIServerReadinessTimeout, writer); err != nil {
					return fmt.Errorf("in-cluster API server readiness failed: %w", err)
				}
				return nil
			}
		} else {
			consecutiveOK = 0
		}
		time.Sleep(3 * time.Second)
	}
	return fmt.Errorf("API server did not recover after OIDC patching within 120s")
}

// waitForInClusterAPIServer verifies the API server through the well-known
// kubernetes Service VIP, not only through the host-facing kubeconfig endpoint.
// The OIDC patch restarts the host-networked static pod; kube-proxy's Service
// path can remain briefly unavailable after /readyz is stable. Pods such as
// Envoy Gateway's Helm certgen hook use this Service path and would otherwise
// fail with a misleading connection-refused error.
func waitForInClusterAPIServer(ctx context.Context, nodeName, kubeconfigPath string, timeout time.Duration, writer io.Writer) error {
	serviceIPOutput, err := runBoundedFleetCommand(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
		"get", "service", "kubernetes", "-n", "default", "-o", "jsonpath={.spec.clusterIP}")
	if err != nil {
		return fmt.Errorf("failed to resolve Kubernetes Service ClusterIP: %w: %s", err, serviceIPOutput)
	}
	serviceIP, err := buildInClusterAPIServerProbeCommand(serviceIPOutput)
	if err != nil {
		return fmt.Errorf("failed to build in-cluster API server probe: %w", err)
	}

	_, _ = fmt.Fprintf(writer, "  Waiting for in-cluster Kubernetes Service readiness (%s)...\n", strings.TrimSpace(serviceIPOutput))
	deadline := time.Now().Add(timeout)
	diagnosticParent, stopDiagnostics := context.WithDeadline(ctx, deadline)
	var lastErr error
	var diagnostics <-chan string
	defer func() {
		// Never wait past successful readiness or the original gate deadline
		// for a secondary command. WaitDelay bounds executor pipe teardown.
		stopDiagnostics()
		if diagnostics == nil {
			return
		}
		// Only this goroutine writes to writer. Snapshot collection is bounded
		// and runs concurrently with the original probe/cadence, not instead of it.
		snapshot := <-diagnostics
		_, _ = fmt.Fprintln(writer, snapshot)
		if !regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`).MatchString(nodeName) {
			_, _ = fmt.Fprintln(writer, "diagnostic artifact not saved: invalid owned node name")
			return
		}
		artifactDir := filepath.Join(os.TempDir(), "kubernaut-must-gather", "fleet-api", nodeName)
		if err := os.MkdirAll(artifactDir, 0755); err != nil {
			_, _ = fmt.Fprintf(writer, "diagnostic artifact directory failed (primary readiness error preserved): %v\n", err)
			return
		}
		path := filepath.Join(artifactDir, "service-path-"+time.Now().UTC().Format("20060102T150405.000000000Z")+".log")
		if err := os.WriteFile(path, []byte(snapshot), 0600); err != nil {
			_, _ = fmt.Fprintf(writer, "diagnostic artifact write failed (primary readiness error preserved): %v\n", err)
		}
	}()
	attempt := 0
	for time.Now().Before(deadline) {
		attempt++
		started := time.Now().UTC()
		probeBudget := min(5*time.Second, time.Until(deadline))
		probeCtx, cancel := context.WithTimeout(ctx, probeBudget)
		probeOutput, probeErr := runBoundedFleetCommand(probeCtx, "podman", "exec", nodeName, "bash", "-c", serviceIP)
		probeContextErr := probeCtx.Err()
		cancel()
		probeRecord := fmt.Sprintf("  VIP attempt=%d start=%s elapsed=%s node=%s command=%s error=%v context=%v output=%q\n",
			attempt, started.Format(time.RFC3339Nano), time.Since(started), nodeName, serviceIP, probeErr, probeContextErr, probeOutput)
		_, _ = fmt.Fprint(writer, probeRecord)
		if probeErr == nil {
			_, _ = fmt.Fprintln(writer, "  ✅ In-cluster Kubernetes Service is accepting connections")
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("in-cluster Kubernetes Service probe canceled: %w", ctx.Err())
		}
		lastErr = fmt.Errorf("command %q on owned node %s: %w: %s", serviceIP, nodeName, probeErr, probeOutput)
		if diagnostics == nil {
			result := make(chan string, 1)
			diagnostics = result
			go func() {
				diagnosticCtx, diagnosticCancel := context.WithTimeout(diagnosticParent, 10*time.Second)
				defer diagnosticCancel()
				// Preserve the already-observed failure even when secondary
				// commands are canceled before they can run.
				result <- "First-failure authoritative probe:\n" + probeRecord + collectFleetServicePathDiagnostics(diagnosticCtx, nodeName, kubeconfigPath, serviceIP)
			}()
		}
		retryDelay := min(2*time.Second, time.Until(deadline))
		timer := time.NewTimer(max(0, retryDelay))
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("in-cluster Kubernetes Service probe canceled: %w", ctx.Err())
		case <-timer.C:
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("probe did not run")
	}
	return fmt.Errorf("in-cluster Kubernetes Service did not accept connections within %v: %w", timeout, lastErr)
}

// boundedFleetOutput caps allocation as bytes arrive, rather than truncating
// an already-unbounded CombinedOutput buffer after a child exits.
type boundedFleetOutput struct {
	data      []byte
	truncated bool
}

func (b *boundedFleetOutput) Write(p []byte) (int, error) {
	remaining := max(0, 8192-len(b.data))
	b.data = append(b.data, p[:min(len(p), remaining)]...)
	b.truncated = b.truncated || len(p) > remaining
	return len(p), nil
}

// sanitizedText also caps redaction expansion, not just the child bytes read.
func (b *boundedFleetOutput) sanitizedText(token string) string {
	text := string(b.data)
	if token != "" {
		text = strings.ReplaceAll(text, token, "[REDACTED]")
	}
	text = regexp.MustCompile(`(?i)(bearer[\t ]+)[A-Za-z0-9._-]+`).ReplaceAllString(text, "${1}[REDACTED]")
	if len(text) > 8192 {
		text = text[:8192]
		b.truncated = true
	}
	if b.truncated {
		text += " [truncated at 8192 bytes]"
	}
	return text
}

func runBoundedFleetCommand(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	var output boundedFleetOutput
	cmd.Stdout, cmd.Stderr = &output, &output
	cmd.WaitDelay = 250 * time.Millisecond
	err := cmd.Run()
	// Diagnostic children can echo auth headers in errors/logs. Keep common
	// bearer credential forms out of both the primary error and durable bundle.
	text := output.sanitizedText("")
	if ctx.Err() != nil {
		return text, fmt.Errorf("fleet executor canceled: %w", errors.Join(ctx.Err(), err))
	}
	return text, err
}

// CheckFleetResourceScope establishes the fixture's real FMC eligibility before
// an organic alert can fire (BR-INTEGRATION-054/065, BR-SCOPE-002).
// It only reads FMC's existing Service, never seeds its cache or posts a signal.
// The owned Kind node already trusts the inter-service CA for fleet OIDC.
func CheckFleetResourceScope(ctx context.Context, nodeName, kubeconfigPath, namespace, token string, resource scope.ResourceIdentity) (bool, error) {
	if err := validateFleetScopeProbe(nodeName, namespace, token, resource); err != nil {
		return false, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	serviceIP, err := runBoundedFleetCommand(probeCtx, "kubectl", "--kubeconfig", kubeconfigPath,
		"get", "service", "fleetmetadatacache-service", "-n", namespace, "-o", "jsonpath={.spec.clusterIP}")
	if err != nil {
		return false, fmt.Errorf("fmc scope service lookup: %w: %s", err, serviceIP)
	}
	ip := net.ParseIP(strings.TrimSpace(serviceIP))
	if ip == nil || ip.To4() == nil {
		return false, fmt.Errorf("fmc scope service has no valid IPv4 address")
	}
	params := make(url.Values, 6)
	params.Set("cluster", resource.ClusterID)
	params.Set("group", resource.Group)
	params.Set("version", resource.Version)
	params.Set("kind", resource.Kind)
	params.Set("namespace", resource.Namespace)
	params.Set("name", resource.Name)
	authority := "fleetmetadatacache-service." + namespace + ".svc.cluster.local"
	endpoint := "https://" + authority + ":8080" + fmc.ScopeCheckPath + "?" + params.Encode()
	cmd := exec.CommandContext(probeCtx, "podman", "exec", "-i", nodeName, "curl",
		"--silent", "--show-error", "--fail-with-body", "--max-time", "5", "--noproxy", "*",
		"--cacert", "/etc/kubernetes/pki/oidc-ca.crt",
		"--resolve", authority+":8080:"+ip.To4().String(), "--header", "@-", endpoint)
	cmd.Stdin = strings.NewReader("Authorization: Bearer " + token + "\n")
	var output boundedFleetOutput
	cmd.Stdout, cmd.Stderr = &output, &output
	cmd.WaitDelay = 250 * time.Millisecond
	err = cmd.Run()
	text := output.sanitizedText(token)
	if probeCtx.Err() != nil {
		return false, fmt.Errorf("fmc scope probe canceled: %w: %s", errors.Join(probeCtx.Err(), err), text)
	}
	if err != nil {
		return false, fmt.Errorf("fmc scope probe failed: %w: %s", err, text)
	}
	if output.truncated {
		return false, fmt.Errorf("fmc scope response exceeded its byte limit: %s", text)
	}
	response, err := fmc.DecodeScopeResponse(strings.NewReader(text))
	if err != nil {
		return false, fmt.Errorf("decode fmc scope response: %w: %s", err, text)
	}
	if err := response.Validate(); err != nil {
		return false, err
	}
	if response.State != scope.ScopeVerifiedManaged && response.State != scope.ScopeVerifiedUnmanaged {
		return false, fmt.Errorf("fmc scope response is unavailable")
	}
	return response.State == scope.ScopeVerifiedManaged, nil
}

func validateFleetScopeProbe(nodeName, namespace, token string, resource scope.ResourceIdentity) error {
	if nodeName == "" || namespace == "" || token == "" || strings.ContainsAny(token, "\r\n") {
		return fmt.Errorf("fmc scope probe requires an owned node, namespace and single-line token")
	}
	if resource.ClusterID == "" || resource.Kind == "" || resource.Name == "" {
		return fmt.Errorf("fmc scope probe requires cluster, kind and name")
	}
	return nil
}

func collectFleetServicePathDiagnostics(ctx context.Context, nodeName, kubeconfigPath, vipCommand string) string {
	var evidence strings.Builder
	fmt.Fprintf(&evidence, "Fleet Service-path diagnostic snapshot start=%s owned_node=%s (direct success is diagnostic only)\n", time.Now().UTC().Format(time.RFC3339Nano), nodeName)
	query := func(label string, args ...string) string {
		started := time.Now().UTC()
		output, err := runBoundedFleetCommand(ctx, args...)
		fmt.Fprintf(&evidence, "%s start=%s elapsed=%s command=%q error=%v context=%v output=%q\n",
			label, started.Format(time.RFC3339Nano), time.Since(started), args, err, ctx.Err(), output)
		return output
	}
	query("failure-time VIP", "podman", "exec", nodeName, "bash", "-c", vipCommand)
	// EndpointSlice is already part of this diagnostic contract. Avoid the
	// deprecated Endpoints API, whose warning can contaminate a parsed address.
	backend := strings.TrimSpace(query("direct backend endpoint", "kubectl", "--kubeconfig", kubeconfigPath,
		"get", "endpointslices", "-n", "default", "-l", "kubernetes.io/service-name=kubernetes", "-o", "jsonpath={.items[0].endpoints[0].addresses[0]}:{.items[0].ports[0].port}"))
	ipText, portText, err := net.SplitHostPort(backend)
	port, portErr := strconv.Atoi(portText)
	ip := net.ParseIP(ipText)
	if err == nil && portErr == nil && ip != nil && ip.To4() != nil && port > 0 && port <= 65535 {
		query("direct backend (diagnostic only)", "podman", "exec", nodeName, "bash", "-c",
			fmt.Sprintf("exec 3<>/dev/tcp/%s/%d", ip.To4().String(), port))
	} else {
		fmt.Fprintln(&evidence, "direct backend diagnostic unavailable: invalid or missing endpoint")
	}
	// Deliberately select networking/status fields, never raw kubeconfigs,
	// Secrets, static-pod manifests or unrelated clusters/host namespaces.
	for _, command := range []struct {
		label string
		args  []string
	}{
		{"kubernetes Service", []string{"get", "service", "kubernetes", "-n", "default", "-o", "jsonpath={.spec}"}},
		{"kubernetes EndpointSlices", []string{"get", "endpointslices", "-n", "default", "-l", "kubernetes.io/service-name=kubernetes", "-o", "jsonpath={range .items[*]}{.endpoints}{.ports}{end}"}},
		{"API server status", []string{"get", "pods", "-n", "kube-system", "-l", "component=kube-apiserver", "-o", "wide"}},
		{"API server log", []string{"logs", "-n", "kube-system", "-l", "component=kube-apiserver", "--tail=80", "--since=2m", "--timestamps=true"}},
		{"kube-proxy log", []string{"logs", "-n", "kube-system", "-l", "k8s-app=kube-proxy", "--tail=120", "--since=2m", "--timestamps=true"}},
		{"kube-proxy config", []string{"get", "configmap", "kube-proxy", "-n", "kube-system", "-o", "jsonpath={.data.config\\.conf}"}},
	} {
		query(command.label, append([]string{"kubectl", "--kubeconfig", kubeconfigPath}, command.args...)...)
	}
	for _, command := range []string{"ip -4 route", "iptables-save -t nat", "nft list ruleset"} {
		query("owned node routing", "podman", "exec", nodeName, "bash", "-c", command)
	}
	fmt.Fprintf(&evidence, "snapshot finished=%s context=%v\n", time.Now().UTC().Format(time.RFC3339Nano), ctx.Err())
	return evidence.String()
}

// buildInClusterAPIServerProbeCommand validates the Service ClusterIP before
// embedding it in the node-side bash TCP probe. The address comes from the
// Kubernetes API, but validation keeps this shell command constrained to an
// IPv4 literal and prevents accidental command injection if a test fixture is
// ever changed to provide the value from another source.
func buildInClusterAPIServerProbeCommand(serviceIP string) (string, error) {
	ip := net.ParseIP(strings.TrimSpace(serviceIP))
	if ip == nil || ip.To4() == nil {
		return "", fmt.Errorf("invalid Kubernetes Service IPv4 address %q", strings.TrimSpace(serviceIP))
	}
	return fmt.Sprintf("exec 3<>/dev/tcp/%s/443", ip.To4().String()), nil
}

// apiServerOIDCConfigurationIsCurrent is the retry-safe fast path for a
// retained Kind cluster. Reapplying the same OIDC flags restarts kube-apiserver
// while its RBAC caches warm; the restart also risks racing the later
// in-cluster Service lookup. Skip the patch only when the issuer flags, stable
// Service ClusterIP host alias, and node-side CA all match this run.
func apiServerOIDCConfigurationIsCurrent(ctx context.Context, nodeName, kubeconfigPath, issuerServiceNamespace string, cfg OIDCPatchConfig, caPEM []byte) bool {
	issuer, err := url.Parse(cfg.IssuerURL)
	if err != nil || issuer.Hostname() == "" {
		return false
	}

	serviceIPCmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
		"get", "svc", issuer.Hostname(), "-n", issuerServiceNamespace, "-o", "jsonpath={.spec.clusterIP}")
	serviceIPOutput, err := serviceIPCmd.Output()
	if err != nil {
		return false
	}
	serviceIP := strings.TrimSpace(string(serviceIPOutput))
	if serviceIP == "" {
		return false
	}

	const manifestPath = "/etc/kubernetes/manifests/kube-apiserver.yaml"
	manifestCmd := exec.CommandContext(ctx, "podman", "exec", nodeName, "cat", manifestPath)
	manifest, err := manifestCmd.Output()
	if err != nil || !apiServerOIDCManifestMatches(string(manifest), cfg, issuer.Hostname(), serviceIP) {
		return false
	}

	const nodeCAPath = "/etc/kubernetes/pki/oidc-ca.crt"
	nodeCACmd := exec.CommandContext(ctx, "podman", "exec", nodeName, "cat", nodeCAPath)
	nodeCA, err := nodeCACmd.Output()
	return err == nil && bytes.Equal(bytes.TrimSpace(nodeCA), bytes.TrimSpace(caPEM))
}

// apiServerOIDCManifestMatches reports whether the static pod manifest carries
// the complete OIDC configuration and current issuer Service host alias.
func apiServerOIDCManifestMatches(manifest string, cfg OIDCPatchConfig, issuerHost, serviceIP string) bool {
	requiredFlags := []string{
		"--oidc-username-prefix=" + cfg.UsernamePrefix,
		"--oidc-username-claim=" + cfg.UsernameClaim,
		"--oidc-client-id=" + cfg.ClientID,
		"--oidc-ca-file=/etc/kubernetes/pki/oidc-ca.crt",
		"--oidc-issuer-url=" + cfg.IssuerURL,
	}
	if cfg.GroupsClaim != "" {
		requiredFlags = append(requiredFlags,
			"--oidc-groups-prefix="+cfg.GroupsPrefix,
			"--oidc-groups-claim="+cfg.GroupsClaim)
	}
	for _, flag := range requiredFlags {
		if !strings.Contains(manifest, flag) {
			return false
		}
	}

	hostAlias := fmt.Sprintf("  hostAliases:\n  - ip: %q\n    hostnames:\n    - %q", serviceIP, issuerHost)
	return strings.Contains(manifest, hostAlias)
}

// patchAPIServerPodHostsForIssuer resolves the OIDC issuer URL's hostname to
// its in-cluster Service ClusterIP and declares it as a hostAliases entry in
// the kube-apiserver static pod manifest, so the API server's OIDC
// discovery/JWKS HTTP client can resolve the issuer without relying on
// CoreDNS (unreachable from the hostNetwork static pod -- see the call
// site's doc comment). No-op if the issuer URL has no hostname (e.g.
// malformed).
//
// Issue found live 2026-08-30 (fleet demo Keycloak idp-namespace migration):
// an earlier version of this function appended the entry directly to
// kubelet's per-pod-UID hosts file (/var/lib/kubelet/pods/<uid>/etc-hosts)
// instead of the manifest. That file is NOT durable -- kubelet regenerates
// it from scratch (no custom entries) whenever it actually recreates the
// container, which happens for reasons entirely outside this function's
// control (node reboot, OOM kill, a manual restart during live debugging).
// The migration's Keycloak Service got a new ClusterIP, but the *previous*
// entry (from initial provisioning) kept silently working until the next
// unrelated container restart wiped it, at which point OIDC/JWKS resolution
// failed with an opaque connection timeout instead of a clear "stale config"
// signal. hostAliases is part of the Pod's declared spec, so kubelet bakes
// it into the generated hosts file on EVERY (re)creation -- durable across
// any future restart, not just the one immediately following this call.
//
// serviceNamespace is where the issuer's Service actually lives -- passed
// through from patchAPIServerForOIDCConfig's caller, not assumed to be
// kubernautSystem (that assumption broke once kube-mcp-server's remote
// bridge Service moved to mcp-system; see this function's callers for the
// namespace each one actually needs).
func patchAPIServerPodHostsForIssuer(ctx context.Context, nodeName, kubeconfigPath, issuerURL, serviceNamespace string, writer io.Writer) error {
	u, err := url.Parse(issuerURL)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("failed to parse issuer hostname from %q: %w", issuerURL, err)
	}
	host := u.Hostname()

	// Retry: immediately after the API server static pod restarts (to pick
	// up the OIDC flags), there is a brief window where the freshly-started
	// process serves requests but its RBAC authorizer cache has not yet
	// synced ClusterRoleBindings from etcd, so even kubernetes-admin
	// (group kubeadm:cluster-admins) can transiently get a Forbidden on an
	// ordinary read. This resolves within a few seconds without any
	// intervention, so poll instead of failing on the first attempt.
	var clusterIP string
	svcDeadline := time.Now().Add(30 * time.Second)
	var svcErr error
	for time.Now().Before(svcDeadline) {
		svcIPCmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
			"get", "svc", host, "-n", serviceNamespace, "-o", "jsonpath={.spec.clusterIP}")
		svcIPOut, err := svcIPCmd.Output()
		clusterIP = strings.TrimSpace(string(svcIPOut))
		if err == nil && clusterIP != "" {
			svcErr = nil
			break
		}
		svcErr = err
		clusterIP = ""
		time.Sleep(2 * time.Second)
	}
	if clusterIP == "" {
		return fmt.Errorf("failed to resolve ClusterIP for issuer service %q: %w", host, svcErr)
	}

	manifest := "/etc/kubernetes/manifests/kube-apiserver.yaml"

	// Idempotent: drop any hostAliases block this function previously wrote
	// (e.g. a re-run after the issuer Service's ClusterIP changed) before
	// inserting the current one, so re-invoking always converges on the
	// live ClusterIP instead of accumulating stale/duplicate entries.
	// kubeadm never generates hostAliases on its own, so any such block
	// present is guaranteed to be ours.
	removeScript := `/^  hostAliases:/,/^  containers:/{/^  containers:/!d}`
	rmCmd := exec.CommandContext(ctx, "podman", "exec", nodeName, "sed", "-i", removeScript, manifest)
	rmCmd.Stdout = writer
	rmCmd.Stderr = writer
	if err := rmCmd.Run(); err != nil {
		return fmt.Errorf("failed to remove any stale hostAliases block from %s: %w", manifest, err)
	}

	// Multi-line GNU/BSD sed insert syntax: each line but the last ends in
	// a literal trailing backslash. Passed as a single exec arg (no shell
	// involved), so no additional quoting is needed for the embedded
	// newlines.
	insertScript := fmt.Sprintf("/^  containers:/i\\\n  hostAliases:\\\n  - ip: %q\\\n    hostnames:\\\n    - %q", clusterIP, host)
	insCmd := exec.CommandContext(ctx, "podman", "exec", nodeName, "sed", "-i", insertScript, manifest)
	insCmd.Stdout = writer
	insCmd.Stderr = writer
	if err := insCmd.Run(); err != nil {
		return fmt.Errorf("failed to insert hostAliases entry for %q -> %q into %s: %w", host, clusterIP, manifest, err)
	}
	_, _ = fmt.Fprintf(writer, "  Patched API server manifest hostAliases: %s -> %s (durable across restarts)\n", host, clusterIP)
	return nil
}

// ── Helpers ─────────────────────────────────────────────────────────────

// runKubectl executes `kubectl --kubeconfig <path> <args...>`.
func runKubectl(ctx context.Context, kubeconfigPath string, writer io.Writer, args ...string) error {
	fullArgs := append([]string{"--kubeconfig", kubeconfigPath}, args...)
	cmd := exec.CommandContext(ctx, "kubectl", fullArgs...)
	cmd.Stdout = writer
	cmd.Stderr = writer
	return cmd.Run()
}

// kubectlApplyManifest applies an inline YAML manifest via stdin.
func kubectlApplyManifest(ctx context.Context, kubeconfigPath string, writer io.Writer, manifest string) error {
	cmd := exec.CommandContext(ctx, "kubectl", "apply", "--kubeconfig", kubeconfigPath, "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	cmd.Stdout = writer
	cmd.Stderr = writer
	return cmd.Run()
}

// kubectlAuthReconcileManifest applies RBAC manifests with `kubectl auth
// reconcile` instead of `apply`: unlike apply, it replaces objects whose
// immutable fields changed (notably ClusterRoleBinding.roleRef), which is
// required when a manifest's role references are renamed across revisions.
// Callers that own every rule/subject of the reconciled objects pass
// --remove-extra-permissions/--remove-extra-subjects so a re-run also drops
// grants the manifest no longer lists; shared or externally-augmented
// objects must NOT prune.
func kubectlAuthReconcileManifest(ctx context.Context, kubeconfigPath string, writer io.Writer, manifest string, extraArgs ...string) error {
	args := []string{"auth", "reconcile", "--kubeconfig", kubeconfigPath, "-f", "-"}
	args = append(args, extraArgs...)
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.Stdin = strings.NewReader(manifest)
	cmd.Stdout = writer
	cmd.Stderr = writer
	return cmd.Run()
}

// runHelmTemplateApply renders a Helm chart and pipes the output to kubectl apply.
// Helm is used purely as a YAML renderer -- no Helm release is created.
func runHelmTemplateApply(ctx context.Context, kubeconfigPath string, writer io.Writer, releaseName, chart, namespace string, extraArgs ...string) error {
	return runHelmTemplateApplyWithKubectlArgs(ctx, kubeconfigPath, writer, releaseName, chart, namespace, nil, extraArgs...)
}

// runHelmTemplateApplyWithKubectlArgs is the argument-safe variant of
// runHelmTemplateApply. Version overrides come from the demo CLI, so they must
// be passed as exec arguments rather than interpolated into a shell pipeline.
func runHelmTemplateApplyWithKubectlArgs(ctx context.Context, kubeconfigPath string, writer io.Writer, releaseName, chart, namespace string, kubectlExtraArgs []string, extraArgs ...string) error {
	helmArgs := []string{"template", releaseName, chart, "-n", namespace}
	helmArgs = append(helmArgs, extraArgs...)
	// Local chart artifacts are used by isolated qualification namespaces that
	// intentionally have no registry/GitHub DNS. Render them completely before
	// applying so a short-lived kubectl admission/readiness response cannot
	// close Helm's stdout pipe and turn a valid render into "no objects".
	if filepath.IsAbs(chart) {
		var helmStderr bytes.Buffer
		helmCmd := exec.CommandContext(ctx, "helm", helmArgs...)
		helmCmd.Stderr = &helmStderr
		helmOutput, renderErr := helmCmd.Output()
		if renderErr != nil {
			_, _ = writer.Write(helmStderr.Bytes())
			return fmt.Errorf("helm template failed: %w", renderErr)
		}
		kubectlArgs := append([]string{"apply", "--kubeconfig", kubeconfigPath}, kubectlExtraArgs...)
		kubectlArgs = append(kubectlArgs, "-f", "-")
		kubectlCmd := exec.CommandContext(ctx, "kubectl", kubectlArgs...)
		kubectlCmd.Stdin = bytes.NewReader(helmOutput)
		kubectlCmd.Stdout = writer
		kubectlCmd.Stderr = writer
		if err := kubectlCmd.Run(); err != nil {
			return fmt.Errorf("kubectl apply failed: %w", err)
		}
		return nil
	}
	helmCtx, cancelHelm := context.WithCancel(ctx)
	defer cancelHelm()
	helmCmd := exec.CommandContext(helmCtx, "helm", helmArgs...)
	helmCmd.Stderr = writer
	helmOutput, err := helmCmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("create helm output pipe: %w", err)
	}

	kubectlArgs := append([]string{"apply", "--kubeconfig", kubeconfigPath}, kubectlExtraArgs...)
	kubectlArgs = append(kubectlArgs, "-f", "-")
	kubectlCmd := exec.CommandContext(ctx, "kubectl", kubectlArgs...)
	kubectlCmd.Stdin = helmOutput
	kubectlCmd.Stdout = writer
	kubectlCmd.Stderr = writer

	if err := helmCmd.Start(); err != nil {
		return fmt.Errorf("start helm template: %w", err)
	}
	if err := kubectlCmd.Start(); err != nil {
		cleanupHelmAfterKubectlFailure(helmCmd, helmOutput, cancelHelm, writer)
		return fmt.Errorf("start kubectl apply: %w", err)
	}

	kubectlErr := kubectlCmd.Wait()
	if kubectlErr != nil {
		cleanupHelmAfterKubectlFailure(helmCmd, helmOutput, cancelHelm, writer)
		return fmt.Errorf("kubectl apply failed: %w", kubectlErr)
	}
	helmErr := helmCmd.Wait()
	if helmErr != nil {
		return fmt.Errorf("helm template failed: %w", helmErr)
	}
	return nil
}

func cleanupHelmAfterKubectlFailure(helmCmd *exec.Cmd, helmOutput io.Closer, cancelHelm context.CancelFunc, writer io.Writer) {
	if err := helmOutput.Close(); err != nil {
		_, _ = fmt.Fprintf(writer, "warning: close helm output after kubectl failure: %v\n", err)
	}
	cancelHelm()
	if helmCmd.Process != nil {
		if err := helmCmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			_, _ = fmt.Fprintf(writer, "warning: stop helm after kubectl failure: %v\n", err)
		}
	}
	waitResult := make(chan error, 1)
	go func() { waitResult <- helmCmd.Wait() }()
	select {
	case err := <-waitResult:
		if err != nil && !errors.Is(err, os.ErrProcessDone) {
			_, _ = fmt.Fprintf(writer, "warning: reap helm after kubectl failure: %v\n", err)
		}
	case <-time.After(10 * time.Second):
		_, _ = fmt.Fprintln(writer, "warning: timed out reaping helm after kubectl failure")
	}
}

// runHelmUpgradeInstall runs a real `helm upgrade --install` (as opposed to
// runHelmTemplateApply's render-only approach) -- required for the EAIGW
// Helm charts, which rely on Helm-native install ordering/CRD handling
// (Spike S18) rather than being safe to just template-and-apply.
func runHelmUpgradeInstall(ctx context.Context, kubeconfigPath string, writer io.Writer, releaseName, chart, namespace string, extraArgs ...string) error {
	args := append([]string{
		"upgrade", "--install", releaseName, chart,
		"--kubeconfig", kubeconfigPath,
		"-n", namespace, "--create-namespace",
	}, extraArgs...)
	cmd := exec.CommandContext(ctx, "helm", args...)
	cmd.Stdout = writer
	cmd.Stderr = writer
	return cmd.Run()
}

// waitForLabeledService polls until exactly one Service matching the given
// label selector exists in namespace, returning its name. Used to discover
// Envoy Gateway's hash-suffixed generated Service
// (envoy-<gw-namespace>-<gw-name>-<8-char-hash>), which cannot be predicted
// ahead of time (Spike S18 mini-spike finding).
func waitForLabeledService(ctx context.Context, kubeconfigPath, namespace, labelSelector string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		cmd := exec.CommandContext(ctx, "kubectl", "get", "service",
			"-n", namespace, "--kubeconfig", kubeconfigPath,
			"-l", labelSelector, "-o", "jsonpath={.items[0].metadata.name}")
		var out strings.Builder
		cmd.Stdout = &out
		if err := cmd.Run(); err == nil && out.String() != "" {
			return out.String(), nil
		}
		time.Sleep(3 * time.Second)
	}
	return "", fmt.Errorf("no service matching label %q found in %s within %v", labelSelector, namespace, timeout)
}

// waitForDeployment polls until a deployment exists and then waits for rollout.
func waitForDeployment(ctx context.Context, name, namespace, kubeconfigPath string, timeout time.Duration, writer io.Writer) error {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		check := exec.CommandContext(ctx, "kubectl", "get", "deployment", name,
			"-n", namespace, "--kubeconfig", kubeconfigPath,
			"-o", "name")
		if check.Run() == nil {
			break
		}
		time.Sleep(5 * time.Second)
	}

	remaining := time.Until(deadline)
	if remaining <= 0 {
		return fmt.Errorf("deployment %s/%s not found within %v", namespace, name, timeout)
	}

	rollout := exec.CommandContext(ctx, "kubectl", "rollout", "status",
		fmt.Sprintf("deployment/%s", name),
		"-n", namespace,
		"--kubeconfig", kubeconfigPath,
		fmt.Sprintf("--timeout=%ds", int(remaining.Seconds())))
	rollout.Stdout = writer
	rollout.Stderr = writer
	return rollout.Run()
}

// waitForResource polls until a Kubernetes resource exists.
func waitForResource(ctx context.Context, kubeconfigPath, kind, name, namespace string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		check := exec.CommandContext(ctx, "kubectl", "get", kind, name,
			"-n", namespace, "--kubeconfig", kubeconfigPath,
			"-o", "name")
		if check.Run() == nil {
			return nil
		}
		time.Sleep(3 * time.Second)
	}
	return fmt.Errorf("%s %s/%s not found within %v", kind, namespace, name, timeout)
}
