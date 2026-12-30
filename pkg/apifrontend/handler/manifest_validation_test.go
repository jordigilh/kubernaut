package handler_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	agentpkg "github.com/jordigilh/kubernaut/pkg/apifrontend/agent"
	kinfra "github.com/jordigilh/kubernaut/test/infrastructure"
	"github.com/jordigilh/kubernaut/test/infrastructure/rbacdocs"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gopkg.in/yaml.v3"
)

// repoRoot returns the project root by walking up from the test file location.
func repoRoot() string {
	_, f, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(f), "..", "..", "..")
}

// consoleReadCapabilities derives the console read adapters' grantable
// capability set from the production registry scanner, keeping only the
// console-read surface (DD-TEST-023). Fail-fast on scanner error AND on
// a vacuous result: an empty set (e.g. after a surface-constant rename)
// would silently break TC-A-RBAC-01a's fixture alignment while pointing
// the failure at fixture drift instead of the drift cause.
func consoleReadCapabilities() map[string]bool {
	registry, err := rbacdocs.ProductionAuthorizableTools(repoRoot())
	if err != nil {
		panic(fmt.Sprintf("failed to scan production tool registry: %v", err))
	}
	capabilities := map[string]bool{}
	for tool, surfaces := range registry {
		if slices.Contains(surfaces, "console-read") {
			capabilities[tool] = true
		}
	}
	if len(capabilities) == 0 {
		panic("no console-read capabilities found in the production registry; the console-read surface filter has drifted from the scanner's surface constant")
	}
	return capabilities
}

// ---------------------------------------------------------------------------
// TC-A-02: ServiceMonitor must produce job=apifrontend
// ---------------------------------------------------------------------------

var _ = Describe("ServiceMonitor manifest", func() {
	var smData map[string]interface{}

	BeforeEach(func() {
		path := filepath.Join(repoRoot(), "test", "fixtures", "kubernetes", "apifrontend", "base", "08-servicemonitor.yaml")
		raw, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred(), "failed to read ServiceMonitor YAML")
		Expect(yaml.Unmarshal(raw, &smData)).To(Succeed())
	})

	It("TC-A-02a: must set spec.jobLabel or include relabeling that produces job=apifrontend", func() {
		spec, ok := smData["spec"].(map[string]interface{})
		Expect(ok).To(BeTrue(), "spec missing from ServiceMonitor")

		// Option 1: spec.jobLabel is set
		jobLabel, hasJobLabel := spec["jobLabel"]

		// Option 2: endpoints[].relabelings set job label
		hasRelabeling := false
		if endpoints, ok := spec["endpoints"].([]interface{}); ok {
			for _, ep := range endpoints {
				epMap, ok := ep.(map[string]interface{})
				if !ok {
					continue
				}
				if relabelings, ok := epMap["relabelings"].([]interface{}); ok {
					for _, r := range relabelings {
						rMap, ok := r.(map[string]interface{})
						if !ok {
							continue
						}
						if rMap["targetLabel"] == "job" {
							hasRelabeling = true
						}
					}
				}
			}
		}

		Expect(hasJobLabel || hasRelabeling).To(BeTrue(),
			"ServiceMonitor must set spec.jobLabel or relabeling for job=apifrontend; "+
				"current jobLabel=%v, hasRelabeling=%v", jobLabel, hasRelabeling)
	})

	It("TC-A-02c: selector.matchLabels must be consistent with metadata", func() {
		spec, ok := smData["spec"].(map[string]interface{})
		Expect(ok).To(BeTrue(), "spec must be a map")
		selector, ok := spec["selector"].(map[string]interface{})
		Expect(ok).To(BeTrue(), "spec.selector must be a map")
		matchLabels, ok := selector["matchLabels"].(map[string]interface{})
		Expect(ok).To(BeTrue(), "spec.selector.matchLabels must be a map")
		Expect(matchLabels).To(HaveKey("app.kubernetes.io/name"))
	})
})

// ---------------------------------------------------------------------------
// TC-A-11: PromQL dependency latency must include dependency in by() clause
// ---------------------------------------------------------------------------

var _ = Describe("PrometheusRule manifest", func() {
	type alertRule struct {
		Alert       string            `yaml:"alert"`
		Expr        string            `yaml:"expr"`
		Annotations map[string]string `yaml:"annotations"`
	}
	type ruleGroup struct {
		Name  string      `yaml:"name"`
		Rules []alertRule `yaml:"rules"`
	}
	type prometheusRule struct {
		Spec struct {
			Groups []ruleGroup `yaml:"groups"`
		} `yaml:"spec"`
	}

	var pr prometheusRule

	BeforeEach(func() {
		path := filepath.Join(repoRoot(), "test", "fixtures", "kubernetes", "apifrontend", "base", "05-prometheusrule.yaml")
		raw, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(yaml.Unmarshal(raw, &pr)).To(Succeed())
	})

	It("TC-A-11b: ApifrontendDependencyLatencyHigh must use by(le, dependency)", func() {
		for _, g := range pr.Spec.Groups {
			for _, r := range g.Rules {
				if r.Alert == "ApifrontendDependencyLatencyHigh" {
					Expect(r.Expr).To(ContainSubstring("by (le, dependency)"),
						"ApifrontendDependencyLatencyHigh expr must aggregate by (le, dependency), got: %s", r.Expr)
					return
				}
			}
		}
		Fail("ApifrontendDependencyLatencyHigh alert not found in PrometheusRule")
	})

	It("TC-A-11c: all rules referencing labels.dependency must include dependency in by()", func() {
		for _, g := range pr.Spec.Groups {
			for _, r := range g.Rules {
				if strings.Contains(r.Annotations["description"], "{{ $labels.dependency }}") {
					Expect(r.Expr).To(ContainSubstring("dependency"),
						"alert %s references $labels.dependency in annotation but PromQL has no dependency in aggregation: %s",
						r.Alert, r.Expr)
				}
			}
		}
	})

	It("TC-A-02b: all expr fields must filter on job=apifrontend", func() {
		for _, g := range pr.Spec.Groups {
			for _, r := range g.Rules {
				if r.Expr == "" {
					continue
				}
				Expect(r.Expr).To(ContainSubstring(`job="apifrontend"`),
					"alert %s must filter on job=\"apifrontend\", expr: %s", r.Alert, r.Expr)
			}
		}
	})
})

// ---------------------------------------------------------------------------
// TC-A-RBAC-01: Tool names in the demo/E2E fixture role contract must match
// bridge registration. This pins the harness fixture (which roles and tools
// the demo lanes provision), not a platform expectation about operator role
// composition (#2716: operators compose their own capability roles).
// ---------------------------------------------------------------------------

var _ = Describe("RBAC tool name alignment", func() {
	registeredTools := map[string]bool{
		"kubernaut_list_remediations":              true,
		"kubernaut_get_remediation":                true,
		"kubernaut_approve":                        true,
		"kubernaut_list_approval_requests":         true,
		"kubernaut_get_approval_request":           true,
		"kubernaut_list_approval_request_evidence": true,
		"kubernaut_cancel_remediation":             true,
		"kubernaut_watch":                          true,
		"kubernaut_investigate":                    true,
		"kubernaut_select_workflow":                true,
		"kubernaut_discover_workflows":             true,
		"kubernaut_present_decision":               true,
		"kubernaut_list_workflows":                 true,
		"kubernaut_get_remediation_history":        true,
		"kubernaut_get_effectiveness":              true,
		"kubernaut_get_audit_trail":                true,
		"kubernaut_message":                        true,
		"kubernaut_complete":                       true,
		"kubernaut_complete_no_action":             true,
		"kubernaut_cancel":                         true,
		"kubernaut_status":                         true,
		"kubernaut_reconnect":                      true,
		"kubernaut_await_session":                  true,
		// Conditionally registered in the MCP bridge when cfg.PromClient !=
		// nil (mcp_bridge.go, DD-AF-005). Since #2713 unified the alert tool
		// name, this is also the A2A registration name -- one authorization
		// identity per capability on both surfaces.
		"kubernaut_list_alerts": true,
		// #2884 (BR-INTERACTIVE-012): registered on the follow-up MCP server
		// (mcp_followup.go) whenever the follow-up session class is wired;
		// authorized through the same persona definitions on the per-tool SAR
		// gate (parity-sync obligation, PR #2727).
		"kubernaut_followup_query": true,
	}

	// A2A-only internal tools registered in pkg/apifrontend/agent/root.go.
	// These are exposed via A2A (ADK) and authorized through the same persona
	// definitions but are NOT registered in the MCP bridge.
	a2aInternalTools := map[string]bool{
		"kubernaut_check_existing_remediation": true,
		"kubernaut_remediate":                  true,
		"kubernaut_get_alert_details":          true,
		"kubernaut_investigate_alert":          true,
	}

	// The console read adapters' capability constants (workflowread,
	// executionread, policyread, remediationcase — DD-TEST-023)
	// authorize console routes via the same kubernaut.ai/tools SAR;
	// granted like any other capability but not registered as an
	// agent/MCP tool. Derived from the production registry scanner so
	// this set cannot drift from the scanned adapters.
	readAdapterCapabilities := consoleReadCapabilities()

	// Agent-internal triage instruments (#2734, BR-INTERACTIVE-002): the four
	// kubectl/cluster-discovery tools are authorized via the acting user's
	// kubernaut_investigate grant in newRBACGuard (agent.IsInternalTriageTool)
	// and must NOT be grantable -- they must never appear in any persona
	// definition. The classification below is grounded against the production
	// set so name drift between the guard and this contract test fails CI.
	internalTriageTools := []string{
		"kubectl_get", "kubectl_list", "kubectl_list_events", "list_clusters",
	}

	allKnownTools := map[string]bool{}
	for k, v := range registeredTools {
		allKnownTools[k] = v
	}
	for k, v := range a2aInternalTools {
		allKnownTools[k] = v
	}
	for k, v := range readAdapterCapabilities {
		allKnownTools[k] = v
	}

	loadPersonas := func() map[string][]string {
		personas, err := kinfra.LoadPersonaTools()
		Expect(err).NotTo(HaveOccurred())
		return personas
	}

	It("TC-A-RBAC-01a: every tool in the fixture role contract must exist in bridge or A2A registration", func() {
		personas := loadPersonas()
		for persona, tools := range personas {
			for _, tool := range tools {
				Expect(allKnownTools).To(HaveKey(tool),
					"fixture role %q references tool %q which is not registered in mcp_bridge.go or agent/root.go", persona, tool)
			}
		}
	})

	It("TC-A-RBAC-01b: every registered MCP tool must appear in at least one fixture role bundle", func() {
		personas := loadPersonas()
		allPersonaTools := map[string]bool{}
		for _, tools := range personas {
			for _, t := range tools {
				allPersonaTools[t] = true
			}
		}
		for tool := range registeredTools {
			Expect(allPersonaTools).To(HaveKey(tool),
				"registered tool %q has no grant in the fixture role contract (operators compose their own roles; this pin only keeps the demo/E2E fixture complete)", tool)
		}
	})

	It("TC-A-RBAC-01d: every A2A internal tool must appear in at least one fixture role bundle", func() {
		personas := loadPersonas()
		allPersonaTools := map[string]bool{}
		for _, tools := range personas {
			for _, t := range tools {
				allPersonaTools[t] = true
			}
		}
		for tool := range a2aInternalTools {
			Expect(allPersonaTools).To(HaveKey(tool),
				"A2A internal tool %q has no grant in the fixture role contract", tool)
		}
	})

	It("TC-A-RBAC-01e: agent-internal triage tools must not be grantable by any fixture role (#2734, BR-INTERACTIVE-002, AC-6)", func() {
		for _, t := range internalTriageTools {
			Expect(agentpkg.IsInternalTriageTool(t)).To(BeTrue(),
				"#2734: %q must be classified as internal in agent.IsInternalTriageTool -- the guard and this contract test have drifted", t)
		}
		personas := loadPersonas()
		for persona, tools := range personas {
			for _, t := range tools {
				Expect(t).NotTo(BeElementOf(internalTriageTools),
					"fixture role %q grants agent-internal triage tool %q -- these tools are not user-grantable (#2734); "+
						"authorizing kubernaut_investigate authorizes the agent's evidence gathering as a whole", persona, t)
			}
		}
	})

	It("TC-A-RBAC-01c: fixture role bundles must use kubernaut_present_decision (MCP bridge name)", func() {
		foundCanonicalName := false
		for persona, tools := range loadPersonas() {
			Expect(tools).NotTo(ContainElement("present_decision"),
				"fixture role %q must not use the bare MCP tool name", persona)
			if slices.Contains(tools, "kubernaut_present_decision") {
				foundCanonicalName = true
			}
		}
		Expect(foundCanonicalName).To(BeTrue(), "at least one fixture role bundle must use the registered MCP bridge tool name")
	})
})

// ---------------------------------------------------------------------------
// TC-P1-09: NetworkPolicy Prometheus egress targets monitoring namespace
// ---------------------------------------------------------------------------

var _ = Describe("NetworkPolicy manifest", func() {
	type networkPolicy struct {
		Spec struct {
			Egress []struct {
				To []struct {
					NamespaceSelector struct {
						MatchLabels map[string]string `yaml:"matchLabels"`
					} `yaml:"namespaceSelector"`
				} `yaml:"to"`
				Ports []struct {
					Port int `yaml:"port"`
				} `yaml:"ports"`
			} `yaml:"egress"`
		} `yaml:"spec"`
	}

	var np networkPolicy

	BeforeEach(func() {
		path := filepath.Join(repoRoot(), "test", "fixtures", "kubernetes", "apifrontend", "base", "06-networkpolicy.yaml")
		raw, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(yaml.Unmarshal(raw, &np)).To(Succeed())
	})

	It("TC-P1-09a: Prometheus egress rule targets monitoring namespace", func() {
		found := false
		for _, rule := range np.Spec.Egress {
			isPrometheusPort := false
			for _, p := range rule.Ports {
				if p.Port == 9090 {
					isPrometheusPort = true
					break
				}
			}
			if !isPrometheusPort {
				continue
			}
			for _, to := range rule.To {
				ns := to.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]
				Expect(ns).To(Equal("monitoring"),
					"Prometheus egress (port 9090) must target 'monitoring' namespace, got %q", ns)
				found = true
			}
		}
		Expect(found).To(BeTrue(), "no egress rule found for port 9090")
	})

	It("TC-P1-09b: Prometheus namespace matches config reference", func() {
		configPath := filepath.Join(repoRoot(), "test", "fixtures", "kubernetes", "apifrontend", "base", "config.yaml")
		configRaw, err := os.ReadFile(configPath)
		Expect(err).NotTo(HaveOccurred())
		configText := string(configRaw)

		for _, rule := range np.Spec.Egress {
			isPrometheusPort := false
			for _, p := range rule.Ports {
				if p.Port == 9090 {
					isPrometheusPort = true
					break
				}
			}
			if !isPrometheusPort {
				continue
			}
			for _, to := range rule.To {
				ns := to.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]
				Expect(configText).To(ContainSubstring(ns),
					"NetworkPolicy Prometheus namespace %q not found in config.yaml", ns)
			}
		}
	})
})

// ---------------------------------------------------------------------------
// UT-AF-1226-030/031: Impersonation ClusterRole must not include serviceaccounts
// ---------------------------------------------------------------------------

var _ = Describe("Impersonation ClusterRole manifests", func() {
	// #2827: the fixture is a multi-document manifest (ClusterRole, Role,
	// bindings). The guard must see every document: an impersonation rule
	// hiding in any one of them is equally disallowed.
	readManifestRules := func(path string) []map[string]interface{} {
		raw, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred(), "failed to read %s", path)
		var rules []map[string]interface{}
		for _, doc := range strings.Split(string(raw), "---") {
			doc = strings.TrimSpace(doc)
			if doc == "" {
				continue
			}
			var parsed map[string]interface{}
			Expect(yaml.Unmarshal([]byte(doc), &parsed)).To(Succeed(), "failed to parse a document of %s", path)
			rulesRaw, ok := parsed["rules"].([]interface{})
			if !ok {
				continue // binding documents carry no rules
			}
			for _, r := range rulesRaw {
				rm, ok := r.(map[string]interface{})
				Expect(ok).To(BeTrue())
				rules = append(rules, rm)
			}
		}
		Expect(rules).NotTo(BeEmpty(), "rules missing from %s", path)
		return rules
	}

	hasServiceAccounts := func(rules []map[string]interface{}) bool {
		for _, rule := range rules {
			verbs, ok := rule["verbs"].([]interface{})
			if !ok {
				continue
			}
			isImpersonate := false
			for _, v := range verbs {
				if v == "impersonate" {
					isImpersonate = true
					break
				}
			}
			if !isImpersonate {
				continue
			}
			resources, ok := rule["resources"].([]interface{})
			if !ok {
				continue
			}
			for _, r := range resources {
				if r == "serviceaccounts" {
					return true
				}
			}
		}
		return false
	}

	It("UT-AF-1226-031: AF RBAC fixture (all documents) must not include serviceaccounts in impersonation", func() {
		path := filepath.Join(repoRoot(), "test", "fixtures", "kubernetes", "apifrontend", "base", "02-rbac.yaml")
		rules := readManifestRules(path)
		Expect(hasServiceAccounts(rules)).To(BeFalse(),
			"APIFrontend RBAC fixture must not include serviceaccounts in impersonation rules")
	})
})

// ---------------------------------------------------------------------------
// TC-P3-07: Dockerfile native certified FIPS module (MED-10, BAC-14)
// ---------------------------------------------------------------------------

var _ = Describe("Dockerfile FIPS Compliance", func() {
	It("TC-P3-07a: Dockerfile selects the certified Go Cryptographic Module", func() {
		dockerfilePath := filepath.Join(repoRoot(), "docker", "apifrontend.Dockerfile")
		content, err := os.ReadFile(dockerfilePath)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(content)).To(ContainSubstring("ENV GOFIPS140=certified"),
			"TC-P3-07a: Dockerfile must select the certified Go Cryptographic Module")
	})

	It("TC-P3-07b: production build uses the certified Go FIPS mode", func() {
		dockerfilePath := filepath.Join(repoRoot(), "docker", "apifrontend.Dockerfile")
		content, err := os.ReadFile(dockerfilePath)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(content)).To(ContainSubstring("GOFIPS140=certified go build"),
			"TC-P3-07b: production build must use the certified Go FIPS module")
		Expect(string(content)).NotTo(ContainSubstring("GOEXPERIMENT=boringcrypto"),
			"TC-P3-07b: production build must not enable the incompatible legacy BoringCrypto experiment")
	})

	It("TC-P3-07c: Dockerfile uses a writable Go build cache", func() {
		dockerfilePath := filepath.Join(repoRoot(), "docker", "apifrontend.Dockerfile")
		content, err := os.ReadFile(dockerfilePath)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(content)).To(ContainSubstring("ENV GOCACHE=/tmp/go-build-cache"),
			"TC-P3-07c: Dockerfile must place the Go build cache in a writable path")
	})
})
