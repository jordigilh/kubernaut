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
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Operator-backed FullPipeline support (Issue #2492).
//
// This file contains only shared test infrastructure that is still needed
// around the operator-managed application: dependency/Fleet fixtures, TLS
// material for external test IdPs, API Frontend RBAC, and the test-owned
// migration image. The application is deployed exclusively by the pinned
// operator bootstrap chart plus the user-owned Kubernaut CR.

// ensureDBMigrateImage builds (or reuses a CI-prebuilt artifact for) the
// db-migrate image used by the operator's migration workload.
//
// db-migrate is NOT one of the fullPipelineImageConfigs/buildFullPipelineImages
// app images -- it's a standalone infra image built from its own Dockerfile
// (mirrors CI's build-infra-images matrix job, alongside mock-llm), never
// built by the Go-native harness before Issue #1737 because migrations used
// to run via direct SQL exec (test/infrastructure/migrations.go), not this
// containerized goose job. Missing this image left the migration Job stuck
// in Init:ImagePullBackOff (confirmed during Issue #1737 validation), which
// in turn left DataStorage permanently crash-looping (no tables ever created).
func ensureDBMigrateImage(ctx context.Context, sharedTag string, writer io.Writer) (string, error) {
	dst := fmt.Sprintf("localhost/db-migrate:%s", sharedTag)

	if src, ok := resolvePrebuiltCIArtifact(ctx, "db-migrate", writer); ok {
		cmd := exec.CommandContext(ctx, "podman", "tag", src, dst)
		cmd.Stdout = writer
		cmd.Stderr = writer
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("failed to retag db-migrate CI artifact (%s -> %s): %w", src, dst, err)
		}
		return dst, nil
	}
	if registry := strings.TrimSpace(os.Getenv("IMAGE_REGISTRY")); registry != "" {
		if tag := strings.TrimSpace(os.Getenv("IMAGE_TAG")); tag != "" {
			image := fmt.Sprintf("%s/db-migrate:%s", strings.TrimRight(registry, "/"), tag)
			_, _ = fmt.Fprintf(writer, "  📦 Using published db-migrate operand %s (no local build)\n", image)
			return image, nil
		}
	}

	_, _ = fmt.Fprintln(writer, "  🔨 Building db-migrate image (docker/db-migrate.Dockerfile, infra image not covered by buildFullPipelineImages)...")
	projectRoot := getProjectRoot()
	cmd := exec.CommandContext(ctx, "podman", "build",
		"-t", dst,
		"-f", filepath.Join(projectRoot, "docker", "db-migrate.Dockerfile"),
		projectRoot,
	)
	cmd.Stdout = writer
	cmd.Stderr = writer
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("failed to build db-migrate image: %w", err)
	}
	_, _ = fmt.Fprintf(writer, "  ✅ db-migrate → %s\n", dst)
	return dst, nil
}

// loadOperatorCAFromAuthwebhookTLS extracts the CA certificate + private key that
// the operator's tls-cert-gen pre-install hook embeds in authwebhook-tls
// (ca.crt/ca.key, base64) so downstream consumers can mint additional leaf
// certs signed by the SAME CA without regenerating it.
func loadOperatorCAFromAuthwebhookTLS(ctx context.Context, kubeconfigPath, namespace string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	getField := func(field string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath, "-n", namespace,
			"get", "secret", "authwebhook-tls", "-o", fmt.Sprintf("jsonpath={.data.%s}", field))
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("failed to read authwebhook-tls %s: %w", field, err)
		}
		decoded, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(out)))
		if decErr != nil {
			return nil, fmt.Errorf("failed to base64-decode authwebhook-tls %s: %w", field, decErr)
		}
		return decoded, nil
	}

	caCertPEM, err := getField(`ca\.crt`)
	if err != nil {
		return nil, nil, err
	}
	caKeyPEM, err := getField(`ca\.key`)
	if err != nil {
		return nil, nil, err
	}

	caCertBlock, _ := pem.Decode(caCertPEM)
	if caCertBlock == nil {
		return nil, nil, fmt.Errorf("failed to decode CA certificate PEM from authwebhook-tls")
	}
	caCert, err := x509.ParseCertificate(caCertBlock.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse CA certificate: %w", err)
	}
	caKeyBlock, _ := pem.Decode(caKeyPEM)
	if caKeyBlock == nil {
		return nil, nil, fmt.Errorf("failed to decode CA private key PEM from authwebhook-tls")
	}
	caKey, err := x509.ParseECPrivateKey(caKeyBlock.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse CA private key: %w", err)
	}
	return caCert, caKey, nil
}

// generateSignedLeafCert generates an ECDSA P-256 leaf certificate for
// commonName/dnsNames/ipAddrs, valid from 1 hour ago for validity, signed by
// caCert/caKey, and returns its PEM-encoded certificate and private key.
// Shared by signAndApplyLeafTLSSecret (dex-tls/keycloak-tls, 24h validity, no
// IPs) and provisionInterServiceCA's own authwebhook leaf cert (365d
// validity, no IPs) to avoid duplicating the ECDSA/x509/PEM boilerplate.
func generateSignedLeafCert(commonName string, dnsNames []string, ipAddrs []net.IP, validity time.Duration, caCert *x509.Certificate, caKey *ecdsa.PrivateKey) (certPEM, keyPEM []byte, err error) {
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate %s leaf key: %w", commonName, err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-1 * time.Hour),
		NotAfter:     time.Now().Add(validity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ipAddrs,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create %s leaf certificate: %w", commonName, err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal %s leaf key: %w", commonName, err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})
	return certPEM, keyPEM, nil
}

// signAndApplyLeafTLSSecret generates an ECDSA P-256 leaf certificate for
// commonName/dnsNames, signs it with caCert/caKey, and applies it as
// secretName (type kubernetes.io/tls) in namespace.
func signAndApplyLeafTLSSecret(ctx context.Context, kubeconfigPath, namespace, secretName, commonName string, dnsNames []string, ipAddrs []net.IP, caCert *x509.Certificate, caKey *ecdsa.PrivateKey, writer io.Writer) error {
	leafCertPEM, leafKeyPEM, err := generateSignedLeafCert(commonName, dnsNames, ipAddrs, 24*time.Hour, caCert, caKey)
	if err != nil {
		return err
	}

	secret := fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: %s
  namespace: %s
type: kubernetes.io/tls
stringData:
  tls.crt: |
%s
  tls.key: |
%s`, secretName, namespace, indentPEM(string(leafCertPEM)), indentPEM(string(leafKeyPEM)))

	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, secret); err != nil {
		return fmt.Errorf("failed to create %s Secret: %w", secretName, err)
	}
	_, _ = fmt.Fprintf(writer, "  ✅ %s Secret created (signed by chart's inter-service CA)\n", secretName)
	return nil
}

// FleetDeployOptions carries the pre-provisioned fleet infrastructure
// (MCP Gateway + OAuth2 IdP) endpoints and credentials needed to render
// fleet configuration correctly on the FIRST `operator reconciliation`,
// instead of patching it in afterward via kubectl once the operator-managed
// pods are already running (DD-TEST-015, "deploy correctly the first time"
// -- see SetupFleetE2EInfrastructure). Nil (the FP suite's default, via
// SetupFullPipelineInfrastructure's fleetProvisioner=nil) leaves fleet
// disabled.
//
// The "Helm" heritage in some field docs refers to the retired application
// chart's global.fleet.* values, which these fields mirrored. No consumer
// passes this struct to Helm today: the fullpipeline/demo lanes convert it
// to operator CR fields (operatorFleetOptionsFromDeploy) and the hub-only
// lanes render raw manifests from it (buildAPIFrontendFleetConfig).
//
// Every referenced Secret (OAuth2CredentialsSecret/WEOAuth2CredentialsSecret)
// MUST already exist in the target namespace before operator-backed deployment
// runs, and the MCP Gateway (MCPGatewayEndpoint) MUST already be reachable
// and AuthPolicy-converged -- see FleetProvisioner's doc comment for why.
type FleetDeployOptions struct {
	// MCPGatewayEndpoint is the shared Kuadrant/EAIGW MCP Gateway URL,
	// e.g. "https://mcp-gateway-istio.gateway-system.svc:8080/mcp".
	MCPGatewayEndpoint string
	// MCPGatewayType is "kuadrant" or "eaigw".
	MCPGatewayType string
	// MCPGatewayNamespace is the namespace where the MCP Gateway manages its
	// registration/backend resources.
	MCPGatewayNamespace string
	// OAuth2TokenURL is the IdP's client_credentials token endpoint.
	OAuth2TokenURL string
	// OAuth2CredentialsSecret is the pre-created K8s Secret name (keys:
	// client-id, client-secret) shared by every fleet-aware service except
	// WorkflowExecution.
	OAuth2CredentialsSecret string
	// OAuth2Scopes is the OAuth2 scope list requested from the IdP.
	OAuth2Scopes []string
	// WEOAuth2CredentialsSecret is WorkflowExecution's OWN required
	// credentialsSecretRef (workflowexecution.fleet.oauth2.credentialsSecretRef)
	// -- REQUIRED with NO fallback to the shared secret above (AC-6 least
	// privilege, see the operator CR contract). Callers may point this at
	// the same Secret as OAuth2CredentialsSecret if per-service credential
	// differentiation isn't in scope (e.g. E2E).
	WEOAuth2CredentialsSecret string
	// SignalProcessingNamespace restricts SP's ClusterRegistry CRD watch
	// (signalprocessing.fleet.namespace) -- empty watches cluster-wide.
	SignalProcessingNamespace string
	// FleetMetadataCacheNamespace is the namespace where the MCP Gateway
	// manages its MCPServerRegistration/Backend CRs for operator-managed FMC.
	// Issue #2298: unlike SignalProcessingNamespace above, this has no safe
	// empty-string fallback -- pkg/fleet/fmc/config.Validate() refuses to
	// start FMC without it, so callers MUST set it. Hub-only AF E2E reuses
	// this field for the namespace of its raw-manifest FMC Service.
	FleetMetadataCacheNamespace string

	ImageTag string

	// OperatorExposure is the upstream test-owned host boundary allocated
	// before Kind creation for the operator-managed application.
	OperatorExposure *OperatorExposurePlan
}

// FleetProvisioner, when non-nil, is invoked by SetupFullPipelineInfrastructure
// once the target namespace exists (end of PHASE 5) but before `operator reconciliation`
// (PHASE 6), to deploy fleet-specific infrastructure (IdP, MCP Gateway,
// remote cluster) that must already be reachable and AuthPolicy-converged
// BEFORE any operator-managed pod boots with global.fleet.enabled=true --
// otherwise AF/EM/WE/GW/RO/SP would spend their first boot racing an MCP
// Gateway that doesn't exist yet, the exact race the old patch-after-deploy
// design (kubectl-patching fleet config into already-running pods once
// infra was ready) worked around instead of resolving. Returns the
// deployment should render with.
//
// Kept as a callback (not a pre-computed *FleetDeployOptions) specifically
// because fleet infrastructure deployment needs a live Kind cluster + the
// target namespace, both of which only exist partway through
// SetupFullPipelineInfrastructure's own PHASE 1/2/5 -- this lets Fleet's
// provisioning share that single cluster-creation path with FP instead of
// duplicating it.
type FleetProvisioner func(ctx context.Context, kubeconfigPath, namespace string, writer io.Writer) (*FleetDeployOptions, error)

// provisionInterServiceCA self-signs a fresh ECDSA P-256 CA and creates both
// the authwebhook-tls Secret (tls.crt/tls.key/ca.crt/ca.key) AND the
// inter-service-ca ConfigMap (ca.crt) from it, matching exactly the shapes
// the chart's own tls-cert-gen pre-install hook
// (the retired application chart templates/hooks/tls-cert-job.yaml, Sections 1-2) would
// otherwise generate on its own -- but doing it here, BEFORE `operator reconciliation`
// runs, serves two purposes:
//
//  1. Keycloak (ensureKeycloakTLSFromOperatorCA) can get a leaf cert signed
//     from the SAME CA and be fully deployed and AuthPolicy-converged
//     before any operator-managed pod boots with global.fleet.enabled=true.
//  2. kube-mcp-server (deployKubeMCPServer, via DeployFleetGatewayInfra)
//     mounts the inter-service-ca ConfigMap as a REQUIRED (non-optional)
//     volume -- without pre-creating it here, that Deployment would sit in
//     ContainerCreating ("configmap \"inter-service-ca\" not found") since
//     it now deploys before `operator reconciliation`'s hook would otherwise create it.
//
// See FleetProvisioner's doc comment for why this ordering matters.
//
// The hook is idempotent (checks authwebhook-tls's expiry/ca.crt/ca.key
// presence and skips regeneration if valid -- tls-cert-job.yaml Section 1,
// lines 61-77), so pre-creating both resources here makes the hook a no-op
// for authwebhook's own cert and makes it reuse THIS CA for Section 2
// (gateway-tls/datastorage-tls/kubernautagent-tls/fleetmetadatacache-tls/
// apifrontend-tls generation, plus re-applying the same inter-service-ca
// ConfigMap content it finds already there), keeping every operator-managed
// service, kube-mcp-server, and Keycloak on one shared root of trust.
func provisionInterServiceCA(ctx context.Context, kubeconfigPath, namespace string, writer io.Writer) error {
	_, _ = fmt.Fprintln(writer, "  🔐 Pre-provisioning inter-service CA + authwebhook-tls (deploy fleet correctly the first time)...")

	var caCert *x509.Certificate
	var caKey *ecdsa.PrivateKey
	var caCertPEM, caKeyPEM []byte
	caCert, caKey, caCertPEM, caKeyPEM, loadErr := loadOrCreateInterServiceCA(ctx, kubeconfigPath, namespace, writer)
	if loadErr != nil {
		return loadErr
	}

	leafCertPEM, leafKeyPEM, err := generateSignedLeafCert(
		fmt.Sprintf("authwebhook.%s.svc", namespace),
		authWebhookDNSNames(namespace),
		nil, 365*24*time.Hour, caCert, caKey)
	if err != nil {
		return err
	}

	secret := fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: authwebhook-tls
  namespace: %s
  labels:
    app.kubernetes.io/managed-by: kubernaut-operator
    app.kubernetes.io/part-of: kubernaut
    app.kubernetes.io/instance: kubernaut
type: kubernetes.io/tls
stringData:
  tls.crt: |
%s
  tls.key: |
%s
  ca.crt: |
%s
  ca.key: |
%s`, namespace,
		indentPEM(string(leafCertPEM)), indentPEM(string(leafKeyPEM)),
		indentPEM(string(caCertPEM)), indentPEM(string(caKeyPEM)))

	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, secret); err != nil {
		return fmt.Errorf("failed to create authwebhook-tls Secret: %w", err)
	}
	_, _ = fmt.Fprintln(writer, "  ✅ authwebhook-tls Secret created (self-signed CA, will be reused by the chart's tls-cert-gen hook)")

	caConfigMap := fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: inter-service-ca
  namespace: %s
  labels:
    app.kubernetes.io/managed-by: kubernaut-operator
    app.kubernetes.io/part-of: kubernaut
    app.kubernetes.io/instance: kubernaut
data:
  ca.crt: |
%s`, namespace, indentPEM(string(caCertPEM)))
	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, caConfigMap); err != nil {
		return fmt.Errorf("failed to create inter-service-ca ConfigMap: %w", err)
	}
	_, _ = fmt.Fprintln(writer, "  ✅ inter-service-ca ConfigMap created (kube-mcp-server's required tls-ca volume can now mount it)")

	// Write the CA PEM to the deterministic host-side path (InterServiceCAPath)
	// so host-side TLS-aware clients (NewTLSAwareClient, e.g. waitForKeycloakReady)
	// trust the SAME CA that was just used to sign every service's leaf cert in
	// THIS run. Without this, a stale inter-service-ca.pem left on disk by a
	// prior E2E run (same kubeconfig path, different self-signed CA) causes
	// every host-side HTTPS health check to fail TLS verification silently
	// and retry until timeout -- this bit us for Keycloak's readiness poll.
	caPEMPath := InterServiceCAPath(kubeconfigPath)
	if err := os.WriteFile(caPEMPath, caCertPEM, 0600); err != nil {
		return fmt.Errorf("failed to write CA PEM to %s: %w", caPEMPath, err)
	}
	_, _ = fmt.Fprintf(writer, "  ✅ CA PEM written to %s (host-side TLS clients now trust this run's CA)\n", caPEMPath)
	return nil
}

func loadOrCreateInterServiceCA(ctx context.Context, kubeconfigPath, namespace string, writer io.Writer) (*x509.Certificate, *ecdsa.PrivateKey, []byte, []byte, error) {
	operatorCAPEM, operatorCAKeyPEM, operatorCAErr := readOperatorCASecret(ctx, kubeconfigPath, namespace)
	if operatorCAErr == nil {
		caBlock, _ := pem.Decode(operatorCAPEM)
		keyBlock, _ := pem.Decode(operatorCAKeyPEM)
		if caBlock == nil || keyBlock == nil {
			return nil, nil, nil, nil, errors.New("operator Fleet CA Secret contains invalid PEM material")
		}
		caCert, err := x509.ParseCertificate(caBlock.Bytes)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("parse operator Fleet CA certificate: %w", err)
		}
		caKey, err := x509.ParseECPrivateKey(keyBlock.Bytes)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("parse operator Fleet CA key: %w", err)
		}
		_, _ = fmt.Fprintln(writer, "  🔗 Reusing operator Fleet CA for authwebhook/Keycloak trust")
		return caCert, caKey, operatorCAPEM, operatorCAKeyPEM, nil
	}
	if !errors.Is(operatorCAErr, errOperatorCASecretMissing) {
		return nil, nil, nil, nil, fmt.Errorf("read operator Fleet CA: %w", operatorCAErr)
	}
	secretCmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath, "-n", namespace, "get", "secret", "authwebhook-tls", "--ignore-not-found", "-o", "name")
	existingSecret, err := secretCmd.Output()
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("failed to check for an existing inter-service CA: %w", err)
	}
	if strings.TrimSpace(string(existingSecret)) != "" {
		caCert, caKey, err := loadOperatorCAFromAuthwebhookTLS(ctx, kubeconfigPath, namespace)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("failed to reuse existing inter-service CA: %w", err)
		}
		caCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw})
		caKeyDER, err := x509.MarshalECPrivateKey(caKey)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("failed to marshal reused CA private key: %w", err)
		}
		_, _ = fmt.Fprintln(writer, "  ♻️ Reusing existing inter-service CA for retained cluster")
		return caCert, caKey, caCertPEM, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: caKeyDER}), nil
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("failed to generate CA key: %w", err)
	}
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "authwebhook-ca"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(365 * 24 * time.Hour), KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, BasicConstraintsValid: true, IsCA: true}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("failed to self-sign CA certificate: %w", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("failed to parse newly-created CA certificate: %w", err)
	}
	caKeyDER, err := x509.MarshalECPrivateKey(caKey)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("failed to marshal CA private key: %w", err)
	}
	return caCert, caKey, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: caKeyDER}), nil
}

// ensureDexTLSFromOperatorCA creates the dex-tls Secret (tls.crt/tls.key) that
// deployDexOIDCProviderForAF's dex.yaml mounts, signed by the SAME
// inter-service CA the operator's own tls-cert-job.yaml pre-install hook
// generates for gateway-tls/datastorage-tls/kubernautagent-tls/
// fleetmetadatacache-tls (see the retired application chart templates/hooks/tls-cert-job.yaml
// Section 2). This is required, not cosmetic: KubernautAgent's JWT provider
// config (test/infrastructure/kubernautagent.go, tlsCaFile: /etc/tls-ca/ca.crt)
// validates DEX's JWKS endpoint against the chart's "inter-service-ca"
// ConfigMap -- a DEX cert signed by an unrelated/standalone CA would leave
// KubernautAgent unable to verify DEX's TLS handshake at all.
//
// Must run AFTER `operator reconciliation` (Phase 6): the chart's tls-cert-gen hook is
// pre-install and stores the CA's private key alongside authwebhook-tls
// (ca.crt/ca.key, base64) specifically so downstream consumers can mint
// additional leaf certs without regenerating the CA -- this mirrors that
// same pattern for the one leaf cert (dex) the chart itself doesn't need.
func ensureDexTLSFromOperatorCA(ctx context.Context, kubeconfigPath, namespace string, writer io.Writer) error {
	_, _ = fmt.Fprintln(writer, "  🔐 Signing dex-tls leaf cert from the chart's inter-service CA...")
	caCert, caKey, err := loadOperatorCAFromAuthwebhookTLS(ctx, kubeconfigPath, namespace)
	if err != nil {
		return err
	}
	return signAndApplyLeafTLSSecret(ctx, kubeconfigPath, namespace, "dex-tls", "dex", []string{
		"localhost",
		"dex",
		fmt.Sprintf("dex.%s", namespace),
		fmt.Sprintf("dex.%s.svc", namespace),
		fmt.Sprintf("dex.%s.svc.cluster.local", namespace),
	}, []net.IP{net.IPv4(127, 0, 0, 1)}, caCert, caKey, writer)
}

// ensureKeycloakTLSFromOperatorCA creates the keycloak-tls Secret (tls.crt/
// tls.key) that DeployKeycloakInfra's Deployment mounts, signed by the SAME
// inter-service CA the operator's tls-cert-job.yaml pre-install hook
// generates (see ensureDexTLSFromOperatorCA above -- this is the "fleet" suite's
// exact counterpart to that DEX fix, Issue #1737 regression). Without this,
// keycloak-tls is never created (the Go-native harness's GenerateInterServiceTLS,
// which used to create it as a side effect of minting its own standalone CA,
// is no longer called now that the chart owns inter-service TLS), and the
// keycloak Deployment's Pod sits in ContainerCreating forever
// ("FailedMount ... secret \"keycloak-tls\" not found") until the 180s
// rollout-status wait in DeployKeycloakInfra times out.
//
// Must run AFTER `operator reconciliation` (Phase 6, via SetupFullPipelineInfrastructure)
// and BEFORE DeployKeycloakInfra -- mirrors ensureDexTLSFromOperatorCA's ordering
// constraint for the same reason (authwebhook-tls's ca.crt/ca.key must exist).
//
// namespace is where authwebhook-tls (and thus the chart CA) lives;
// secretNamespace is where the resulting keycloak-tls Secret is applied --
// these differ for the fleet DEMO entry point only (secretNamespace=
// idpNamespace), never for the "fleet"/"fullpipeline" Ginkgo suites (both
// equal namespace there, unchanged). DNS SANs cover BOTH namespace and
// secretNamespace so the leaf cert verifies regardless of which one the
// caller ends up dialing "keycloak" through.
func ensureKeycloakTLSFromOperatorCA(ctx context.Context, kubeconfigPath, namespace, secretNamespace string, writer io.Writer) error {
	_, _ = fmt.Fprintln(writer, "  🔐 Signing keycloak-tls leaf cert from the chart's inter-service CA...")
	caCert, caKey, err := loadOperatorCAFromAuthwebhookTLS(ctx, kubeconfigPath, namespace)
	if err != nil {
		return err
	}
	dnsNames := []string{
		"localhost",
		"keycloak",
		fmt.Sprintf("keycloak.%s", namespace),
		fmt.Sprintf("keycloak.%s.svc", namespace),
		fmt.Sprintf("keycloak.%s.svc.cluster.local", namespace),
	}
	if secretNamespace != namespace {
		dnsNames = append(dnsNames,
			fmt.Sprintf("keycloak.%s", secretNamespace),
			fmt.Sprintf("keycloak.%s.svc", secretNamespace),
			fmt.Sprintf("keycloak.%s.svc.cluster.local", secretNamespace),
		)
	}
	return signAndApplyLeafTLSSecret(ctx, kubeconfigPath, secretNamespace, "keycloak-tls", "keycloak", dnsNames,
		[]net.IP{net.IPv4(127, 0, 0, 1)}, caCert, caKey, writer)
}

// PR #1790 round-14 RCA: resignHostAccessedTLSCertsWithLocalhostSAN (which
// re-signed gateway-tls/datastorage-tls/apifrontend-tls/kubernautagent-tls
// post-install, then did a rolling restart+wait per deployment to pick them
// up) was removed. Its restart pass was the deterministic root cause of
// fleet E2E's PHASE 6 rollout timeouts -- see operator-backed deployment's
// `hooks.tlsCerts.extraSANs` comment for the full RCA. "localhost" SAN is
// now baked into the ORIGINAL operator-issued certs at `operator reconciliation` time via
// that values override, so no re-sign or restart is needed at all.

// writeInterServiceCAPEMFromOperator copies the chart-generated "inter-service-ca"
// ConfigMap's ca.crt (created by the pre-install tls-cert-gen hook, PHASE 6) to
// the host-side path InterServiceCAPath expects (Issue #785). Host-side E2E test
// clients (suite_test.go's NewTLSAwareTransport, NewTLSAwareClient) read the CA
// from that local file, not from the cluster directly -- with the Go-native
// harness this file was a side effect of GenerateInterServiceTLS generating the
// CA itself; now that the chart generates the CA in-cluster, this is the missing
// counterpart that fetches it back out for host-side use (Issue #1737).
func writeInterServiceCAPEMFromOperator(ctx context.Context, kubeconfigPath, namespace string, writer io.Writer) error {
	cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath, "-n", namespace,
		"get", "configmap", "inter-service-ca", "-o", `jsonpath={.data.ca\.crt}`)
	caPEM, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("failed to read inter-service-ca ConfigMap: %w", err)
	}
	caPEMPath := InterServiceCAPath(kubeconfigPath)
	if err := writeCombinedInterServiceCAPEM(caPEMPath, caPEM); err != nil {
		return fmt.Errorf("failed to write CA PEM to %s: %w", caPEMPath, err)
	}
	_, _ = fmt.Fprintf(writer, "  ✅ inter-service CA PEM written to %s (Issue #785)\n", caPEMPath)
	return nil
}

// deployDexOIDCProviderForAF deploys the DEX OIDC provider test double that
// APIFrontend authenticates against (Issue #1189). DEX is test-only
// infrastructure -- it is not part of the production operator deployment -- extracted
// unchanged from the DEX step of the old (now removed) deployAPIFrontendInFP
// so it keeps working now that AF's Deployment/Service/CRD/RBAC come from
// `operator reconciliation` instead (Issue #1737).
func deployDexOIDCProviderForAF(ctx context.Context, kubeconfigPath string, writer io.Writer) error {
	_, _ = fmt.Fprintln(writer, "  🔑 Deploying DEX OIDC provider (Issue #1189, AF auth test double)...")
	projectRoot := getProjectRoot()
	dexPath := filepath.Join(projectRoot, "test", "fixtures", "kubernetes", "apifrontend", "e2e", "dex.yaml")
	dexData, err := os.ReadFile(dexPath) //nolint:gosec // G304: test infrastructure path
	if err != nil {
		return fmt.Errorf("failed to read dex.yaml: %w", err)
	}
	if err := kubectlApplyManifest(ctx, kubeconfigPath, writer, string(dexData)); err != nil {
		return fmt.Errorf("failed to deploy DEX: %w", err)
	}
	return nil
}

// afPersonaGroupNames lists the persona names AF's SAR-based tool
// authorization recognizes. The list is intentionally kept alongside the
// harness-owned persona RBAC contract (LoadPersonaTools, #2702) rather than
// read from any deployment artifact.
var afPersonaGroupNames = []string{
	"sre", "ai-orchestrator", "cicd", "observability", "l3-audit", "remediation-approver",
}

// bindAFPersonaToolClusterRoles creates the ClusterRoleBindings that map each
// OIDC "groups" claim (e.g. DEX's or Keycloak's "sre") to the per-persona
// ClusterRoles (kubernaut-tool-<persona>).
//
// #2702 (kubernaut-operator#682): the operator no longer renders persona
// ClusterRoles or user-facing ClusterRoleBindings, and
// spec.apiFrontend.rbac.roleBindings / consoleAccessGroups are gone from the
// CRD. Both halves are now harness-owned: these bindings plus the
// ClusterRoles that BindAFPersonaRBAC applies (PersonaToolClusterRolesYAML).
// The binding shape works for any IdP's "groups" claim, not just DEX's.
// Applied via kubectl auth reconcile so this wave converges (never
// breaks) binding state on re-run; BindAFPersonaRBAC's later pass
// re-verifies the full contract.
//
// The persona name list is intentionally re-declared here (afPersonaGroupNames)
// rather than parsed from any deployment artifact: this is Go test
// infrastructure applying harness-owned ClusterRoles by name/convention,
// not a second source of truth for which *tools* each persona can call --
// that authorization content lives in the shared persona RBAC contract
// (LoadPersonaTools), pinned as a test contract by UT-INFRA-RBAC-002 and
// UT-2492-RBAC-001.
func bindAFPersonaToolClusterRoles(ctx context.Context, kubeconfigPath string, writer io.Writer) error {
	_, _ = fmt.Fprintln(writer, "  🔑 Binding AF persona ClusterRoles to OIDC groups (#2702 harness-owned persona RBAC)...")

	if err := kubectlAuthReconcileManifest(ctx, kubeconfigPath, writer, BuildAFPersonaToolClusterRoleBindingsManifest(),
		"--remove-extra-subjects"); err != nil {
		return fmt.Errorf("failed to bind AF persona tool ClusterRoles: %w", err)
	}
	return nil
}

// BuildAFPersonaToolClusterRoleBindingsManifest returns the OIDC group bindings
// required by AF's SAR-based A2A tool guard. #2702: both the persona
// ClusterRoles and these bindings are harness-owned qualification wiring
// (applied by bindAFPersonaToolClusterRoles / BindAFPersonaRBAC); the
// operator no longer renders either.
func BuildAFPersonaToolClusterRoleBindingsManifest() string {
	var b strings.Builder
	for _, persona := range afPersonaGroupNames {
		fmt.Fprintf(&b, `---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: kubernaut-tool-%s-binding
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kubernaut-tool-%s
subjects:
  - kind: Group
    name: %s
    apiGroup: rbac.authorization.k8s.io
`, persona, persona, persona)
	}
	return b.String()
}

// BindAFPersonaRBAC is the exported, post-`operator reconciliation` entry point for
// `make bind-fleet-af-rbac` (hack/bind-fleet-af-rbac): applies the harness-owned
// kubernaut-tool-<persona> ClusterRoles and binds them to the OIDC
// groups issued by the Keycloak realm's kubernaut-console client
// (test/infrastructure/keycloak-realm-demo.json's "sre" group/user).
//
// #2702 (kubernaut-operator#682): the operator no longer renders persona
// ClusterRoles or user-facing ClusterRoleBindings, so this function now owns
// the full provisioning path (roles + bindings + SAR verification) for every
// operator-managed AF lane -- fullpipeline (fleet and non-fleet) and the
// operator demo.
//
// Does NOT also bind the operator-rendered console roles
// (console-access/console-reader/console-inventory-reader): #2703's
// BindDemoConsoleRBAC (demo_console_rbac.go) supplies those external
// bindings for the demo, and the AF-only E2E lane uses the harness-owned
// e2e-user-rbac.yaml fixture (e2e-*-console-access ClusterRoleBindings).
//
// Must run after operator reconciliation so the reconciled workload exists;
// the persona RBAC itself is harness-owned and applied idempotently here
// (PersonaToolClusterRolesYAML renders both ClusterRoles and bindings).
// Auth reconcile, not apply — a re-run must converge
// drift (add missing rules/subjects, replace roleRef-immutable bindings)
// on a partially-bound or externally-clobbered cluster; the same shape
// BindDemoConsoleRBAC already uses.
func BindAFPersonaRBAC(ctx context.Context, kubeconfigPath string, writer io.Writer) error {
	_, _ = fmt.Fprintln(writer, "  🔑 Creating and binding AF persona ClusterRoles for operator-managed AF...")
	personaToolRBAC, err := PersonaToolClusterRolesYAML()
	if err != nil {
		return fmt.Errorf("failed to generate persona tool ClusterRoles: %w", err)
	}
	if err := kubectlAuthReconcileManifest(ctx, kubeconfigPath, writer, personaToolRBAC,
		"--remove-extra-permissions", "--remove-extra-subjects"); err != nil {
		return fmt.Errorf("failed to apply persona tool ClusterRoles and bindings: %w", err)
	}
	if err := waitForAFPersonaRBAC(ctx, kubeconfigPath, writer); err != nil {
		return err
	}
	return nil
}

// afSubjectAccessReviewer is the SAR seam the persona RBAC verification
// probes through; *kubernetes.Clientset's SubjectAccessReviews() satisfies it.
type afSubjectAccessReviewer interface {
	Create(ctx context.Context, sar *authorizationv1.SubjectAccessReview, opts metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error)
}

// AFPersonaRBACProbe is one persona×tool SubjectAccessReview the
// provision-time verification must run.
type AFPersonaRBACProbe struct {
	Persona string
	User    string
	Groups  []string
	Tool    string
}

// AFPersonaRBACProbePlan expands the persona tool contract into the full
// probe set: every persona in personaOrder × every tool in its contract.
// The probe set must cover the full contract: a partial or drifted
// binding on any capability must be visible at provision, not only a
// representative grant.
func AFPersonaRBACProbePlan(personaTools map[string][]string) []AFPersonaRBACProbe {
	count := 0
	for _, persona := range personaOrder {
		count += len(personaTools[persona])
	}
	probes := make([]AFPersonaRBACProbe, 0, count)
	for _, persona := range personaOrder {
		for _, tool := range personaTools[persona] {
			probes = append(probes, AFPersonaRBACProbe{
				Persona: persona,
				User:    persona + "-user",
				Groups:  []string{persona},
				Tool:    tool,
			})
		}
	}
	return probes
}

// afClusterRoleReader is the ClusterRole read seam the persona-role
// equality check probes through; clientset's RbacV1().ClusterRoles()
// satisfies it.
type afClusterRoleReader interface {
	Get(ctx context.Context, name string, opts metav1.GetOptions) (*rbacv1.ClusterRole, error)
}

// VerifyPersonaClusterRoleRules asserts each harness-owned
// kubernaut-tool-<persona> ClusterRole's kubernaut.ai/tools rule lists
// exactly the persona's contract — both directions: a missing grant is
// drift, an extra grant is a stale rule a previous manifest left behind
// that reconcile-with-prune must have removed. Role-rule equality is the
// precise stale-grant check: SAR deny probes cannot be used because RBAC
// is additive and lanes legitimately grant persona groups extra tools
// through other roles (the fleet lane's investigative-only binding).
func VerifyPersonaClusterRoleRules(ctx context.Context, personaTools map[string][]string, roles afClusterRoleReader) error {
	for _, persona := range personaOrder {
		role, err := roles.Get(ctx, "kubernaut-tool-"+persona, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("read persona ClusterRole kubernaut-tool-%s: %w", persona, err)
		}
		granted, err := personaToolsGrantedByRole("kubernaut-tool-"+persona, role)
		if err != nil {
			return err
		}
		for _, tool := range personaTools[persona] {
			if !granted[tool] {
				return fmt.Errorf("persona ClusterRole kubernaut-tool-%s is missing contract grant %s", persona, tool)
			}
		}
		contract := make(map[string]bool, len(personaTools[persona]))
		for _, tool := range personaTools[persona] {
			contract[tool] = true
		}
		for tool := range granted {
			if !contract[tool] {
				return fmt.Errorf("persona ClusterRole kubernaut-tool-%s grants %s outside the contract", persona, tool)
			}
		}
	}
	return nil
}

// personaToolsGrantedByRole returns the tool names a role's
// kubernaut.ai/tools use rules grant, rejecting applicable rules with
// empty or wildcard resourceNames — an unrestricted rule is the maximal
// stale grant and must fail, not pass silently as a non-matching rule.
// Wildcard selector entries (apiGroups/resources/verbs '*') count as
// matching.
func personaToolsGrantedByRole(roleName string, role *rbacv1.ClusterRole) (map[string]bool, error) {
	granted := map[string]bool{}
	for _, rule := range role.Rules {
		if !ruleGrantsKubernautTools(rule) {
			continue
		}
		if len(rule.ResourceNames) == 0 || personaHasString(rule.ResourceNames, "*") {
			return nil, fmt.Errorf("persona ClusterRole %s has an unrestricted kubernaut.ai/tools use rule (empty or wildcard resourceNames)", roleName)
		}
		for _, name := range rule.ResourceNames {
			granted[name] = true
		}
	}
	return granted, nil
}

// ruleGrantsKubernautTools reports whether a rule can grant
// kubernaut.ai/tools with verb use, directly or via wildcards.
func ruleGrantsKubernautTools(rule rbacv1.PolicyRule) bool {
	groups := personaHasString(rule.APIGroups, "kubernaut.ai") || personaHasString(rule.APIGroups, "*")
	resources := personaHasString(rule.Resources, "tools") || personaHasString(rule.Resources, "*")
	verbs := personaHasString(rule.Verbs, "use") || personaHasString(rule.Verbs, "*")
	return groups && resources && verbs
}

func personaHasString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// VerifyAFPersonaRBACContract probes every persona×tool grant and fails
// fast naming the first denied persona/capability. A named denial at
// provision (fail-fast) replaces the teardown-time discovery of the same
// drift. Stale grants are caught by VerifyPersonaClusterRoleRules.
func VerifyAFPersonaRBACContract(ctx context.Context, personaTools map[string][]string, sar afSubjectAccessReviewer) error {
	for _, probe := range AFPersonaRBACProbePlan(personaTools) {
		result, err := sar.Create(ctx, &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{
				User:   probe.User,
				Groups: probe.Groups,
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Verb:     "use",
					Group:    "kubernaut.ai",
					Resource: "tools",
					Name:     probe.Tool,
				},
			},
		}, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("persona RBAC SAR for %s/%s: %w", probe.Persona, probe.Tool, err)
		}
		if !result.Status.Allowed {
			return fmt.Errorf("persona RBAC SAR denied %s/%s: %s", probe.Persona, probe.Tool, result.Status.Reason)
		}
	}
	return nil
}

// ProbeAFPersonaRBAC runs one full verification pass and returns the
// first named violation. It is the E2E mid-run can-i probe (E2E-INFRA-2969-001):
// unlike waitForAFPersonaRBAC it does not wait — a denial is the fail-fast
// evidence, not something to sleep past.
func ProbeAFPersonaRBAC(ctx context.Context, kubeconfigPath string) error {
	clientset, err := getKubernetesClient(kubeconfigPath)
	if err != nil {
		return fmt.Errorf("create Kubernetes client for AF persona RBAC probe: %w", err)
	}
	personaTools, err := LoadPersonaTools()
	if err != nil {
		return fmt.Errorf("load persona tool contract for AF persona RBAC probe: %w", err)
	}
	return verifyAFPersonaRBACOnce(ctx, personaTools, clientset)
}

func waitForAFPersonaRBAC(ctx context.Context, kubeconfigPath string, writer io.Writer) error {
	clientset, err := getKubernetesClient(kubeconfigPath)
	if err != nil {
		return fmt.Errorf("create Kubernetes client for AF persona RBAC verification: %w", err)
	}
	personaTools, err := LoadPersonaTools()
	if err != nil {
		return fmt.Errorf("load persona tool contract for AF persona RBAC verification: %w", err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		err = verifyAFPersonaRBACOnce(ctx, personaTools, clientset)
		if err == nil {
			_, _ = fmt.Fprintln(writer, "  ✅ AF persona RBAC verified: full contract allowed, persona ClusterRoles contract-exact")
			return nil
		}
		if sleepErr := sleepOrDone(ctx); sleepErr != nil {
			return fmt.Errorf("wait for AF persona RBAC: %w (last denial/error: %w)", sleepErr, err)
		}
	}
	return fmt.Errorf("AF persona RBAC did not converge (grants allowed and ClusterRoles contract-exact) within 60s: %w", err)
}

// verifyAFPersonaRBACOnce runs one full verification pass: every
// contract grant allowed via SAR, and every kubernaut-tool-<persona>
// ClusterRole exactly matching its contract.
func verifyAFPersonaRBACOnce(ctx context.Context, personaTools map[string][]string, clientset *kubernetes.Clientset) error {
	if err := VerifyAFPersonaRBACContract(ctx, personaTools, clientset.AuthorizationV1().SubjectAccessReviews()); err != nil {
		return err
	}
	return VerifyPersonaClusterRoleRules(ctx, personaTools, clientset.RbacV1().ClusterRoles())
}

// createFullPipelineHelmSecrets creates the Secrets the operator expects to
// already exist (the chart deliberately does not generate credential material —
// original #239 audit finding #4, unchanged by this migration). Idempotent:
// uses `kubectl apply` so re-running (retry after failure) does not error.

// fullPipelineSignalProcessingPolicyRego and fullPipelineProactiveSignalMappingsYAML
// and fullPipelineAIAnalysisPolicyRego mirror EXACTLY the policy content the
// current Go-native harness injects via deploySignalProcessingPolicies (ADR-060)
// and createInlineRegoPolicyConfigMap, so switching to Helm's own policy
// ConfigMap templates (signalprocessing.policies.content /
// signalprocessing.proactiveSignalMappings.content / aianalysis.policies.content)
// preserves existing E2E test semantics byte-for-byte.
const fullPipelineSignalProcessingPolicyRego = `package signalprocessing

import rego.v1

# ========== Environment Classification (BR-SP-051-053) ==========
default environment := {"environment": "development", "source": "default"}

environment := {"environment": lower(env), "source": "namespace-labels"} if {
    env := input.namespace.labels["kubernaut.ai/environment"]
    env != ""
}
environment := {"environment": "production", "source": "namespace-labels"} if {
    not input.namespace.labels["kubernaut.ai/environment"]
    input.namespace.labels["env"] == "production"
}
environment := {"environment": "staging", "source": "namespace-labels"} if {
    not input.namespace.labels["kubernaut.ai/environment"]
    input.namespace.labels["env"] == "staging"
}
environment := {"environment": "development", "source": "namespace-labels"} if {
    not input.namespace.labels["kubernaut.ai/environment"]
    input.namespace.labels["env"] == "development"
}

# ========== Severity Determination (BR-SP-105) ==========
default severity := "warning"

severity := "critical" if { lower(input.signal.severity) == "critical" }
severity := "critical" if { lower(input.signal.severity) == "sev1" }
severity := "critical" if { lower(input.signal.severity) == "p0" }
severity := "high" if { lower(input.signal.severity) == "high" }
severity := "high" if { lower(input.signal.severity) == "sev2" }
severity := "high" if { lower(input.signal.severity) == "p2" }
severity := "warning" if { lower(input.signal.severity) == "medium" }
severity := "warning" if { lower(input.signal.severity) == "warning" }
severity := "warning" if { lower(input.signal.severity) == "sev3" }
severity := "info" if { lower(input.signal.severity) == "low" }
severity := "info" if { lower(input.signal.severity) == "info" }
severity := "info" if { lower(input.signal.severity) == "sev4" }

# ========== Priority Assignment (BR-SP-070) ==========
default priority := {"priority": "P3", "policy_name": "default"}

priority := {"priority": "P0", "policy_name": "production-critical"} if {
    environment.environment == "production"
    severity == "critical"
}
priority := {"priority": "P1", "policy_name": "production-high"} if {
    environment.environment == "production"
    severity == "high"
}
priority := {"priority": "P1", "policy_name": "production-warning"} if {
    environment.environment == "production"
    severity == "warning"
}
priority := {"priority": "P1", "policy_name": "staging-critical"} if {
    environment.environment == "staging"
    severity == "critical"
}
priority := {"priority": "P2", "policy_name": "staging-any"} if {
    environment.environment == "staging"
    severity != "critical"
}

# ========== Custom Labels (BR-SP-102) ==========
default labels := {}

labels := {"team": [team], "tier": [tier]} if {
    team := input.namespace.labels["kubernaut.ai/team"]
    team != ""
    tier := input.namespace.labels["kubernaut.ai/tier"]
    tier != ""
}

labels := {"team": [team]} if {
    team := input.namespace.labels["kubernaut.ai/team"]
    team != ""
    not input.namespace.labels["kubernaut.ai/tier"]
}

# ========== Cluster Classification (BR-FLEET-003, #1511) ==========
# Optional: classifies the fleet cluster (via input.cluster.labels, sourced
# from the MCP Gateway's cluster-registration CRD) into a business value
# consumed downstream by DataStorage workflow discovery. No default rule --
# an undefined result is "no classification" (non-fleet/unregistered clusters).
cluster := input.cluster.labels.environment if {
    input.cluster.labels.environment != ""
}
`

const fullPipelineAIAnalysisPolicyRego = `package aianalysis.approval
import rego.v1

default require_approval := false

is_production if { lower(input.environment) == "production" }

require_approval if { is_production }
require_approval if { is_production; count(input.warnings) > 0 }
require_approval if { is_production; count(input.failed_detections) > 0 }

# Scored risk factors for reason generation (issue #98)
risk_factors contains {"score": 70, "reason": "Data quality warnings in production environment"} if {
    is_production
    count(input.warnings) > 0
}
risk_factors contains {"score": 60, "reason": "Data quality issues detected in production environment"} if {
    is_production
    count(input.failed_detections) > 0
}
risk_factors contains {"score": 40, "reason": "Production environment requires manual approval"} if {
    is_production
}

all_scores contains f.score if { some f in risk_factors }
max_risk_score := max(all_scores) if { count(all_scores) > 0 }
reason := f.reason if { some f in risk_factors; f.score == max_risk_score }
default reason := "Auto-approved"
`
