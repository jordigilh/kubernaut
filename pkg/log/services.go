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

package log

// Canonical `service` values (DD-METRICS-002 v1.7, Issue #2820): the cmd/
// directory name of each service binary. Every logger a binary builds passes
// its constant as Options.ServiceName, so one binary never logs under two
// names and log collection can route lines by the `service` field.
const (
	ServiceAIAnalysis              = "aianalysis"
	ServiceAPIFrontend             = "apifrontend"
	ServiceAuthWebhook             = "authwebhook"
	ServiceDataStorage             = "datastorage"
	ServiceEffectivenessMonitor    = "effectivenessmonitor"
	ServiceFleetMetadataCache      = "fleetmetadatacache"
	ServiceGateway                 = "gateway"
	ServiceKubernautAgent          = "kubernautagent"
	ServiceNotification            = "notification"
	ServiceRemediationOrchestrator = "remediationorchestrator"
	ServiceSignalProcessing        = "signalprocessing"
	ServiceWorkflowExecution       = "workflowexecution"
)

// CanonicalServiceNames returns every canonical `service` value, sorted.
func CanonicalServiceNames() []string {
	return []string{
		ServiceAIAnalysis,
		ServiceAPIFrontend,
		ServiceAuthWebhook,
		ServiceDataStorage,
		ServiceEffectivenessMonitor,
		ServiceFleetMetadataCache,
		ServiceGateway,
		ServiceKubernautAgent,
		ServiceNotification,
		ServiceRemediationOrchestrator,
		ServiceSignalProcessing,
		ServiceWorkflowExecution,
	}
}
