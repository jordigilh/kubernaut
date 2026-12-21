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
	"context"
	"crypto/x509"
	"encoding/pem"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Issue #2602 long-lived demo certificate lifecycle", func() {
	It("UT-INFRA-2602-ROOT-006 [BR-PLATFORM-014]: resolves the repository root from the working directory before a trimmed caller path", func() {
		root := getProjectRoot()
		resolved := projectRootFrom(root, "/test/infrastructure/shared_integration_utils.go")
		Expect(resolved).To(Equal(root))

		datastorageSource, err := os.ReadFile(filepath.Join(root, "test", "infrastructure", "datastorage.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(datastorageSource)).To(ContainSubstring("workspaceRoot = getProjectRoot()"))
	})

	It("UT-INFRA-2602-MONITORING-001 [BR-PLATFORM-014]: keeps the shared demo monitoring CA valid for at least one year", func() {
		ca, err := generateMonitoringCAWithValidity(365 * 24 * time.Hour)
		Expect(err).NotTo(HaveOccurred())
		Expect(ca.certificate.NotAfter.Sub(ca.certificate.NotBefore)).To(BeNumerically(">=", 364*24*time.Hour))
		monitoringSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "monitoring_tls.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(monitoringSource)).To(ContainSubstring("generateMonitoringCAWithValidity(545 * 24 * time.Hour)"))

		manifest := BuildDemoMonitoringCAIssuerSecretManifest("monitoring", ca.certificatePEM, []byte("private-key"))
		Expect(manifest).To(ContainSubstring("name: monitoring-ca-issuer"))
		Expect(manifest).To(ContainSubstring("tls.crt:"))
		Expect(manifest).To(ContainSubstring("tls.key:"))
	})

	It("UT-INFRA-2602-MONITORING-002 [BR-PLATFORM-014]: renders independently renewable monitoring leaves and preserves web configuration", func() {
		manifest := BuildDemoMonitoringTLSManifest("monitoring")
		expectValidYAMLDocuments(manifest)

		Expect(manifest).To(ContainSubstring("kind: Secret"))
		Expect(manifest).To(ContainSubstring("name: monitoring-web-config"))
		Expect(manifest).To(ContainSubstring("web-config.yml:"))
		Expect(manifest).To(ContainSubstring("kind: Issuer"))
		Expect(manifest).To(ContainSubstring("name: monitoring-ca-issuer"))
		Expect(manifest).To(ContainSubstring("kind: Certificate"))
		Expect(manifest).To(ContainSubstring("secretName: monitoring-tls"))
		Expect(manifest).To(ContainSubstring("duration: 2160h"))
		Expect(manifest).To(ContainSubstring("renewBefore: 720h"))
		Expect(manifest).To(ContainSubstring("rotationPolicy: Always"))
		Expect(manifest).To(ContainSubstring("prometheus-svc.monitoring.svc.cluster.local"))
		Expect(manifest).To(ContainSubstring("alertmanager-svc.monitoring.svc.cluster.local"))
		Expect(manifest).To(ContainSubstring("thanos-querier-svc.monitoring.svc.cluster.local"))

		trustManifest := BuildDemoMonitoringTrustManifest("kubernaut-system", "monitoring", []byte("CA DATA\n"))
		expectValidYAMLDocuments(trustManifest)
		Expect(strings.Count(trustManifest, "name: monitoring-ca")).To(Equal(2))
		Expect(trustManifest).To(ContainSubstring("name: monitoring-client-ca"))
		Expect(trustManifest).To(ContainSubstring("CA DATA"))

		monitoringSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "monitoring_tls.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(monitoringSource)).To(ContainSubstring(`"--for=jsonpath={.data.tls\\.crt}"`))
		Expect(string(monitoringSource)).To(ContainSubstring(`"secret/"+monitoringTLSSecretName`))
	})

	It("UT-INFRA-2602-MONITORING-003 [BR-PLATFORM-014]: rejects expired, short-lived, or mismatched reused monitoring CAs", func() {
		ca, err := generateMonitoringCAWithValidity(365 * 24 * time.Hour)
		Expect(err).NotTo(HaveOccurred())
		keyDER, err := x509.MarshalECPrivateKey(ca.key)
		Expect(err).NotTo(HaveOccurred())
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

		_, err = parseMonitoringCACertificate(ca.certificatePEM, keyPEM)
		Expect(err).NotTo(HaveOccurred())

		otherCA, err := generateMonitoringCAWithValidity(365 * 24 * time.Hour)
		Expect(err).NotTo(HaveOccurred())
		otherKeyDER, err := x509.MarshalECPrivateKey(otherCA.key)
		Expect(err).NotTo(HaveOccurred())
		otherKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: otherKeyDER})
		_, err = parseMonitoringCACertificate(ca.certificatePEM, otherKeyPEM)
		Expect(err).To(MatchError(ContainSubstring("does not match")))

		shortLivedCA, err := generateMonitoringCAWithValidity(time.Minute)
		Expect(err).NotTo(HaveOccurred())
		shortKeyDER, err := x509.MarshalECPrivateKey(shortLivedCA.key)
		Expect(err).NotTo(HaveOccurred())
		shortKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: shortKeyDER})
		_, err = parseMonitoringCACertificate(shortLivedCA.certificatePEM, shortKeyPEM)
		Expect(err).To(MatchError(ContainSubstring("validity")))

		nearExpiryNow := ca.certificate.NotAfter.Add(-monitoringCAMinRemaining + time.Hour)
		Expect(validateMonitoringCACertificateAt(ca.certificate, nearExpiryNow)).To(MatchError(ContainSubstring("too close to expiry")))

		agedThirtyDays := ca.certificate.NotBefore.Add(30 * 24 * time.Hour)
		Expect(validateMonitoringCACertificateAt(ca.certificate, agedThirtyDays)).To(Succeed())
	})

	It("UT-INFRA-2602-DATASTORAGE-004 [BR-PLATFORM-014]: cancels a cert-manager issuer retry backoff", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		Expect(waitForCertManagerRetry(ctx, time.Hour)).To(MatchError(context.Canceled))
	})

	It("UT-INFRA-2602-DATASTORAGE-005 [BR-PLATFORM-014]: stops a canceled issuer before retrying", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var output strings.Builder

		err := ApplyCertManagerIssuer(ctx, filepath.Join(getProjectRoot(), "missing-kubeconfig"), &output)
		Expect(err).To(MatchError(ContainSubstring("apply clusterissuer: context canceled")))
		Expect(output.String()).NotTo(ContainSubstring("ClusterIssuer apply failed"))
	})

	It("UT-INFRA-2602-DATASTORAGE-003 [BR-PLATFORM-014]: renders the approved RSA signing Certificate contract", func() {
		manifest := BuildDemoDataStorageCertificateManifest("kubernaut-system")
		expectValidYAMLDocuments(manifest)

		Expect(manifest).To(ContainSubstring("apiVersion: cert-manager.io/v1"))
		Expect(manifest).To(ContainSubstring("kind: Certificate"))
		Expect(manifest).To(ContainSubstring("name: datastorage-signing-cert"))
		Expect(manifest).To(ContainSubstring("secretName: datastorage-signing-cert"))
		Expect(manifest).To(ContainSubstring("duration: 8760h"))
		Expect(manifest).To(ContainSubstring("renewBefore: 720h"))
		Expect(manifest).To(ContainSubstring("algorithm: RSA"))
		Expect(manifest).To(ContainSubstring("size: 2048"))
		Expect(manifest).To(ContainSubstring("rotationPolicy: Always"))
	})

	It("IT-INFRA-2602-SCOPE-005 [BR-PLATFORM-014]: wires lifecycle ownership only through the long-lived demo path", func() {
		fleetSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "fleet_e2e.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(fleetSource)).To(ContainSubstring("EnsureDemoMonitoringTLS("))
		Expect(string(fleetSource)).NotTo(ContainSubstring("ReplicateMonitoringTLS(ctx, kubeconfigPath, remoteKubeconfigPath"))

		demoSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "demo_operator.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(demoSource)).To(ContainSubstring("EnsureDemoDataStorageSigningCertificate("))
		Expect(string(demoSource)).To(ContainSubstring("EnsureOperatorApplicationTLSForDemo("))
	})

	It("IT-INFRA-MONITORING-VALIDITY-004 [BR-PLATFORM-014]: threads the validity flag from setup-demo-infra through the local monitoring path", func() {
		monitoringSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "monitoring_tls.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(monitoringSource)).To(ContainSubstring("func EnsureMonitoringTLS(ctx context.Context, kubeconfigPath, applicationNamespace, monitoringNamespace string, validity time.Duration, writer io.Writer) error {"))
		// The skip-if-exists guard stays first-class: an existing valid secret is never regenerated.
		Expect(string(monitoringSource)).To(ContainSubstring("if monitoringTLSReady(ctx, kubeconfigPath, applicationNamespace, monitoringNamespace, writer) {\n\t\treturn nil\n\t}"))
		Expect(string(monitoringSource)).To(ContainSubstring("generateMonitoringCAWithValidity(validity + time.Hour)"))
		Expect(string(monitoringSource)).NotTo(ContainSubstring("generateMonitoringCAWithValidity(24 * time.Hour)"))
		Expect(string(monitoringSource)).NotTo(ContainSubstring("time.Now().Add(24 * time.Hour)"))

		oidcSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "oidc_helm.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(oidcSource)).To(ContainSubstring("func SetupDemoMonitoringInfrastructure(ctx context.Context, kubeconfigPath string, monitoringTLSValidity time.Duration, writer io.Writer) error {"))
		Expect(string(oidcSource)).To(ContainSubstring("EnsureMonitoringTLS(ctx, kubeconfigPath, kubernautSystem, monitoringNamespace, monitoringTLSValidity, writer)"))

		fullpipelineSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "fullpipeline_e2e.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(fullpipelineSource)).To(ContainSubstring("EnsureMonitoringTLS(ctx, kubeconfigPath, namespace, monitoringNamespace, DefaultMonitoringTLSValidity, writer)"))

		effectivenessSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "effectivenessmonitor_e2e.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(effectivenessSource)).To(ContainSubstring("EnsureMonitoringTLS(ctx, kubeconfigPath, namespace, namespace, DefaultMonitoringTLSValidity, writer)"))

		mainSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "hack", "setup-demo-infra", "main.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(mainSource)).To(ContainSubstring(`fs.Duration("monitoring-tls-validity", infrastructure.DefaultMonitoringTLSValidity,`))
		Expect(string(mainSource)).To(ContainSubstring("setupLocalDemoInfrastructure(ctx, config.clusterName, config.kubeconfigPath, config.autonomous, config.monitoringTLSValidity)"))
		Expect(string(mainSource)).To(ContainSubstring("SetupDemoMonitoringInfrastructure(ctx, kubeconfigPath, monitoringTLSValidity, os.Stdout)"))
	})

	It("UT-INFRA-MONITORING-VALIDITY-001 [BR-PLATFORM-014]: defaults the monitoring CA and leaf to 30 days", func() {
		Expect(DefaultMonitoringTLSValidity).To(Equal(30 * 24 * time.Hour))

		issuedAt := time.Now()
		ca, err := generateMonitoringCAWithValidity(DefaultMonitoringTLSValidity + time.Hour)
		completedAt := time.Now()
		Expect(err).NotTo(HaveOccurred())
		Expect(ca.certificate.NotAfter).To(BeTemporally(">=", issuedAt.Add(DefaultMonitoringTLSValidity+time.Hour-time.Second)))
		Expect(ca.certificate.NotAfter).To(BeTemporally("<=", completedAt.Add(DefaultMonitoringTLSValidity+time.Hour)))

		leafIssuedAt := time.Now()
		leafCertPEM, leafKeyPEM, err := generateMonitoringLeafCertificate(ca, "monitoring", DefaultMonitoringTLSValidity)
		leafCompletedAt := time.Now()
		Expect(err).NotTo(HaveOccurred())
		leafBlock, _ := pem.Decode(leafCertPEM)
		Expect(leafBlock).NotTo(BeNil())
		leafCertificate, err := x509.ParseCertificate(leafBlock.Bytes)
		Expect(err).NotTo(HaveOccurred())
		Expect(leafCertificate.NotAfter).To(BeTemporally(">=", leafIssuedAt.Add(DefaultMonitoringTLSValidity-time.Second)))
		Expect(leafCertificate.NotAfter).To(BeTemporally("<=", leafCompletedAt.Add(DefaultMonitoringTLSValidity)))
		Expect(leafCertificate.NotAfter).To(BeTemporally("<", ca.certificate.NotAfter))
		matches, err := certificateSignedByCA(leafCertPEM, ca.certificate)
		Expect(err).NotTo(HaveOccurred())
		Expect(matches).To(BeTrue())
		Expect(leafKeyPEM).NotTo(BeEmpty())
	})

	It("UT-INFRA-MONITORING-VALIDITY-002 [BR-PLATFORM-014]: threads an explicit validity into both the CA and the leaf", func() {
		const validity = 48 * time.Hour

		issuedAt := time.Now()
		ca, err := generateMonitoringCAWithValidity(validity)
		completedAt := time.Now()
		Expect(err).NotTo(HaveOccurred())
		Expect(ca.certificate.NotAfter).To(BeTemporally(">=", issuedAt.Add(validity-time.Second)))
		Expect(ca.certificate.NotAfter).To(BeTemporally("<=", completedAt.Add(validity)))

		leafIssuedAt := time.Now()
		leafCertPEM, _, err := generateMonitoringLeafCertificate(ca, "monitoring", validity)
		leafCompletedAt := time.Now()
		Expect(err).NotTo(HaveOccurred())
		leafBlock, _ := pem.Decode(leafCertPEM)
		Expect(leafBlock).NotTo(BeNil())
		leafCertificate, err := x509.ParseCertificate(leafBlock.Bytes)
		Expect(err).NotTo(HaveOccurred())
		Expect(leafCertificate.NotAfter).To(BeTemporally(">=", leafIssuedAt.Add(validity-time.Second)))
		Expect(leafCertificate.NotAfter).To(BeTemporally("<=", leafCompletedAt.Add(validity)))
		Expect(leafCertificate.DNSNames).To(ContainElement("prometheus-svc.monitoring.svc.cluster.local"))
		matches, err := certificateSignedByCA(leafCertPEM, ca.certificate)
		Expect(err).NotTo(HaveOccurred())
		Expect(matches).To(BeTrue())
	})

	It("UT-INFRA-MONITORING-VALIDITY-003 [BR-PLATFORM-014]: rejects a non-positive or overflowing monitoring TLS validity before any cluster lookup", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		for _, validity := range []time.Duration{0, -time.Hour} {
			err := EnsureMonitoringTLS(ctx, filepath.Join(getProjectRoot(), "missing-kubeconfig"), "kubernaut-system", "monitoring", validity, io.Discard)
			Expect(err).To(MatchError("monitoring TLS validity must be positive"))
		}
		err := EnsureMonitoringTLS(ctx, filepath.Join(getProjectRoot(), "missing-kubeconfig"), "kubernaut-system", "monitoring", time.Duration(math.MaxInt64), io.Discard)
		Expect(err).To(MatchError("monitoring TLS validity is too large"))
	})

	It("IT-INFRA-2602-RELOAD-004 [BR-PLATFORM-014]: uses supported reload mechanisms for every certificate-consuming demo workload", func() {
		alertManagerManifest := buildDemoAlertManagerManifest("monitoring", "kubernaut-system", "token")
		expectValidYAMLDocuments(alertManagerManifest)
		Expect(alertManagerManifest).To(ContainSubstring(`secret.reloader.stakater.com/reload: "monitoring-tls"`))
		Expect(alertManagerManifest).To(ContainSubstring(`  labels:
    app: alertmanager
  annotations:
    secret.reloader.stakater.com/reload: "monitoring-tls"
spec:`))
		Expect(alertManagerManifest).NotTo(ContainSubstring("template:\n    metadata:\n      annotations:"))
		Expect(alertManagerManifest).To(ContainSubstring("name: monitoring-web-config"))
		Expect(alertManagerManifest).To(ContainSubstring("--web.config.file=/etc/monitoring-web-config/web-config.yml"))
		Expect(alertManagerManifest).To(ContainSubstring("mountPath: /etc/monitoring-web-config"))
		Expect(alertManagerManifest).NotTo(ContainSubstring("mountPath: /etc/monitoring-tls/web-config.yml"))

		shortLivedAlertManagerManifest := buildAlertManagerManifest("monitoring", "kubernaut-system", "token", true)
		Expect(shortLivedAlertManagerManifest).NotTo(ContainSubstring("secret.reloader.stakater.com/reload"))

		prometheusManifest, err := buildManagedPrometheusManifestWithOptionsChecked("monitoring", managedPrometheusOptions{
			clusterLabel:         "hub",
			alertManagerTarget:   "10.0.0.1:30903",
			prometheusName:       managedPrometheusName,
			statefulSetName:      managedPrometheusStatefulSet,
			tlsEnabled:           true,
			reloadOnSecretChange: true,
		})
		Expect(err).NotTo(HaveOccurred())
		expectValidYAMLDocuments(prometheusManifest)
		Expect(prometheusManifest).NotTo(ContainSubstring(`secret.reloader.stakater.com/reload: "monitoring-tls"`))
		Expect(prometheusManifest).NotTo(ContainSubstring("podMetadata:\n    annotations:"))

		demoSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "demo_operator.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(demoSource)).To(ContainSubstring("annotateDemoEffectivenessMonitorCertificateReload"))
		keycloakSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "keycloak_e2e.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(keycloakSource)).To(ContainSubstring("  namespace: %[2]s\n%[4]sspec:"))
		Expect(string(keycloakSource)).To(ContainSubstring("app: keycloak\n"))
		Expect(string(keycloakSource)).NotTo(ContainSubstring("app: keycloak%[4]s"))
		operatorTLSSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "operator_fleet_tls.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(operatorTLSSource)).To(ContainSubstring("patch := buildCertificateReloadPatch(secretName)"))
		Expect(string(operatorTLSSource)).NotTo(ContainSubstring("annotateDemoDataStorageCertificateReload"))
		Expect(buildCertificateReloadPatch("monitoring-client-ca")).To(Equal(`{"metadata":{"annotations":{"secret.reloader.stakater.com/reload":"monitoring-client-ca"}}}`))
		Expect(buildCertificateReloadPatch("monitoring-tls")).To(Equal(`{"metadata":{"annotations":{"secret.reloader.stakater.com/reload":"monitoring-tls"}}}`))
		prometheusOperatorSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "prometheus_operator.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(prometheusOperatorSource)).To(ContainSubstring("if err := annotateManagedPrometheusCertificateReload("))
		Expect(string(prometheusOperatorSource)).To(ContainSubstring(`"-p", buildCertificateReloadPatch(monitoringTLSSecretName),`))

		effectivenessSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "effectivenessmonitor_e2e.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(effectivenessSource)).NotTo(ContainSubstring("configmap.reloader.stakater.com/reload"))

		thanosSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "thanos_e2e.go"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(thanosSource)).To(ContainSubstring("--http.config=/etc/monitoring-web-config/web-config.yml"))
		Expect(string(thanosSource)).To(ContainSubstring(`  labels:
    app: thanos-querier
  annotations:
    secret.reloader.stakater.com/reload: "monitoring-tls"
spec:`))
		Expect(string(thanosSource)).NotTo(ContainSubstring("template:\n    metadata:\n      annotations:"))
		Expect(string(thanosSource)).To(ContainSubstring("mountPath: /etc/monitoring-web-config"))
		Expect(string(thanosSource)).NotTo(ContainSubstring("mountPath: /etc/monitoring-tls/web-config.yml"))
	})
})
