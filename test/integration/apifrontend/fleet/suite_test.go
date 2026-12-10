package fleet_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
)

type fleetEnvtestConnection struct {
	Host     string `json:"host"`
	CAData   []byte `json:"caData"`
	CertData []byte `json:"certData"`
	KeyData  []byte `json:"keyData"`
}

// fleetEnvtestPayload carries the hub envtest and a second, independent
// envtest API server that plays the remote fleet cluster for the kubectl
// routing specs (af_fleet_routing_test.go). Two API servers are needed so a
// read routed to the wrong cluster returns different data, not the same object.
type fleetEnvtestPayload struct {
	Hub    fleetEnvtestConnection `json:"hub"`
	Remote fleetEnvtestConnection `json:"remote"`
}

func newFleetEnvtestConnection(cfg *rest.Config) fleetEnvtestConnection {
	return fleetEnvtestConnection{
		Host:     cfg.Host,
		CAData:   cfg.CAData,
		CertData: cfg.CertData,
		KeyData:  cfg.KeyData,
	}
}

func (c fleetEnvtestConnection) restConfig() *rest.Config {
	return &rest.Config{
		Host: c.Host,
		TLSClientConfig: rest.TLSClientConfig{
			CAData:   c.CAData,
			CertData: c.CertData,
			KeyData:  c.KeyData,
		},
	}
}

var (
	fleetEnvtestServer *envtest.Environment
	fleetRESTConfig    *rest.Config
	fleetTypedClient   crclient.WithWatch
	fleetDynamicClient dynamic.Interface

	// remote fleet cluster for the kubectl routing specs
	fleetRemoteEnvtestServer *envtest.Environment
	fleetRemoteDynamicClient dynamic.Interface
)

func TestAFFleet(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "AF Fleet Integration Suite")
}

var _ = SynchronizedBeforeSuite(func() []byte {
	Expect(os.Getenv("KUBEBUILDER_ASSETS")).NotTo(BeEmpty(),
		"KUBEBUILDER_ASSETS must be provided by make test-integration-apifrontend")

	fleetEnvtestServer = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	restConfig, err := fleetEnvtestServer.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(restConfig).NotTo(BeNil())

	fleetRemoteEnvtestServer = &envtest.Environment{}
	remoteRESTConfig, err := fleetRemoteEnvtestServer.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(remoteRESTConfig.Host).NotTo(Equal(restConfig.Host))

	payload, err := json.Marshal(fleetEnvtestPayload{
		Hub:    newFleetEnvtestConnection(restConfig),
		Remote: newFleetEnvtestConnection(remoteRESTConfig),
	})
	Expect(err).NotTo(HaveOccurred())
	return payload
}, func(payload []byte) {
	var connections fleetEnvtestPayload
	Expect(json.Unmarshal(payload, &connections)).To(Succeed())
	fleetRESTConfig = connections.Hub.restConfig()

	scheme := runtime.NewScheme()
	Expect(corev1.AddToScheme(scheme)).To(Succeed())
	Expect(remediationv1.AddToScheme(scheme)).To(Succeed())

	var err error
	fleetTypedClient, err = crclient.NewWithWatch(fleetRESTConfig, crclient.Options{Scheme: scheme})
	Expect(err).NotTo(HaveOccurred())
	fleetDynamicClient, err = dynamic.NewForConfig(fleetRESTConfig)
	Expect(err).NotTo(HaveOccurred())
	fleetRemoteDynamicClient, err = dynamic.NewForConfig(connections.Remote.restConfig())
	Expect(err).NotTo(HaveOccurred())
})

var _ = SynchronizedAfterSuite(func() {}, func() {
	// Stop both API servers before asserting, so a failed Stop on one does
	// not leave the other's kube-apiserver and etcd running.
	var errs []error
	if fleetRemoteEnvtestServer != nil {
		errs = append(errs, fleetRemoteEnvtestServer.Stop())
	}
	if fleetEnvtestServer != nil {
		errs = append(errs, fleetEnvtestServer.Stop())
	}
	Expect(errors.Join(errs...)).To(Succeed())
})
