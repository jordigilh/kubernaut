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

package executor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"sigs.k8s.io/controller-runtime/pkg/client"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/datastorage/models"
	"github.com/jordigilh/kubernaut/pkg/fleet"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// CredentialTypeField represents a single input field definition for an AWX credential type.
type CredentialTypeField struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Type      string `json:"type"`
	Secret    bool   `json:"secret,omitempty"`
	Multiline bool   `json:"multiline,omitempty"`
}

// CredentialTypeInputs defines the input schema for an AWX credential type.
type CredentialTypeInputs struct {
	Fields []CredentialTypeField `json:"fields"`
}

// CredentialTypeInjectors defines how AWX injects credential values into jobs.
// File templates are rendered by AWX's Jinja2 engine and written to temp files.
// Env vars reference either Jinja2 placeholders or tower.filename.* paths.
type CredentialTypeInjectors struct {
	File map[string]string `json:"file,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
}

// AWXJobClient defines AWX/AAP job-template operations: launching jobs
// (with or without injected credentials), polling/cancelling, and template
// lookup. Split out from AWXClient for ISP (GO-ANTIPATTERN-AUDIT-2026-07-01
// Phase 5).
type AWXJobClient interface {
	LaunchJobTemplate(ctx context.Context, templateID int, extraVars map[string]interface{}) (int, error)
	LaunchJobTemplateWithCreds(ctx context.Context, templateID int, extraVars map[string]interface{}, credentialIDs []int) (int, error)
	LaunchJobTemplateWithLabels(ctx context.Context, templateID int, extraVars map[string]interface{}, credentialIDs []int, labels []string) (int, error)
	GetJobStatus(ctx context.Context, jobID int) (*AWXJobStatus, error)
	FindJobsByLabel(ctx context.Context, label string) ([]AWXJobStatus, error)
	GetJobTemplate(ctx context.Context, templateID int) (*AWXJobTemplate, error)
	CancelJob(ctx context.Context, jobID int) error
	FindJobTemplateByName(ctx context.Context, name string) (int, error)
}

// AWXCredentialClient defines AWX/AAP credential-type and credential
// lifecycle operations for dependencies.secrets injection (BR-WE-015). The
// executor dynamically creates AWX credential types per unique K8s Secret
// name, then creates ephemeral credentials per WFE execution and cleans
// them up after completion. Split out from AWXClient for ISP
// (GO-ANTIPATTERN-AUDIT-2026-07-01 Phase 5).
type AWXCredentialClient interface {
	CreateCredentialType(ctx context.Context, name string, inputs CredentialTypeInputs, injectors CredentialTypeInjectors) (int, error)
	FindCredentialTypeByName(ctx context.Context, name string) (int, error)
	FindCredentialTypeByKind(ctx context.Context, kind string, managed bool) (int, error)
	CreateCredential(ctx context.Context, name string, credTypeID, orgID int, inputs map[string]string) (int, error)
	DeleteCredential(ctx context.Context, credentialID int) error
	GetJobTemplateCredentials(ctx context.Context, templateID int) ([]int, error)
}

// AWXClient composes the job and credential role interfaces for
// AnsibleExecutor's single AWXClient dependency (AWXHTTPClient in
// production). Kept as a named union — rather than inlining the two
// interfaces at the call site — so existing implementers/mocks (which
// already implement every method) need no changes
// (GO-ANTIPATTERN-AUDIT-2026-07-01 Phase 5; see docs/architecture/audits
// for rationale). Mocked in unit tests; real implementation provided by
// AWXHTTPClient.
type AWXClient interface {
	AWXJobClient
	AWXCredentialClient
}

// AWXJobStatus represents the status response from AWX GET /api/v2/jobs/{id}/
type AWXJobStatus struct {
	ID           int    `json:"id"`
	Status       string `json:"status"`
	Failed       bool   `json:"failed"`
	ResultStdout string `json:"result_stdout,omitempty"`
}

// AWXJobTemplate contains the launch capabilities required for safe label
// based recovery after an ambiguous AWX launch response.
type AWXJobTemplate struct {
	ID                int  `json:"id"`
	AskLabelsOnLaunch bool `json:"ask_labels_on_launch"`
	JobSliceCount     int  `json:"job_slice_count"`
	// Organization is the AWX organization owning the template; launch
	// labels are organization-scoped and are created inside it. #2588.
	Organization int `json:"organization"`
}

const (
	credentialTypePrefix = "kubernaut-secret-"
	credentialPrefix     = "kubernaut-ephemeral-"

	// K8s credential injection (#497, #500, #552).
	// The built-in AWX type was extended for Job Template use in ansible/awx#7629.
	// v2 uses kubeconfig-file injection instead of env vars (#552).
	k8sBuiltinCredTypeName    = "OpenShift or Kubernetes API Bearer Token"
	k8sFallbackCredTypeName   = "kubernaut-k8s-bearer-token"
	k8sFallbackCredTypeNameV2 = "kubernaut-k8s-bearer-token-v2"
	k8sCredentialPrefix       = "kubernaut-k8s-"

	inClusterTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	inClusterCAPath    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"

	// kubeconfigTemplate is a Jinja2 template rendered by AWX when injecting
	// credentials into an Ansible job. It generates a standard kubeconfig file
	// that kubernetes.core modules read via K8S_AUTH_KUBECONFIG. The template
	// conditionally uses certificate-authority-data or insecure-skip-tls-verify
	// depending on whether ssl_ca_cert is supplied.
	kubeconfigTemplate = `apiVersion: v1
kind: Config
clusters:
- cluster:
    server: {{host}}
{% if ssl_ca_cert %}
    certificate-authority-data: {{ssl_ca_cert | b64encode}}
{% else %}
    insecure-skip-tls-verify: true
{% endif %}
  name: target
contexts:
- context:
    cluster: target
    user: kubernaut
  name: default
current-context: default
users:
- name: kubernaut
  user:
    token: {{bearer_token}}`
)

// InClusterCredentials holds Kubernetes API credentials read from the
// controller's in-cluster service account mount.
type InClusterCredentials struct {
	Host   string
	Token  string
	CACert string
}

// ReadInClusterCredentials reads the controller's own K8s API credentials
// from the standard in-cluster mount paths. The token is read fresh on each
// call because projected tokens are rotated by the kubelet.
func ReadInClusterCredentials() (*InClusterCredentials, error) {
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, fmt.Errorf("in-cluster environment not detected: KUBERNETES_SERVICE_HOST or KUBERNETES_SERVICE_PORT not set")
	}

	token, err := os.ReadFile(inClusterTokenPath)
	if err != nil {
		return nil, fmt.Errorf("read in-cluster token from %s: %w", inClusterTokenPath, err)
	}

	caCert, err := os.ReadFile(inClusterCAPath)
	if err != nil {
		return nil, fmt.Errorf("read in-cluster CA cert from %s: %w", inClusterCAPath, err)
	}

	return &InClusterCredentials{
		Host:   fmt.Sprintf("https://%s:%s", host, port),
		Token:  string(token),
		CACert: string(caCert),
	}, nil
}

// AnsibleExecutor implements the Executor interface for AWX/AAP workflow execution.
// BR-WE-015: Launches AWX Job Templates and tracks execution status via the AWX REST API.
type AnsibleExecutor struct {
	AWXClient      AWXClient
	K8sClient      client.Client
	Clientset      kubernetes.Interface
	OrganizationID int
	Logger         logr.Logger

	// InClusterCredentialsFn reads K8s API credentials from the controller's
	// service account mount. Replaceable for unit testing.
	InClusterCredentialsFn func() (*InClusterCredentials, error)
}

// NewAnsibleExecutor creates a new AnsibleExecutor with the given AWX client.
// k8sClient is used to read K8s Secrets (dependencies.secrets) and update WFE status.
// clientset is used for TokenRequest API calls (Issue #501).
// orgID is the AWX organization ID for ephemeral credential creation.
func NewAnsibleExecutor(awxClient AWXClient, k8sClient client.Client, clientset kubernetes.Interface, orgID int, logger logr.Logger) *AnsibleExecutor {
	if orgID <= 0 {
		orgID = 1
	}
	return &AnsibleExecutor{
		AWXClient:              awxClient,
		K8sClient:              k8sClient,
		Clientset:              clientset,
		OrganizationID:         orgID,
		Logger:                 logger.WithName("ansible-executor"),
		InClusterCredentialsFn: ReadInClusterCredentials,
	}
}

// Engine returns "ansible".
func (a *AnsibleExecutor) Engine() string {
	return "ansible"
}

// Create launches an AWX Job Template from the WFE spec.
// DD-WE-006: When opts.Dependencies contains secrets, the executor reads them from
// Kubernetes, creates ephemeral AWX credentials, and attaches them to the job launch.
func (a *AnsibleExecutor) Create(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	namespace string,
	opts CreateOptions,
) (*CreateResult, error) {
	// DD-FLEET-007 (#1761): the ansible engine does not support remote (fleet)
	// execution. Live spikes against both candidate remote paths (AAP MCP
	// Server, tower.ansible.com Resource Operator CRDs) each surfaced
	// independent, confirmed blockers -- see DD-FLEET-007 for the full
	// evidence and rationale. Fail closed here, before any AWX/AAP
	// interaction, rather than silently executing against the hub cluster.
	// The reserved hub-local sentinel identifies the hub cluster and is
	// executable like the empty identity (#2792, DD-AF-022).
	if wfe.Spec.ClusterID != "" && wfe.Spec.ClusterID != fleet.ReservedHubClusterID {
		return nil, fmt.Errorf(
			"ansible engine does not support remote execution: cannot target cluster %q (see DD-FLEET-007)",
			wfe.Spec.ClusterID,
		)
	}

	// A persisted label means a previous launch request may have succeeded even
	// though its response was lost. Recover that job before resolving any other
	// AWX launch inputs instead of launching a duplicate. A missing or ambiguous
	// match fails closed.
	if wfe.Status.AWXLaunchLabel != "" {
		jobID, recoveryErr := a.findAWXJobByLabel(ctx, wfe.Status.AWXLaunchLabel)
		if recoveryErr != nil {
			return nil, fmt.Errorf("recover AWX job for launch label %q: %w", wfe.Status.AWXLaunchLabel, recoveryErr)
		}
		return &CreateResult{ResourceName: fmt.Sprintf("awx-job-%d", jobID)}, nil
	}

	cfg, err := a.parseEngineConfig(wfe)
	if err != nil {
		return nil, fmt.Errorf("parse ansible engineConfig: %w", err)
	}

	templateID, err := a.resolveJobTemplate(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("resolve AWX job template: %w", err)
	}
	if err := a.validateAWXJobTemplate(ctx, templateID); err != nil {
		return nil, err
	}

	extraVars, err := a.buildAnsibleExtraVars(wfe, opts)
	if err != nil {
		return nil, fmt.Errorf("build ansible extra_vars: %w", err)
	}

	if err := a.injectDependencyConfigMaps(ctx, opts.Dependencies, namespace, extraVars); err != nil {
		return nil, fmt.Errorf("inject dependency configmaps: %w", err)
	}

	credentialIDs, ephemeralCredentialIDs, warnings, err := a.resolveAnsibleCredentials(ctx, wfe, namespace, opts, templateID)
	if err != nil {
		return nil, err
	}

	launchLabel, err := a.ensureAWXLaunchLabel(ctx, wfe)
	if err != nil {
		a.cleanupCredentialIDs(ctx, wfe.Name, ephemeralCredentialIDs)
		return nil, err
	}
	if len(ephemeralCredentialIDs) > 0 {
		if err := a.storeCredentialIDs(ctx, wfe, ephemeralCredentialIDs); err != nil {
			a.cleanupCredentialIDs(ctx, wfe.Name, ephemeralCredentialIDs)
			return nil, fmt.Errorf("persist ephemeral AWX credential IDs before launch: %w", err)
		}
	}

	jobID, err := a.launchAnsibleJob(ctx, wfe, templateID, extraVars, credentialIDs, ephemeralCredentialIDs, launchLabel)
	if err != nil {
		return nil, err
	}

	return &CreateResult{
		ResourceName: fmt.Sprintf("awx-job-%d", jobID),
		Warnings:     warnings,
	}, nil
}

// buildAnsibleExtraVars filters the WFE's declared parameters into AWX
// extra_vars and unconditionally overwrites the WFE_*/RR_* execution
// context keys AFTER filtering, intentionally taking precedence over any
// user-supplied values with the same keys to prevent spoofing of execution
// context metadata via schema params. Extracted from Create (Wave 6 6e-ii
// GREEN: funlen remediation) — pure code motion, no behavior change.
func (a *AnsibleExecutor) buildAnsibleExtraVars(wfe *workflowexecutionv1alpha1.WorkflowExecution, opts CreateOptions) (map[string]interface{}, error) {
	filterLogger := a.Logger.WithValues("wfe", wfe.Name, "workflowID", wfe.Spec.WorkflowRef.WorkflowID)
	filteredParams := FilterDeclaredTypedParameters(wfe.Spec.Parameters, opts.DeclaredParameterNames, filterLogger)
	extraVars, err := BuildExtraVars(filteredParams)
	if err != nil {
		return nil, err
	}
	if extraVars == nil {
		extraVars = make(map[string]interface{})
	}
	extraVars["WFE_NAME"] = wfe.Name
	extraVars["WFE_NAMESPACE"] = wfe.Namespace
	extraVars["RR_NAME"] = wfe.Spec.RemediationRequestRef.Name
	extraVars["RR_NAMESPACE"] = wfe.Spec.RemediationRequestRef.Namespace
	return extraVars, nil
}

// resolveAnsibleCredentials injects dependency secrets and the per-workflow
// K8s credential (Issue #501: TokenRequest when WorkflowRef.ServiceAccountName is
// set, falling back to in-cluster creds otherwise), then merges in any
// credentials already attached to the AWX job template so the launch call
// carries the full credential set. A K8s credential injection failure is
// fatal only when the operator explicitly requested per-workflow
// credentials; otherwise it degrades to a warning (playbooks using
// kubernetes.core simply won't authenticate). Extracted from Create (Wave 6
// 6e-ii GREEN: funlen remediation) — pure code motion, no behavior change.
func (a *AnsibleExecutor) resolveAnsibleCredentials(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, namespace string, opts CreateOptions, templateID int) ([]int, []int, []Warning, error) {
	ephemeralCredentialIDs, err := a.injectDependencySecrets(ctx, opts.Dependencies, namespace, wfe.Name)
	if err != nil {
		a.cleanupCredentialIDs(ctx, wfe.Name, ephemeralCredentialIDs)
		return nil, nil, nil, fmt.Errorf("inject dependency secrets: %w", err)
	}

	// Issue #501: injectK8sCredential now uses TokenRequest when
	// WorkflowRef.ServiceAccountName is set, falling back to in-cluster creds.
	var warnings []Warning
	k8sCredID, k8sWarnings, k8sErr := a.injectK8sCredential(ctx, wfe, namespace)
	if k8sErr != nil {
		if wfe.Spec.WorkflowRef.ServiceAccountName != "" {
			// Hard failure: operator explicitly requested per-workflow credentials.
			a.cleanupCredentialIDs(ctx, wfe.Name, ephemeralCredentialIDs)
			return nil, nil, nil, fmt.Errorf("inject per-workflow K8s credential: %w", k8sErr)
		}
		a.Logger.Error(k8sErr, "Failed to inject K8s credential — playbooks using kubernetes.core will not authenticate",
			"wfe", wfe.Name)
	} else {
		ephemeralCredentialIDs = append(ephemeralCredentialIDs, k8sCredID)
		warnings = append(warnings, k8sWarnings...)
	}

	credentialIDs := append([]int(nil), ephemeralCredentialIDs...)
	if len(ephemeralCredentialIDs) > 0 {
		templateCreds, tcErr := a.AWXClient.GetJobTemplateCredentials(ctx, templateID)
		if tcErr != nil {
			a.Logger.Error(tcErr, "Failed to fetch template credentials, launching with ephemeral only",
				"templateID", templateID)
		} else {
			credentialIDs = mergeCredentialIDs(templateCreds, credentialIDs)
		}
	}

	return credentialIDs, ephemeralCredentialIDs, warnings, nil
}

// launchAnsibleJob launches the AWX job template (with or without ephemeral
// credentials attached), cleaning up any already-created ephemeral
// credentials if the launch itself fails, and persists the credential IDs
// onto the WFE status for later cleanup on success. Extracted from Create
// (Wave 6 6e-ii GREEN: funlen remediation) — pure code motion, no behavior
// change.
func (a *AnsibleExecutor) launchAnsibleJob(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, templateID int, extraVars map[string]interface{}, credentialIDs, ephemeralCredentialIDs []int, launchLabel string) (int, error) {
	a.Logger.Info("Launching AWX job",
		"templateID", templateID,
		"wfe", wfe.Name,
		"totalCredentials", len(credentialIDs),
	)

	jobID, err := a.AWXClient.LaunchJobTemplateWithLabels(ctx, templateID, extraVars, credentialIDs, []string{launchLabel})
	if err != nil {
		if !errors.Is(err, ErrAWXLaunchRecoveryPending) {
			a.cleanupCredentialIDs(ctx, wfe.Name, ephemeralCredentialIDs)
		}
		return 0, fmt.Errorf("launch AWX job template %d: %w", templateID, err)
	}

	return jobID, nil
}

// ensureAWXLaunchLabel persists the recovery identity before the AWX launch
// request. Synthetic unit fixtures have no Kubernetes UID; production WFEs do,
// so only production objects require the status-subresource write here.
func (a *AnsibleExecutor) ensureAWXLaunchLabel(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution) (string, error) {
	if wfe.Status.AWXLaunchLabel != "" {
		return wfe.Status.AWXLaunchLabel, nil
	}

	label := awxLaunchLabelPrefix + uuid.New().String()
	wfe.Status.AWXLaunchLabel = label
	if a.K8sClient == nil || wfe.UID == "" {
		return label, nil
	}
	if err := a.K8sClient.Status().Update(ctx, wfe); err != nil {
		return "", fmt.Errorf("persist AWX launch label: %w", err)
	}
	return label, nil
}

func (a *AnsibleExecutor) findAWXJobByLabel(ctx context.Context, launchLabel string) (int, error) {
	jobs, err := a.AWXClient.FindJobsByLabel(ctx, launchLabel)
	if err != nil {
		return 0, fmt.Errorf("discover AWX jobs by launch label: %w", err)
	}
	switch len(jobs) {
	case 0:
		return 0, fmt.Errorf("%w: no AWX jobs match launch label %q", ErrAWXLaunchRecoveryPending, launchLabel)
	case 1:
		if jobs[0].ID <= 0 {
			return 0, fmt.Errorf("AWX job match for launch label %q has invalid ID %d", launchLabel, jobs[0].ID)
		}
		return jobs[0].ID, nil
	default:
		return 0, fmt.Errorf("multiple AWX jobs (%d) match launch label %q", len(jobs), launchLabel)
	}
}

func (a *AnsibleExecutor) resolveAWXJobID(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution) (int, error) {
	if wfe.Status.ExecutionRef != nil {
		return parseAWXJobID(wfe.Status.ExecutionRef.Name)
	}
	if wfe.Status.AWXLaunchLabel == "" {
		return 0, fmt.Errorf("no execution ref or AWX launch label set on WFE %s/%s", wfe.Namespace, wfe.Name)
	}
	jobID, err := a.findAWXJobByLabel(ctx, wfe.Status.AWXLaunchLabel)
	if err != nil {
		return 0, err
	}
	wfe.Status.ExecutionRef = &corev1.LocalObjectReference{Name: fmt.Sprintf("awx-job-%d", jobID)}
	return jobID, nil
}

// injectDependencySecrets reads K8s Secrets declared in dependencies, creates
// dynamic AWX credential types and ephemeral credentials, and returns the
// credential IDs to attach to the AWX job launch.
func (a *AnsibleExecutor) injectDependencySecrets(
	ctx context.Context,
	deps *models.WorkflowDependencies,
	namespace string,
	wfeName string,
) ([]int, error) {
	if deps == nil || len(deps.Secrets) == 0 {
		return nil, nil
	}

	var credentialIDs []int

	for _, dep := range deps.Secrets {
		var secret corev1.Secret
		if err := a.K8sClient.Get(ctx, client.ObjectKey{
			Name:      dep.Name,
			Namespace: namespace,
		}, &secret); err != nil {
			return credentialIDs, fmt.Errorf("read dependency secret %q in %q: %w", dep.Name, namespace, err)
		}

		credTypeID, err := a.ensureCredentialType(ctx, dep.Name, secret.Data)
		if err != nil {
			return credentialIDs, fmt.Errorf("ensure credential type for secret %q: %w", dep.Name, err)
		}

		inputs := make(map[string]string, len(secret.Data))
		for k, v := range secret.Data {
			inputs[k] = string(v)
		}

		credName := fmt.Sprintf("%s%s-%s", credentialPrefix, dep.Name, wfeName)
		credID, err := a.AWXClient.CreateCredential(ctx, credName, credTypeID, a.OrganizationID, inputs)
		if err != nil {
			return credentialIDs, fmt.Errorf("create ephemeral credential for secret %q: %w", dep.Name, err)
		}

		a.Logger.Info("Created ephemeral AWX credential",
			"secret", dep.Name, "credentialID", credID, "credentialType", credTypeID)
		credentialIDs = append(credentialIDs, credID)
	}

	return credentialIDs, nil
}

// injectDependencyConfigMaps reads K8s ConfigMaps declared in dependencies and
// merges their data into extra_vars with a KUBERNAUT_CONFIGMAP_{NAME}_{KEY} prefix.
// ConfigMaps are non-sensitive, so they use AWX extra_vars (not credentials).
func (a *AnsibleExecutor) injectDependencyConfigMaps(
	ctx context.Context,
	deps *models.WorkflowDependencies,
	namespace string,
	extraVars map[string]interface{},
) error {
	if deps == nil || len(deps.ConfigMaps) == 0 {
		return nil
	}

	for _, dep := range deps.ConfigMaps {
		var cm corev1.ConfigMap
		if err := a.K8sClient.Get(ctx, client.ObjectKey{
			Name:      dep.Name,
			Namespace: namespace,
		}, &cm); err != nil {
			return fmt.Errorf("read dependency configmap %q in %q: %w", dep.Name, namespace, err)
		}

		prefix := "KUBERNAUT_CONFIGMAP_" + sanitizeEnvSegment(dep.Name) + "_"
		for k, v := range cm.Data {
			extraVars[prefix+sanitizeEnvSegment(k)] = v
		}

		a.Logger.Info("Injected ConfigMap data into extra_vars",
			"configMap", dep.Name, "keyCount", len(cm.Data))
	}

	return nil
}

// ensureCredentialType finds or creates an AWX credential type for the given
// K8s Secret name. The credential type's env injector maps each secret key to
// KUBERNAUT_SECRET_{SECRET_NAME}_{KEY}.
func (a *AnsibleExecutor) ensureCredentialType(
	ctx context.Context,
	secretName string,
	secretData map[string][]byte,
) (int, error) {
	typeName := credentialTypePrefix + secretName

	id, err := a.AWXClient.FindCredentialTypeByName(ctx, typeName)
	if err == nil {
		return id, nil
	}

	envPrefix := "KUBERNAUT_SECRET_" + sanitizeEnvSegment(secretName) + "_"

	fields := make([]CredentialTypeField, 0, len(secretData))
	envMap := make(map[string]string, len(secretData))

	for key := range secretData {
		fields = append(fields, CredentialTypeField{
			ID:     key,
			Label:  key,
			Type:   "string",
			Secret: true,
		})
		envMap[envPrefix+sanitizeEnvSegment(key)] = "{{" + key + "}}"
	}

	inputs := CredentialTypeInputs{Fields: fields}
	injectors := CredentialTypeInjectors{Env: envMap}

	id, err = a.AWXClient.CreateCredentialType(ctx, typeName, inputs, injectors)
	if err != nil {
		return 0, fmt.Errorf("create AWX credential type %q: %w", typeName, err)
	}

	a.Logger.Info("Created AWX credential type", "name", typeName, "id", id)
	return id, nil
}

// resolveK8sCredentialTypeID finds the AWX credential type suitable for injecting
// K8S_AUTH_* environment variables into the playbook execution environment.
//
// Strategy (5-step, #552):
//  1. FindCredentialTypeByName(k8sBuiltinCredTypeName)   → return if found
//  2. FindCredentialTypeByKind("kubernetes", true)        → return if found (AAP renamed built-in)
//  3. FindCredentialTypeByName(k8sFallbackCredTypeName)   → return if found (existing v1 custom)
//  4. FindCredentialTypeByName(k8sFallbackCredTypeNameV2) → return if found (v2 custom)
//  5. CreateCredentialType(k8sFallbackCredTypeNameV2)     → create with kubeconfig-file injectors
func (a *AnsibleExecutor) resolveK8sCredentialTypeID(ctx context.Context) (int, error) {
	// Step 1: built-in by name
	if id, err := a.AWXClient.FindCredentialTypeByName(ctx, k8sBuiltinCredTypeName); err == nil {
		return id, nil
	}

	// Step 2: built-in by kind (AAP may use a different display name)
	if id, err := a.AWXClient.FindCredentialTypeByKind(ctx, "kubernetes", true); err == nil {
		a.Logger.Info("Resolved K8s credential type via kind-based lookup", "id", id)
		return id, nil
	}

	// Step 3: existing v1 custom type
	if id, err := a.AWXClient.FindCredentialTypeByName(ctx, k8sFallbackCredTypeName); err == nil {
		return id, nil
	}

	// Step 4: existing v2 custom type
	if id, err := a.AWXClient.FindCredentialTypeByName(ctx, k8sFallbackCredTypeNameV2); err == nil {
		return id, nil
	}

	// Step 5: create v2 custom type with kubeconfig-file injectors
	a.Logger.Info("All K8s credential type lookups failed, creating v2 custom type",
		"name", k8sFallbackCredTypeNameV2)

	inputs := CredentialTypeInputs{
		Fields: []CredentialTypeField{
			{ID: "host", Label: "Kubernetes API Host", Type: "string"},
			{ID: "bearer_token", Label: "API Bearer Token", Type: "string", Secret: true},
			{ID: "ssl_ca_cert", Label: "CA Certificate", Type: "string", Secret: true, Multiline: true},
		},
	}

	injectors := CredentialTypeInjectors{
		File: map[string]string{
			"template.kubeconfig": kubeconfigTemplate,
		},
		Env: map[string]string{
			"K8S_AUTH_KUBECONFIG": "{{tower.filename.kubeconfig}}",
		},
	}

	id, err := a.AWXClient.CreateCredentialType(ctx, k8sFallbackCredTypeNameV2, inputs, injectors)
	if err != nil {
		return 0, fmt.Errorf("create K8s credential type %q: %w", k8sFallbackCredTypeNameV2, err)
	}

	a.Logger.Info("Created v2 custom K8s credential type", "name", k8sFallbackCredTypeNameV2, "id", id)
	return id, nil
}

// k8sCredentialInputs holds the credential field values for a K8s API credential.
// Provides type-safe construction before conversion to the generic map expected
// by CreateCredential.
type k8sCredentialInputs struct {
	Host        string
	BearerToken string
	CACert      string
}

func (i k8sCredentialInputs) toMap() map[string]string {
	m := map[string]string{
		"host":         i.Host,
		"bearer_token": i.BearerToken,
	}
	if i.CACert != "" {
		m["ssl_ca_cert"] = i.CACert
	}
	return m
}

// injectK8sCredential creates an ephemeral AWX credential containing the WE
// controller's in-cluster K8s API credentials so that playbooks using
// kubernetes.core modules can authenticate to the cluster API.
// When the CA cert is empty (e.g. in dev clusters), the ssl_ca_cert input is
// omitted so the kubeconfig template falls back to insecure-skip-tls-verify (#552).
// injectK8sCredential obtains K8s API credentials and creates an ephemeral AWX
// credential. Issue #501: When wfe.Spec.WorkflowRef.ServiceAccountName is set, a short-lived
// token is obtained via the TokenRequest API scoped to that SA. When empty, the
// controller's own in-cluster credentials are used (backward-compatible fallback
// from Issue #500).
func (a *AnsibleExecutor) injectK8sCredential(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	namespace string,
) (int, []Warning, error) {
	var creds *InClusterCredentials
	var warnings []Warning

	if wfe.Spec.WorkflowRef.ServiceAccountName != "" {
		tokenCreds, tokenWarnings, err := a.requestTokenForSA(ctx, wfe, namespace)
		if err != nil {
			return 0, nil, fmt.Errorf("TokenRequest for SA %q in %q: %w", wfe.Spec.WorkflowRef.ServiceAccountName, namespace, err)
		}
		creds = tokenCreds
		warnings = tokenWarnings
	} else {
		var err error
		creds, err = a.InClusterCredentialsFn()
		if err != nil {
			return 0, nil, fmt.Errorf("read in-cluster K8s credentials: %w", err)
		}
	}

	typeID, err := a.resolveK8sCredentialTypeID(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("resolve K8s credential type: %w", err)
	}

	k8sInputs := k8sCredentialInputs{
		Host:        creds.Host,
		BearerToken: creds.Token,
		CACert:      creds.CACert,
	}
	if creds.CACert == "" {
		a.Logger.Info("WARNING: Empty CA cert — playbook will use insecure TLS", "wfe", wfe.Name)
	}

	credName := k8sCredentialPrefix + wfe.Name
	credID, err := a.AWXClient.CreateCredential(ctx, credName, typeID, a.OrganizationID, k8sInputs.toMap())
	if err != nil {
		return 0, nil, fmt.Errorf("create K8s credential %q: %w", credName, err)
	}

	a.Logger.Info("Created ephemeral K8s credential",
		"credentialID", credID, "credentialType", typeID, "wfe", wfe.Name,
		"source", credSourceLabel(wfe.Spec.WorkflowRef.ServiceAccountName))
	return credID, warnings, nil
}

const defaultTokenExpirationSeconds = 3600

const awxLaunchLabelPrefix = "kubernaut-awx-launch-"

// ErrAWXLaunchRecoveryPending means the AWX launch outcome is ambiguous or
// its persisted label is not visible yet. Callers must retry discovery rather
// than terminalize the WorkflowExecution.
var ErrAWXLaunchRecoveryPending = errors.New("awx launch recovery pending")

// requestTokenForSA uses the TokenRequest API to obtain a short-lived token for
// the workflow's designated ServiceAccount. It also validates the granted TTL
// against the WFE execution timeout and returns a warning if the API server
// shortened it.
func (a *AnsibleExecutor) requestTokenForSA(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	namespace string,
) (*InClusterCredentials, []Warning, error) {
	requestedExpSeconds := int64(defaultTokenExpirationSeconds)
	// DD-TIMEOUT-002 / Issue #2176: Spec.TimesOutAt is an absolute deadline
	// propagated by RO, converted to a relative duration via
	// remainingUntilDeadline at token-request time so the granted token TTL
	// covers the remaining execution window.
	var executionTimeout time.Duration
	if remaining, ok := remainingUntilDeadline(wfe.Spec.TimesOutAt); ok && remaining > 0 {
		executionTimeout = remaining
		if secs := int64(executionTimeout.Seconds()); secs > requestedExpSeconds {
			requestedExpSeconds = secs
		}
	}

	treq := &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			ExpirationSeconds: &requestedExpSeconds,
		},
	}

	tokenResp, err := a.Clientset.CoreV1().ServiceAccounts(namespace).CreateToken(
		ctx, wfe.Spec.WorkflowRef.ServiceAccountName, treq, metav1.CreateOptions{},
	)
	if err != nil {
		return nil, nil, fmt.Errorf("create token for SA %q: %w", wfe.Spec.WorkflowRef.ServiceAccountName, err)
	}

	if tokenResp.Status.Token == "" {
		return nil, nil, fmt.Errorf("TokenRequest returned empty token for SA %q/%q", namespace, wfe.Spec.WorkflowRef.ServiceAccountName)
	}

	// TTL validation: compare granted expiration against execution timeout
	var warnings []Warning
	if executionTimeout > 0 && tokenResp.Status.ExpirationTimestamp.Time.Before(time.Now().Add(executionTimeout)) {
		grantedTTL := time.Until(tokenResp.Status.ExpirationTimestamp.Time).Truncate(time.Second)
		msg := fmt.Sprintf("granted token TTL %s is shorter than execution timeout %s — playbook may receive 401 errors if it outlives the token",
			grantedTTL, executionTimeout)
		a.Logger.Info("WARNING: "+msg,
			"wfe", wfe.Name, "sa", wfe.Spec.WorkflowRef.ServiceAccountName,
			"grantedTTL", grantedTTL, "executionTimeout", executionTimeout)
		warnings = append(warnings, Warning{
			Type:    workflowexecutionv1alpha1.ConditionTokenTTLInsufficient,
			Reason:  workflowexecutionv1alpha1.ReasonTokenTTLShortened,
			Message: msg,
		})
	}

	host, caCert := readAPIServerEndpoint()

	return &InClusterCredentials{
		Host:   host,
		Token:  tokenResp.Status.Token,
		CACert: caCert,
	}, warnings, nil
}

func credSourceLabel(saName string) string {
	if saName != "" {
		return "TokenRequest(" + saName + ")"
	}
	return "in-cluster"
}

// readAPIServerEndpoint reads the K8s API server address and CA cert from the
// standard in-cluster environment. These values are shared between TokenRequest
// and in-cluster credential paths — only the bearer token differs.
func readAPIServerEndpoint() (host, caCert string) {
	h := os.Getenv("KUBERNETES_SERVICE_HOST")
	p := os.Getenv("KUBERNETES_SERVICE_PORT")
	if h != "" && p != "" {
		host = fmt.Sprintf("https://%s:%s", h, p)
	}
	ca, _ := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/ca.crt")
	return host, string(ca)
}

// storeCredentialIDs persists ephemeral AWX credential IDs in the WFE status
// subresource so Cleanup() can delete them after execution. Uses the status
// subresource to avoid triggering spec immutability validation (ADR-001).
func (a *AnsibleExecutor) storeCredentialIDs(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	credentialIDs []int,
) error {
	wfe.Status.EphemeralCredentialIDs = credentialIDs
	if a.K8sClient == nil {
		if wfe.UID == "" {
			return nil
		}
		return fmt.Errorf("kubernetes client is required to persist ephemeral AWX credential IDs")
	}
	err := a.K8sClient.Status().Update(ctx, wfe)
	if apierrors.IsNotFound(err) && wfe.UID == "" {
		// Unit fixtures may exercise credential creation without registering the
		// synthetic WFE in their fake client. Production objects always have a
		// UID and must persist this ownership record successfully.
		return nil
	}
	return err
}

// GetStatus polls AWX for the job status and maps it to an ExecutionResult.
func (a *AnsibleExecutor) GetStatus(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	namespace string,
) (*ExecutionResult, error) {
	jobID, err := a.resolveAWXJobID(ctx, wfe)
	if err != nil {
		return nil, fmt.Errorf("resolve AWX job for WFE %s/%s: %w", wfe.Namespace, wfe.Name, err)
	}

	status, err := a.AWXClient.GetJobStatus(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("get AWX job %d status: %w", jobID, err)
	}

	return MapAWXStatusToResult(status), nil
}

// RequestStop asks AWX to cancel the job. AWX cancellation is asynchronous;
// VerifyStopped must observe a terminal AWX status before the WFE acknowledges
// cancellation. AWX reports both missing and already-terminal jobs as
// idempotent stop outcomes.
func (a *AnsibleExecutor) RequestStop(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	_ string,
) error {
	jobID, err := a.resolveAWXJobID(ctx, wfe)
	if err != nil {
		return fmt.Errorf("resolve AWX job for stop: %w", err)
	}
	if err := a.AWXClient.CancelJob(ctx, jobID); err != nil && !isIdempotentAWXStopError(err) {
		return fmt.Errorf("cancel AWX job %d: %w", jobID, err)
	}
	return nil
}

// VerifyStopped polls AWX and treats only documented terminal states as
// stopped. Running, queued, and unknown states remain non-acknowledged.
func (a *AnsibleExecutor) VerifyStopped(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	_ string,
) (StopVerification, error) {
	jobID, err := a.resolveAWXJobID(ctx, wfe)
	if err != nil {
		return StopVerification{State: StopStateUnknown}, fmt.Errorf("resolve AWX job for verification: %w", err)
	}
	status, err := a.AWXClient.GetJobStatus(ctx, jobID)
	if err != nil {
		if isAWXNotFoundError(err) {
			return StopVerification{State: StopStateStopped, Message: "AWX job is no longer present"}, nil
		}
		return StopVerification{State: StopStateUnknown}, fmt.Errorf("verify AWX job %d cancellation: %w", jobID, err)
	}
	if awxJobIsTerminal(status.Status) {
		return StopVerification{State: StopStateStopped, Message: fmt.Sprintf("AWX job reached terminal status %q", status.Status)}, nil
	}
	if status.Status == "pending" || status.Status == "waiting" || status.Status == "running" || status.Status == "new" {
		return StopVerification{State: StopStateRunning, Message: fmt.Sprintf("AWX job remains %q", status.Status)}, nil
	}
	return StopVerification{State: StopStateUnknown, Message: fmt.Sprintf("AWX job returned unrecognized status %q", status.Status)}, nil
}

func isIdempotentAWXStopError(err error) bool {
	var apiErr *AWXAPIError
	return errors.As(err, &apiErr) &&
		(apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusMethodNotAllowed)
}

func isAWXNotFoundError(err error) bool {
	var apiErr *AWXAPIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

func awxJobIsTerminal(status string) bool {
	switch status {
	case "successful", "failed", "error", "canceled", "never updated":
		return true
	default:
		return false
	}
}

// Cleanup cancels the AWX job and deletes ephemeral credentials during WFE
// finalization. Terminal failure retention uses CleanupEphemeralResources so
// credentials do not outlive the retention policy.
func (a *AnsibleExecutor) Cleanup(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	namespace string,
) error {
	if err := a.CleanupEphemeralResources(ctx, wfe, namespace); err != nil {
		a.Logger.Error(err, "Failed to cleanup ephemeral AWX credentials during cleanup")
	}

	if wfe.Status.ExecutionRef == nil && wfe.Status.AWXLaunchLabel == "" {
		return nil
	}

	jobID, err := a.resolveAWXJobID(ctx, wfe)
	if err != nil {
		a.Logger.Info("Cannot resolve AWX job for cleanup, skipping", "wfe", wfe.Name, "error", err)
		// nolint:nilerr // intentional: best-effort finalizer cleanup (see
		// func doc) must not block resource deletion on an unparseable
		// legacy/malformed execution identity; already logged above (Issue
		// #1546 Tier 3).
		return nil
	}

	if err := a.AWXClient.CancelJob(ctx, jobID); err != nil {
		if strings.Contains(err.Error(), "405") {
			a.Logger.Info("AWX job already completed, cancel not needed", "jobID", jobID)
			return nil
		}
		a.Logger.Error(err, "Failed to cancel AWX job during cleanup (best-effort, not blocking finalizer)", "jobID", jobID)
	}

	return nil
}

// CleanupEphemeralResources deletes AWX credentials created for a WFE while
// leaving its execution job untouched (BR-WE-015, FedRAMP AU-9).
func (a *AnsibleExecutor) CleanupEphemeralResources(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	_ string,
) error {
	a.cleanupEphemeralCredentials(ctx, wfe)
	return nil
}

// cleanupEphemeralCredentials reads ephemeral AWX credential IDs from the WFE
// status and deletes each one. Errors are logged but do not fail the cleanup --
// the AWX job cancellation must still proceed.
func (a *AnsibleExecutor) cleanupEphemeralCredentials(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
) {
	if len(wfe.Status.EphemeralCredentialIDs) == 0 {
		return
	}
	a.cleanupCredentialIDs(ctx, wfe.Name, wfe.Status.EphemeralCredentialIDs)
}

func (a *AnsibleExecutor) cleanupCredentialIDs(ctx context.Context, wfeName string, credentialIDs []int) {
	for _, credID := range credentialIDs {
		if err := a.AWXClient.DeleteCredential(ctx, credID); err != nil {
			a.Logger.Error(err, "Failed to delete WFE-created AWX credential", "credentialID", credID, "wfe", wfeName)
			continue
		}
		a.Logger.Info("Deleted WFE-created AWX credential", "credentialID", credID, "wfe", wfeName)
	}
}

func (a *AnsibleExecutor) parseEngineConfig(wfe *workflowexecutionv1alpha1.WorkflowExecution) (*models.AnsibleEngineConfig, error) {
	if wfe.Spec.WorkflowRef.EngineConfig == nil {
		return nil, fmt.Errorf("engineConfig is required for ansible engine")
	}

	parsed, err := models.ParseEngineConfig("ansible", wfe.Spec.WorkflowRef.EngineConfig.Raw)
	if err != nil {
		return nil, err
	}

	cfg, ok := parsed.(*models.AnsibleEngineConfig)
	if !ok {
		return nil, fmt.Errorf("unexpected engineConfig type: %T", parsed)
	}

	return cfg, nil
}

func (a *AnsibleExecutor) resolveJobTemplate(ctx context.Context, cfg *models.AnsibleEngineConfig) (int, error) {
	if cfg.JobTemplateName == "" {
		return 0, fmt.Errorf("jobTemplateName is required in ansible engineConfig for v1.0")
	}
	return a.AWXClient.FindJobTemplateByName(ctx, cfg.JobTemplateName)
}

func (a *AnsibleExecutor) validateAWXJobTemplate(ctx context.Context, templateID int) error {
	template, err := a.AWXClient.GetJobTemplate(ctx, templateID)
	if err != nil {
		return fmt.Errorf("get AWX job template %d capabilities: %w", templateID, err)
	}
	if template == nil {
		return fmt.Errorf("get AWX job template %d capabilities: empty response", templateID)
	}
	if !template.AskLabelsOnLaunch {
		return fmt.Errorf("AWX job template %d does not allow launch labels; enable ask_labels_on_launch", templateID)
	}
	if template.JobSliceCount > 1 {
		return fmt.Errorf("AWX job template %d uses %d slices; label recovery requires an unsliced template", templateID, template.JobSliceCount)
	}
	return nil
}

// BuildExtraVars converts the already-typed workflow parameters to ordinary
// JSON values for AWX extra_vars. It never guesses a type from string content.
func BuildExtraVars(params sharedtypes.TypedParameterMap) (map[string]interface{}, error) {
	if len(params) == 0 {
		//nolint:nilnil // empty parameters intentionally produce no extra_vars.
		return nil, nil
	}
	return sharedtypes.TypedParameterMapToJSONValues(params)
}

// MapAWXStatusToResult maps an AWX job status to an ExecutionResult.
// AWX states: pending, waiting, running, successful, failed, error, canceled
func MapAWXStatusToResult(status *AWXJobStatus) *ExecutionResult {
	phase, reason, message := mapAWXStatusToPhase(status.Status)

	if status.ResultStdout != "" && phase == workflowexecutionv1alpha1.PhaseFailed {
		message = status.ResultStdout
	}

	var condStatus corev1.ConditionStatus
	switch phase {
	case workflowexecutionv1alpha1.PhaseCompleted:
		condStatus = corev1.ConditionTrue
	case workflowexecutionv1alpha1.PhaseFailed:
		condStatus = corev1.ConditionFalse
	default:
		condStatus = corev1.ConditionUnknown
	}

	summary := &workflowexecutionv1alpha1.ExecutionStatusSummary{
		Status:  condStatus,
		Reason:  reason,
		Message: message,
	}

	return &ExecutionResult{
		Phase:   phase,
		Reason:  reason,
		Message: message,
		Summary: summary,
	}
}

func mapAWXStatusToPhase(awxStatus string) (phase, reason, message string) {
	switch awxStatus {
	case "pending", "waiting":
		return workflowexecutionv1alpha1.PhasePending, "AWXJobPending", "AWX job is queued"
	case "running":
		return workflowexecutionv1alpha1.PhaseRunning, "AWXJobRunning", "AWX job is executing"
	case "successful":
		return workflowexecutionv1alpha1.PhaseCompleted, "AWXJobSuccessful", "AWX job completed successfully"
	case "failed":
		return workflowexecutionv1alpha1.PhaseFailed, "AWXJobFailed", "AWX job execution failed"
	case "error":
		return workflowexecutionv1alpha1.PhaseFailed, "AWXJobError", "AWX job encountered an internal error"
	case "canceled":
		return workflowexecutionv1alpha1.PhaseFailed, "AWXJobCanceled", "AWX job was canceled"
	default:
		return workflowexecutionv1alpha1.PhasePending, "AWXJobUnknown", fmt.Sprintf("Unknown AWX job status: %s", awxStatus)
	}
}

// sanitizeEnvSegment converts a Kubernetes resource name segment into an
// environment-variable-safe uppercase format: hyphens become underscores.
func sanitizeEnvSegment(s string) string {
	return strings.ToUpper(strings.ReplaceAll(s, "-", "_"))
}

func parseAWXJobID(executionRefName string) (int, error) {
	const prefix = "awx-job-"
	if !strings.HasPrefix(executionRefName, prefix) {
		return 0, fmt.Errorf("execution ref %q does not have awx-job- prefix", executionRefName)
	}
	return strconv.Atoi(executionRefName[len(prefix):])
}

func mergeCredentialIDs(templateIDs, ephemeralIDs []int) []int {
	seen := make(map[int]struct{}, len(templateIDs)+len(ephemeralIDs))
	merged := make([]int, 0, len(templateIDs)+len(ephemeralIDs))
	for _, id := range templateIDs {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			merged = append(merged, id)
		}
	}
	for _, id := range ephemeralIDs {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			merged = append(merged, id)
		}
	}
	return merged
}
