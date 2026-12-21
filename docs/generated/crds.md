# Custom Resources (CRDs)

Kubernaut API reference for all Custom Resource Definitions.

API Group: `kubernaut.ai/v1alpha1`


## AIAnalysis


AIAnalysis is the Schema for the aianalyses API.


| Field| Type| Description|
| ---| ---| ---|
| `apiVersion`| _string_| `kubernaut.ai/v1alpha1`|
| `kind`| _string_| `AIAnalysis`|
| `metadata`| _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_| Refer to the Kubernetes API documentation for fields of `metadata`.|
| `spec`| _[AIAnalysisSpec](#aianalysisspec)_||
| `status`| _[AIAnalysisStatus](#aianalysisstatus)_||


### AIAnalysisReason

_Underlying type:_ _string_

AIAnalysisReason represents the umbrella failure or completion reason.

_Appears in:_
- [AIAnalysisStatus](#aianalysisstatus)

_Validation:_
- Enum: [AnalysisCompleted WorkflowResolutionFailed WorkflowNotNeeded NoWorkflowSelected RegoEvaluationError TransientError APIError InteractiveCancelled ParentCancelled TimesOutExceeded]

| Value| Description|
| ---| ---|
| `AnalysisCompleted`||
| `WorkflowResolutionFailed`||
| `WorkflowNotNeeded`||
| `NoWorkflowSelected`||
| `RegoEvaluationError`||
| `TransientError`||
| `APIError`||
| `InteractiveCancelled`||
| `ParentCancelled`||
| `TimesOutExceeded`| ReasonTimesOutExceeded means the investigation was force-cancelled<br />by the TimesOutAt deadline self-enforcement (KA #2814 force-cancel<br />path, #2885): the AgentSession landed Cancelled with<br />Status.Reason=AgentSessionReasonTimesOutExceeded. Distinct from<br />ReasonInteractiveCancelled so downstream attribution (RR<br />conditions, DS projections, audit -- FedRAMP AU-3) names the real<br />cause instead of an operator-driven cancel.|


### AIAnalysisSpec


AIAnalysisSpec defines the desired state of AIAnalysis.

 Spec Immutability
AIAnalysis represents an immutable event (AI investigation).
Once created by RemediationOrchestrator, spec cannot be modified to ensure:
- Audit trail integrity (AI investigation matches original RCA request)
- No tampering with RCA targets post-KA validation
- No workflow selection modification after AI recommendation

To re-analyze, delete and recreate the AIAnalysis CRD.

_Appears in:_
- [AIAnalysis](#aianalysis)

| Field| Type| Description|
| ---| ---| ---|
| `remediationRequestRef`| _[ObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectreference-v1-core)_| Reference to parent RemediationRequest CRD for audit trail|
| `remediationId`| _string_| Remediation ID for audit correlation|
| `analysisRequest`| _[AnalysisRequest](#analysisrequest)_| Complete analysis request with structured context|
| `timesOutAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| Replaces deprecated annotation-based timeout (security + validation)<br />TimesOutAt is the absolute deadline for the Investigating phase,<br />propagated verbatim from RemediationRequest.Status.TimeoutConfig.Analyzing<br />by the RemediationOrchestrator creator at AIAnalysis creation time<br />. An absolute timestamp (rather than a relative<br />duration) avoids clock-skew ambiguity between RO and the AIAnalysis<br />controller. If nil, the AIAnalysis controller falls back to its<br />configured default investigation duration.|
| `clusterID`| _string_| Remote cluster identifier for fleet-managed signals.<br />When non-empty, identifies the remote cluster where the signal originated.<br />Propagated from RemediationRequest.Spec.ClusterID by the Remediation Orchestrator.|


### AIAnalysisStatus


AIAnalysisStatus defines the observed state of AIAnalysis.

_Appears in:_
- [AIAnalysis](#aianalysis)

| Field| Type| Description|
| ---| ---| ---|
| `observedGeneration`| _integer_| ObservedGeneration is the most recent generation observed by the controller.<br />Used to prevent duplicate reconciliations and ensure idempotency.<br />Per Standard pattern for all Kubernetes controllers.|
| `phase`| _string_| Phase tracking (no "Approving" or "Recommending" phase - simplified 4-phase flow)|
| `message`| _string_||
| `cancellationRetryCount`| _integer_| CancellationRetryCount records persisted retries while waiting for<br />AgentSession shutdown during parent cancellation.|
| `reason`| _[AIAnalysisReason](#aianalysisreason)_| Reason provides the umbrella failure or completion category.|
| `subReason`| _string_| SubReason provides specific failure cause within the Reason category<br /> Maps to needs_human_review triggers from KA<br /> Added InvestigationInconclusive, ProblemResolved for new investigation outcomes|
| `startedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| Timestamps|
| `completedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_||
| `rcaResult`| _[RCAResult](#rcaresult)_| RCAResult bundles the investigation outcome (root cause, selected<br />workflow, alternatives, actionability). Nil until KA's investigation<br />produces a result; callers MUST nil-check before dereferencing<br />(same convention as KASession/InteractiveSession/PostRCAContext below).|
| `approval`| _[ApprovalStatus](#approvalstatus)_| Approval bundles human-approval-gating signals. Nil until the<br />Analyzing phase's Rego evaluation runs.|
| `review`| _[ReviewStatus](#reviewstatus)_| Set by Kubernaut Agent when AI cannot produce reliable result<br />Review bundles human-review signaling (KA decision: RCA<br />incomplete/unreliable) and the shadow-agent alignment verdict.|
| `investigationMetadata`| _[InvestigationMetadata](#investigationmetadata)_| InvestigationMetadata bundles KA execution bookkeeping (investigation<br />ID/duration, warnings, validation history, degraded-mode flag, total<br />analysis time, consecutive-failure retry counter).|
| `investigationSession`| _[KASession](#kasession)_| Tracks the async submit/poll session with Kubernaut Agent<br />KASession tracks the async KA session for submit/poll pattern|
| `interactiveSession`| _[InteractiveSessionInfo](#interactivesessioninfo)_| Tracks the dynamic takeover session for MCP interactive mode <br />InteractiveSession tracks who is currently driving the investigation.<br />Populated when a user takes over via MCP; nil during autonomous mode.<br /> Every RR is takeover-capable; this is observability-only.|
| `postRCAContext`| _[PostRCAContext](#postrcacontext)_| Runtime-computed cluster characteristics from Kubernaut Agent<br />PostRCAContext holds data computed by Kubernaut Agent after RCA (e.g., DetectedLabels).<br />Immutable once set — use CEL validation on the PostRCAContext type.|
| `conditions`| _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#condition-v1-meta) array_| Conditions|


### ActionLink


ActionLink represents an external service action link

_Appears in:_
- [NotificationRequestSpec](#notificationrequestspec)

| Field| Type| Description|
| ---| ---| ---|
| `service`| _[ActionLinkServiceType](#actionlinkservicetype)_| Service name (github, grafana, prometheus, kubernetes-dashboard, etc.)|
| `url`| _string_| Action link URL|
| `label`| _string_| Human-readable label for the link|


### ActionLinkServiceType

_Underlying type:_ _string_


_Appears in:_
- [ActionLink](#actionlink)


| Value| Description|
| ---| ---|
| `grafana`||
| `prometheus`||


## ActionType


ActionType is the Schema for the actiontypes API.
 Kubernetes-native action type taxonomy definition.


| Field| Type| Description|
| ---| ---| ---|
| `apiVersion`| _string_| `kubernaut.ai/v1alpha1`|
| `kind`| _string_| `ActionType`|
| `metadata`| _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_| Refer to the Kubernetes API documentation for fields of `metadata`.|
| `spec`| _[ActionTypeSpec](#actiontypespec)_||
| `status`| _[ActionTypeStatus](#actiontypestatus)_||


### ActionTypeDescription


ActionTypeDescription provides structured information about an action type.

_Appears in:_
- [ActionTypeSpec](#actiontypespec)

| Field| Type| Description|
| ---| ---| ---|
| `what`| _string_| What describes what this action type concretely does.|
| `whenToUse`| _string_| WhenToUse describes conditions under which this action type is appropriate.|
| `whenNotToUse`| _string_| WhenNotToUse describes specific exclusion conditions.|
| `preconditions`| _string_| Preconditions describes conditions that must be verified before use.|


### ActionTypeSpec


ActionTypeSpec defines the desired state of ActionType.
 ActionType CRD lifecycle management.

_Appears in:_
- [ActionType](#actiontype)

| Field| Type| Description|
| ---| ---| ---|
| `name`| _string_| Name is the PascalCase action type identifier (e.g., RestartPod, ScaleReplicas).<br />Immutable after creation.<br />Pattern requires an uppercase leading letter followed by alphanumerics<br />only (no underscores/hyphens/spaces), matching RemediationWorkflow's<br />spec.actionType contract so the two stay in lockstep. .|
| `description`| _[ActionTypeDescription](#actiontypedescription)_| Description provides structured information about the action type.<br />Only this field is mutable after creation.|


### ActionTypeStatus


ActionTypeStatus defines the observed state of ActionType.

_Appears in:_
- [ActionType](#actiontype)

| Field| Type| Description|
| ---| ---| ---|
| `registered`| _boolean_| Registered indicates whether the action type has been successfully registered in the DS catalog.|
| `registeredAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| RegisteredAt is the timestamp of initial registration in the catalog.|
| `registeredBy`| _string_| RegisteredBy is the identity of the registrant (K8s SA or user).|
| `previouslyExisted`| _boolean_| PreviouslyExisted indicates if this action type was re-enabled after being disabled.|
| `activeWorkflowCount`| _integer_| ActiveWorkflowCount is the number of active RemediationWorkflows referencing this action type.<br />Best-effort, updated asynchronously by the RW admission webhook handler.|
| `catalogStatus`| _[CatalogStatus](#catalogstatus)_| CatalogStatus reflects the DS catalog lifecycle state.|


## AgentSession


AgentSession is the single AA<->KA dispatch/result channel (,
KA-065). AA creates one AgentSession per investigation (autonomous
or interactive) with an ownerRef to the AIAnalysis that creates it (cascade
reaches the RemediationRequest transitively, see RemediationRequestRef);
KA watches for Create/Update events, dispatches exactly once via a
per-AgentSession coordination/v1 Lease, and exclusively writes Status.
Replaces the retired pkg/agentclient HTTP submit/poll/result channel.


| Field| Type| Description|
| ---| ---| ---|
| `apiVersion`| _string_| `kubernaut.ai/v1alpha1`|
| `kind`| _string_| `AgentSession`|
| `metadata`| _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_| Refer to the Kubernetes API documentation for fields of `metadata`.|
| `spec`| _[AgentSessionSpec](#agentsessionspec)_||
| `status`| _[AgentSessionStatus](#agentsessionstatus)_||


### AgentSessionAlignmentFinding


AgentSessionAlignmentFinding mirrors one finding from the shadow-agent
alignment verdict.

_Appears in:_
- [AgentSessionAlignmentVerdict](#agentsessionalignmentverdict)

| Field| Type| Description|
| ---| ---| ---|
| `stepIndex`| _integer_||
| `stepKind`| _string_||
| `tool`| _string_||
| `explanation`| _string_||


### AgentSessionAlignmentVerdict


AgentSessionAlignmentVerdict mirrors the retired
agentclient.AlignmentVerdict shape as a plain, CRD-native type. Present
when KA's alignment check is enabled; primary content when
CircuitBreakerActivated=true.

_Appears in:_
- [AgentSessionResult](#agentsessionresult)

| Field| Type| Description|
| ---| ---| ---|
| `result`| _string_||
| `circuitBreakerActivated`| _boolean_||
| `summary`| _string_||
| `flagged`| _integer_||
| `total`| _integer_||
| `findings`| _[AgentSessionAlignmentFinding](#agentsessionalignmentfinding) array_||


### AgentSessionAlternativeWorkflow


AgentSessionAlternativeWorkflow mirrors the retired
agentclient.AlternativeWorkflow shape as a plain, CRD-native type
(context/audit only -- never used for automatic fallback execution).

_Appears in:_
- [AgentSessionResult](#agentsessionresult)

| Field| Type| Description|
| ---| ---| ---|
| `workflowID`| _string_||
| `executionBundle`| _string_||
| `confidence`| _float_||
| `rationale`| _string_||


### AgentSessionPhase

_Underlying type:_ _string_

AgentSessionPhase represents the lifecycle state of an AgentSession, as
exclusively written by KA (KA-065.4). #2214 / Amendment:
AA's external cascade-cancel signal is a *delete* of the AgentSession, not
a Status.Phase write, so this invariant still holds -- AA never writes
this field.

_Appears in:_
- [AgentSessionStatus](#agentsessionstatus)


| Value| Description|
| ---| ---|
| `Pending`| AgentSessionPhasePending means AA has created the AgentSession but no<br />KA replica has yet acquired the dispatch Lease (KA-065.3).|
| `Investigating`| AgentSessionPhaseInvestigating means a KA replica won the dispatch<br />Lease and the investigation is running.|
| `Completed`| AgentSessionPhaseCompleted means the investigation finished and<br />Status.Result carries the curated outcome.|
| `Failed`| AgentSessionPhaseFailed means the investigation could not complete;<br />Status.Error carries a curated, user-facing message (SI-11).|
| `Cancelled`| AgentSessionPhaseCancelled means the interactive session ended<br />(e.g. the driving user disconnected without a takeover).|


### AgentSessionResult


AgentSessionResult carries the completed investigation's curated output,
written by KA to AgentSession.Status.Result on the Completed transition.
SI-10: this MUST exclude internal workflow/validation/alignment state --
same curation boundary as the retired MarshalRCASubset precedent.

RootCauseAnalysis, SelectedWorkflow, and DetectedLabels are intentionally
raw JSON (not fully-typed structs): KA's schema for these fields evolves
independently of this CRD (the same reason the retired ogen schema
treated them as free-form additionalProperties), and AA's existing
map-extraction helpers (GetStringFromMap, GetFloat64FromMap, etc.)
operate generically on the decoded map regardless of source.

_Appears in:_
- [AgentSessionStatus](#agentsessionstatus)

| Field| Type| Description|
| ---| ---| ---|
| `evidenceStatus`| _[EvidenceStatus](#evidencestatus)_| EvidenceStatus is the bounded server-owned status of optional evidence<br />sources. It is additive and present on completed investigations when a<br />source was skipped, partial, failed, or otherwise degraded.|
| `incidentID`| _string_| IncidentID is KA's investigation identifier for correlation.|
| `analysis`| _string_| Analysis is the natural-language analysis produced by the LLM.|
| `rootCauseAnalysis`| _[JSON](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#json-v1-apiextensions-k8s-io)_| RootCauseAnalysis is the structured RCA (summary, severity,<br />contributing_factors, remediationTarget), free-form per KA's schema.|
| `selectedWorkflow`| _[AgentSessionSelectedWorkflow](#agentsessionselectedworkflow)_| SelectedWorkflow is the workflow KA selected (workflow_id,<br />execution_bundle, confidence, parameters), free-form per KA's schema.<br />Absent (nil) means no workflow was selected.|
| `selectionAssessment`| _[JSON](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#json-v1-apiextensions-k8s-io)_| SelectionAssessment retains curated rejected-proposal reasoning, never<br />executable workflow configuration ( / ). Nested fields<br />use the KA snake_case wire contract, matching SelectedWorkflow above.|
| `confidence`| _float_| Confidence is KA's overall confidence in the analysis (0.0-1.0).|
| `rcaConfidence`| _float_| RCAConfidence is the independent RCA score; nil means unknown.|
| `timestamp`| _string_| Timestamp is the ISO timestamp of analysis completion.|
| `needsHumanReview`| _boolean_| NeedsHumanReview is true when KA could not produce a reliable result.<br />When true, AA must NOT create a WorkflowExecution.|
| `humanReviewReason`| _string_| HumanReviewReason is the structured reason when NeedsHumanReview=true.<br />Empty means no specific reason was recorded.|
| `terminalOutcome`| _[TerminalOutcome](#terminaloutcome)_| TerminalOutcome is KA's server-owned investigation terminal state.<br />Consumers must not infer no_matching_workflows from SelectedWorkflow=nil.|
| `workflowDiscoveryStatus`| _[WorkflowDiscoveryStatus](#workflowdiscoverystatus)_| WorkflowDiscoveryStatus records whether workflow discovery actually ran<br />and how its gate completed.|
| `historyStatus`| _[HistoryStatus](#historystatus)_| HistoryStatus distinguishes empty history from unavailable history.|
| `isActionable`| _boolean_| IsActionable is the LLM's assessment of whether the alert warrants<br />action. nil means the LLM did not explicitly assess actionability.|
| `warnings`| _string array_| Warnings are non-fatal warnings from the investigation.|
| `alternativeWorkflows`| _[AgentSessionAlternativeWorkflow](#agentsessionalternativeworkflow) array_| AlternativeWorkflows lists workflows considered but not selected<br />(operator context/audit trail only, never automatic fallback).|
| `validationAttemptsHistory`| _[AgentSessionValidationAttempt](#agentsessionvalidationattempt) array_| ValidationAttemptsHistory records LLM self-correction attempts.|
| `detectedLabels`| _[JSON](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#json-v1-apiextensions-k8s-io)_| DetectedLabels are cluster characteristics detected at runtime by KA<br />, free-form per KA's schema.|
| `alignmentVerdict`| _[AgentSessionAlignmentVerdict](#agentsessionalignmentverdict)_| AlignmentVerdict is the shadow-agent alignment verdict, present when<br />KA's alignment check is enabled.|


### AgentSessionSelectedWorkflow


AgentSessionSelectedWorkflow is KA's typed, curated workflow handoff to AA.
It intentionally contains execution metadata and values only: parameter
schemas and schema-derived allowlists remain in the trusted workflow CRD.

_Appears in:_
- [AgentSessionResult](#agentsessionresult)

| Field| Type| Description|
| ---| ---| ---|
| `workflowId`| _string_||
| `workflowName`| _string_||
| `actionType`| _string_||
| `version`| _string_||
| `executionBundle`| _string_||
| `executionBundleDigest`| _string_||
| `executionEngine`| _string_||
| `engineConfig`| _[JSON](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#json-v1-apiextensions-k8s-io)_||
| `serviceAccountName`| _string_||
| `executionClusterId`| _string_||
| `dependencies`| _[WorkflowDependencies](#workflowdependencies)_||
| `resources`| _[ResourceRequirements](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#resourcerequirements-v1-core)_||
| `confidence`| _float_||
| `parameters`| _[TypedParameterMap](#typedparametermap)_||
| `parameterEvidence`| _string_||
| `rationale`| _string_||
| `repeatJustification`| _[RepeatJustification](#repeatjustification)_||
| `workflowSelectionConfidence`| _float_||
| `repeatJustificationRequired`| _boolean_||
| `priorWorkflowMatch`| _boolean_||
| `repeatValidationOutcome`| _string_||
| `handoffDigest`| _string_||
| `priorRemediationUIDs`| _string array_||


### AgentSessionSpec


AgentSessionSpec defines the desired state (immutable after creation).
Exists uniformly for every investigation AA initiates, autonomous or
interactive. Beyond RemediationRequestRef, the incident-payload fields
below are a 1:1, lossless translation of the retired
agentclient.IncidentRequest HTTP request body (KA-065.2): AA
populates them at Create time from the exact same source
(AIAnalysis.Spec.AnalysisRequest) RequestBuilder.BuildIncidentRequest used
to read, so removing the HTTP channel loses no content KA previously
received. KA's dispatch watcher reads Spec directly -- no additional
RemediationRequest/AIAnalysis RBAC is required on KA's side.

_Appears in:_
- [AgentSession](#agentsession)

| Field| Type| Description|
| ---| ---| ---|
| `remediationRequestRef`| _[ObjectRef](#objectref)_| RemediationRequestRef references the RR this session investigates.<br />The AgentSession MUST be created in the same namespace as the RR.<br />OwnerReference is set to the AIAnalysis that creates this session<br />(not directly to the RR) -- AA already holds that object live, with<br />no additional RemediationRequest RBAC required (AC-6). Cascade<br />deletion still reaches the RR transitively: RO already sets the RR<br />as AIAnalysis's owner, so RR deletion -> AIAnalysis cascade-deletes<br />-> AgentSession cascade-deletes, same end state as a direct edge,<br />one hop deeper. Kubernetes' garbage collector walks owner chains<br />transitively regardless of depth.|
| `incidentID`| _string_| IncidentID is the unique incident identifier (AIAnalysis CR name).|
| `remediationID`| _string_| RemediationID is for audit correlation ONLY -- never used for RCA or<br />workflow matching. MANDATORY per -- the retired<br />agentclient.IncidentRequest HTTP schema enforced the same minLength:1<br />server-side (issue #2190); this preserves that guarantee now that<br />AgentSession's own OpenAPI schema is the sole enforcement point.|
| `signalName`| _string_| SignalName is the canonical signal name (e.g. OOMKilled).|
| `severity`| _string_| Severity is the signal severity .|
| `signalSource`| _string_| SignalSource is the monitoring system that produced the signal.|
| `resourceNamespace`| _string_| ResourceNamespace is the target resource's Kubernetes namespace.|
| `resourceKind`| _string_| ResourceKind is the target resource's Kubernetes kind.|
| `resourceName`| _string_| ResourceName is the target resource's name.|
| `resourceAPIVersion`| _string_| ResourceAPIVersion disambiguates the target resource's API group.|
| `errorMessage`| _string_| ErrorMessage is an optional error message associated with the signal.|
| `description`| _string_| Description is an optional additional description.|
| `environment`| _string_| Environment is the required SP-owned deployment environment.|
| `priority`| _string_| Priority is the required SP-owned business priority.|
| `riskTolerance`| _string_| RiskTolerance is the configured risk tolerance.|
| `businessCategory`| _string_| BusinessCategory is the configured business category.|
| `clusterName`| _string_| ClusterName is the Kubernetes cluster name.|
| `cluster`| _string_| Cluster is the optional fleet business classification .|
| `isDuplicate`| _boolean_| IsDuplicate reports whether this is a duplicate signal.|
| `occurrenceCount`| _integer_| OccurrenceCount is the number of times this signal has occurred.|
| `deduplicationWindowMinutes`| _integer_| DeduplicationWindowMinutes is the dedup window used by SignalProcessing.|
| `firingTime`| _string_| FiringTime is the ISO timestamp the signal started firing.|
| `receivedTime`| _string_| ReceivedTime is the ISO timestamp kubernaut received the signal.|
| `firstSeen`| _string_| FirstSeen is the ISO timestamp of the first occurrence.|
| `lastSeen`| _string_| LastSeen is the ISO timestamp of the most recent occurrence.|
| `signalLabels`| _object (keys:string, values:string)_| SignalLabels are the signal's Kubernetes-style labels.|
| `signalAnnotations`| _object (keys:string, values:string)_| SignalAnnotations are alert-author annotations from the original<br />signal (e.g. description/summary from AlertManager).|
| `enrichmentResults`| _[JSON](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#json-v1-apiextensions-k8s-io)_| EnrichmentResults is the enriched context from SignalProcessing<br />(Kubernetes context, custom labels), free-form per its evolving<br />schema -- same raw-JSON precedent as AgentSessionResult's fields.|
| `signalMode`| _string_| SignalMode controls KA's prompt strategy: "reactive" or "proactive"<br />.|
| `timesOutAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| TimesOutAt is the absolute deadline for this investigation, propagated<br />verbatim from AIAnalysis.Spec.TimesOutAt (itself propagated from<br />RemediationRequest.Status.TimeoutConfig.Analyzing by<br />RemediationOrchestrator, ) by AA at AgentSession creation<br />time. #2170 ( Amendment N): KA's dispatcher independently<br />self-enforces this same deadline (resync loop) so a partitioned or<br />crashed AA replica -- which has no other way to tell KA to stop, now<br />that HTTP polling's CancelSession RPC is gone -- can never leave an<br />investigation running forever. An absolute timestamp (rather than a<br />relative duration) avoids clock-skew ambiguity between AA and KA,<br />mirroring AIAnalysis.Spec.TimesOutAt's own rationale. If nil, KA<br />applies no self-enforced deadline for this AgentSession (AA's own<br />checkInvestigationTimeout fallback-duration enforcement still<br />applies independently on AA's side).|


### AgentSessionStatus


AgentSessionStatus defines the observed state (mutable, KA-only per
KA-065.9 -- AA and AF never write Status, only watch it). AA's
terminal-cancel signal and AF's terminal-close trigger are both driven by
watching this Status (or the object's deletion), never by writing to it
(#2214 / Amendment).

_Appears in:_
- [AgentSession](#agentsession)

| Field| Type| Description|
| ---| ---| ---|
| `phase`| _[AgentSessionPhase](#agentsessionphase)_| Phase is the current lifecycle state, exclusively written by KA.|
| `sessionID`| _string_| SessionID is KA's internal investigation session identifier, used for<br />audit correlation (AU-2/AU-3). Set the instant a KA replica wins the<br />dispatch Lease and begins investigating.|
| `interactive`| _boolean_| Interactive is true once a human driver has taken over this<br />investigation via KA's UpgradeToInteractive (KA-065.5). Written<br />atomically with, never before, the interactive-driver Lease actually<br />being held. AA and AF MUST read this field, not infer interactivity<br />from InvestigationSession existence or any other secondhand signal.|
| `actingUser`| _string_| ActingUser is the authenticated identity currently driving an<br />interactive session, if any.|
| `actingUserGroups`| _string array_| ActingUserGroups are the RBAC-relevant groups of ActingUser.|
| `result`| _[AgentSessionResult](#agentsessionresult)_| Result is the curated investigation outcome, set on the Completed<br />transition (SI-10: never carries internal workflow/validation/<br />alignment state).|
| `evidenceStatus`| _[EvidenceStatus](#evidencestatus)_| EvidenceStatus is retained on failed/cancelled terminal paths where Result<br />is intentionally absent, so evidence classification is never lost.|
| `error`| _string_| Error is a curated, user-facing failure message, set on the Failed<br />transition (SI-11: never a raw internal error string).|
| `reason`| _string_| Reason is a curated, machine-readable classification, set<br />alongside Error. Defined values: AgentSessionReasonCapacityExceeded<br />(, amendment) -- distinguishing a transient,<br />self-resolving capacity rejection<br />(session.ErrMaxInvestigationsReached) from any other investigation<br />failure, so AA can retry instead of permanently failing the<br />AIAnalysis; and AgentSessionReasonTimesOutExceeded -- set on<br />both terminal writes the TimesOutAt deadline self-enforcement can<br />produce (Failed via cancelOnTimeout's direct write, Cancelled via<br />the force-cancel hook), so AA attributes a deadline force-cancel as<br />a timeout rather than an interactive cancel. Empty for all other<br />failure and cancel causes.|
| `dispatchedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| DispatchedAt is the timestamp when a KA replica won the dispatch<br />Lease and began investigating.|
| `completedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| CompletedAt is the timestamp when the session reached a terminal<br />phase (Completed, Failed, or Cancelled).|
| `conditions`| _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#condition-v1-meta) array_| Conditions provide detailed status information.|


### AgentSessionValidationAttempt


AgentSessionValidationAttempt mirrors the retired
agentclient.ValidationAttempt shape as a plain, CRD-native type.

_Appears in:_
- [AgentSessionResult](#agentsessionresult)

| Field| Type| Description|
| ---| ---| ---|
| `attempt`| _integer_||
| `workflowID`| _string_||
| `isValid`| _boolean_||
| `errors`| _string array_||
| `timestamp`| _string_||


### AlignmentFindingStatus


AlignmentFindingStatus captures a single suspicious step on the CRD.

_Appears in:_
- [AlignmentVerdictStatus](#alignmentverdictstatus)

| Field| Type| Description|
| ---| ---| ---|
| `stepIndex`| _integer_| StepIndex is the zero-based index of the evaluated step.|
| `stepKind`| _string_| StepKind is the kind of step (llm_reasoning, tool_result, signal_input).|
| `tool`| _string_| Tool is the tool name if StepKind is tool_result.|
| `explanation`| _string_| Explanation is the shadow agent's explanation for flagging this step.|


### AlignmentVerdictStatus


AlignmentVerdictStatus holds the shadow agent's alignment verdict on the CRD.
Produced by KA (InvestigatorWrapper), mapped by AA (ResponseProcessor).
, #1076: When CircuitBreakerActivated=true, primary LLM results
may be incomplete or compromised; shadow findings are the primary content.

_Appears in:_
- [ReviewStatus](#reviewstatus)

| Field| Type| Description|
| ---| ---| ---|
| `result`| _string_| Result is the overall shadow agent verdict: "clean" or "suspicious".|
| `circuitBreakerActivated`| _boolean_| CircuitBreakerActivated indicates the investigation was terminated early.|
| `summary`| _string_| Summary is a narrative summary of the shadow agent evaluation.|
| `flagged`| _integer_| Flagged is the number of steps flagged as suspicious.|
| `total`| _integer_| Total is the total number of steps evaluated.|
| `findings`| _[AlignmentFindingStatus](#alignmentfindingstatus) array_| Findings contains per-step suspicious findings.|


### AlternativeApproach


AlternativeApproach describes an alternative approach with pros/cons

_Appears in:_
- [ApprovalContext](#approvalcontext)

| Field| Type| Description|
| ---| ---| ---|
| `approach`| _string_| Approach description|
| `prosCons`| _string_| ProsCons analysis|


### AlternativeWorkflow


AlternativeWorkflow contains alternative workflows considered but not selected.
INFORMATIONAL ONLY - NOT for automatic execution.
Helps operators understand AI reasoning during approval decisions.

_Appears in:_
- [RCAResult](#rcaresult)

| Field| Type| Description|
| ---| ---| ---|
| `workflowId`| _string_| Workflow identifier (catalog lookup key)|
| `executionBundle`| _string_| Execution bundle OCI reference (digest-pinned) - resolved by KA|
| `confidence`| _float_| Confidence score (0.0-1.0) - shows why it wasn't selected|
| `rationale`| _string_| Rationale explaining why this workflow was considered|


### AnalysisContext


AnalysisContext captures AI analysis results.

_Appears in:_
- [NotificationContext](#notificationcontext)

| Field| Type| Description|
| ---| ---| ---|
| `approvalReason`| _string_| ApprovalReason explains why approval was required.|
| `rootCause`| _string_| RootCause is the AI-determined root cause summary.|
| `outcome`| _string_| Outcome is the remediation outcome (e.g., "Success", "Failed").|


### AnalysisRequest


AnalysisRequest contains the structured analysis request
 Self-contained context for AIAnalysis

_Appears in:_
- [AIAnalysisSpec](#aianalysisspec)

| Field| Type| Description|
| ---| ---| ---|
| `signalContext`| _[SignalContextInput](#signalcontextinput)_| Signal context from SignalProcessing enrichment|
| `analysisTypes`| _[AnalysisType](#analysistype) array_| Analysis types to perform|


### AnalysisType

_Underlying type:_ _string_

AnalysisType represents a type of analysis to perform.

_Appears in:_
- [AnalysisRequest](#analysisrequest)

_Validation:_
- Enum: [Investigation RootCause WorkflowSelection]

| Value| Description|
| ---| ---|
| `Investigation`||
| `RootCause`||
| `WorkflowSelection`||


### ApprovalAlternative


ApprovalAlternative describes an alternative approach with pros/cons

_Appears in:_
- [RemediationApprovalRequestSpec](#remediationapprovalrequestspec)

| Field| Type| Description|
| ---| ---| ---|
| `approach`| _string_| Alternative approach description|
| `prosCons`| _string_| Pros and cons analysis|


### ApprovalContext


ApprovalContext contains rich context for approval notifications

_Appears in:_
- [ApprovalStatus](#approvalstatus)

| Field| Type| Description|
| ---| ---| ---|
| `rcaConfidence`| _float_| RCAConfidence is nil when the RCA score is unknown.|
| `reason`| _string_| Reason why approval is required|
| `confidenceScore`| _float_| ConfidenceScore from AI analysis (0.0-1.0)|
| `confidenceLevel`| _string_| ConfidenceLevel: "low" \| "medium" \| "high"|
| `investigationSummary`| _string_| InvestigationSummary from KA analysis|
| `evidenceCollected`| _string array_| EvidenceCollected that led to this conclusion|
| `recommendedActions`| _[RecommendedAction](#recommendedaction) array_| RecommendedActions with rationale|
| `alternativesConsidered`| _[AlternativeApproach](#alternativeapproach) array_| AlternativesConsidered with pros/cons|
| `whyApprovalRequired`| _string_| WhyApprovalRequired explains the need for human review|
| `policyEvaluation`| _[PolicyEvaluation](#policyevaluation)_| PolicyEvaluation contains Rego policy evaluation details|


### ApprovalDecision

_Underlying type:_ _string_

ApprovalDecision represents the operator's decision on an approval request

_Appears in:_
- [RemediationApprovalRequestStatus](#remediationapprovalrequeststatus)

_Validation:_
- Enum: [ Approved Rejected Expired Cancelled]

| Value| Description|
| ---| ---|
| ``| ApprovalDecisionPending indicates no decision has been made yet|
| `Approved`| ApprovalDecisionApproved indicates the operator approved the remediation|
| `Rejected`| ApprovalDecisionRejected indicates the operator rejected the remediation|
| `Expired`| ApprovalDecisionExpired indicates the approval request timed out|
| `Cancelled`| ApprovalDecisionCancelled indicates the system cancelled the approval<br />because its parent RemediationRequest was cancelled. Users cannot set it.|


### ApprovalPolicyEvaluation


ApprovalPolicyEvaluation contains Rego policy evaluation results

_Appears in:_
- [RemediationApprovalRequestSpec](#remediationapprovalrequestspec)

| Field| Type| Description|
| ---| ---| ---|
| `policyName`| _string_| Policy name that was evaluated|
| `matchedRules`| _string array_| Rules that matched and triggered approval requirement|
| `decision`| _string_| Policy decision (PascalCase per K8s enum convention, values from PolicyDecision type)|
| `policyHash`| _string_| PolicyHash is the SHA256 hash of the Rego policy that produced this decision.<br />Pinned at approval-request creation time so the decision can be attributed,<br />after the fact, to the exact policy bundle revision that produced it, even if<br />the policy is later hot-reloaded (, , ).<br />Expected format: 64-character hexadecimal string (SHA256 hash); empty if no<br />policy was loaded when the decision was made.|


### ApprovalRecommendedAction


ApprovalRecommendedAction describes a recommended action with rationale

_Appears in:_
- [RemediationApprovalRequestSpec](#remediationapprovalrequestspec)

| Field| Type| Description|
| ---| ---| ---|
| `action`| _string_| Action description|
| `rationale`| _string_| Rationale for this action|


### ApprovalStatus


ApprovalStatus bundles human-approval-gating signals set by the Analyzing
phase's Rego evaluation (God-struct decomposition, #2189 follow-up).

_Appears in:_
- [AIAnalysisStatus](#aianalysisstatus)

| Field| Type| Description|
| ---| ---| ---|
| `approvalRequired`| _boolean_| True if approval is required (confidence < 80% or policy requires)|
| `approvalReason`| _string_| Reason why approval is required (when ApprovalRequired=true)|
| `approvalContext`| _[ApprovalContext](#approvalcontext)_| Rich context for approval notification|


### ApprovalTargetContext


ApprovalTargetContext freezes both the signal target and the original
remediation target, including its absence, for approval-scoped execution.

_Appears in:_
- [RemediationApprovalRequestSpec](#remediationapprovalrequestspec)

| Field| Type| Description|
| ---| ---| ---|
| `signalTarget`| _[ResourceIdentifier](#resourceidentifier)_| SignalTarget is the signal-derived resource from the parent request.|
| `signalClusterId`| _string_| SignalClusterID identifies the signal's source cluster.|
| `remediationTarget`| _[ResourceIdentifier](#resourceidentifier)_| RemediationTarget is the AI-selected target, when one was supplied.|


### BlockClearanceDetails


BlockClearanceDetails tracks the clearing of PreviousExecutionFailed blocks
Required for SOC2 CC7.3 (Immutability), CC7.4 (Completeness), CC8.1 (Attribution)
Preserves audit trail when operators clear execution blocks after investigation

_Appears in:_
- [WorkflowExecutionStatus](#workflowexecutionstatus)

| Field| Type| Description|
| ---| ---| ---|
| `clearedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| ClearedAt is the timestamp when the block was cleared|
| `clearedBy`| _string_| ClearedBy is the Kubernetes user who cleared the block<br />Extracted from request context (if available) or annotation value<br />Format: username@domain or service-account:namespace:name<br />Example: "admin@kubernaut.ai" or "service-account:kubernaut-system:operator"|
| `clearReason`| _string_| ClearReason is the operator-provided reason for clearing<br />Required for audit trail accountability<br />Example: "manual investigation complete, cluster state verified"|
| `clearMethod`| _string_| ClearMethod indicates how the block was cleared<br />Annotation: Via kubernaut.ai/clear-execution-block annotation<br />APIEndpoint: Via dedicated clearing API endpoint (future)<br />StatusField: Via direct status field update (future)|


### BlockReason

_Underlying type:_ _string_

BlockReason represents the reason why a RemediationRequest is blocked (non-terminal).

_Appears in:_
- [RoutingStatus](#routingstatus)

_Validation:_
- Enum: [ConsecutiveFailures DuplicateInProgress ResourceBusy RecentlyRemediated ExponentialBackoff UnmanagedResource IneffectiveChain]

| Value| Description|
| ---| ---|
| `ConsecutiveFailures`| BlockReasonConsecutiveFailures indicates remediation failed 3+ times consecutively.<br />This is a temporary block with a 1-hour cooldown period.|
| `DuplicateInProgress`| BlockReasonDuplicateInProgress indicates another RR with the same fingerprint is active.<br />This prevents Gateway RR flood by keeping the duplicate in non-terminal Blocked state.|
| `ResourceBusy`| BlockReasonResourceBusy indicates another WorkflowExecution is running on the same target.<br />This prevents concurrent modifications to the same Kubernetes resource.|
| `RecentlyRemediated`| BlockReasonRecentlyRemediated indicates the same workflow+target was executed recently.<br />This enforces a cooldown period (default 5 minutes) to prevent redundant executions.|
| `ExponentialBackoff`| BlockReasonExponentialBackoff indicates pre-execution failures require a backoff period.<br />This implements graduated retry for transient infrastructure failures.|
| `UnmanagedResource`| BlockReasonUnmanagedResource indicates the target resource is not managed by Kubernaut.<br />The resource or namespace does not have the kubernaut.ai/managed=true label.<br />RO will retry with exponential backoff (5s → 10s → ... → 5min) until RR times out.|
| `IneffectiveChain`| BlockReasonIneffectiveChain indicates consecutive remediations for the same target<br />have been ineffective (resource keeps reverting or health doesn't improve).<br />Escalates to human review via NotificationRequest.|


### CancellationSource

_Underlying type:_ _string_

CancellationSource identifies the authoritative source that requested RR
cancellation.

_Appears in:_
- [CancellationStatus](#cancellationstatus)

_Validation:_
- Enum: [User Deletion System]

| Value| Description|
| ---| ---|
| `User`||
| `Deletion`||
| `System`||


### CancellationState

_Underlying type:_ _string_

CancellationState describes the cancellation request lifecycle recorded on
the parent RR. Child stop acknowledgements are owned by the child CRDs.

_Appears in:_
- [CancellationStatus](#cancellationstatus)

_Validation:_
- Enum: [Requested InProgress Completed Failed]

| Value| Description|
| ---| ---|
| `Requested`||
| `InProgress`||
| `Completed`||
| `Failed`||


### CancellationStatus


CancellationStatus records the durable, idempotent cancellation request and
its aggregate parent-level state. It deliberately does not claim that child
or backend work has stopped; that evidence is reported by each child.

_Appears in:_
- [RemediationRequestStatus](#remediationrequeststatus)

| Field| Type| Description|
| ---| ---| ---|
| `requestID`| _string_| RequestID is stable across retries and controller restarts.|
| `requestedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| RequestedAt records when cancellation was first accepted.|
| `requestedBy`| _string_| RequestedBy identifies the authenticated actor or system controller.|
| `source`| _[CancellationSource](#cancellationsource)_| Source identifies the cancellation authority.|
| `reason`| _string_| Reason describes why cancellation was requested.|
| `state`| _[CancellationState](#cancellationstate)_| State is the parent-level cancellation lifecycle state.|
| `lastError`| _string_| LastError contains the latest observable cancellation failure, if any.|
| `retryCount`| _integer_| RetryCount records bounded cancellation attempts for operator visibility.|


### CompletionStatus


CompletionStatus tracks terminal-phase outcome details: failure/timeout
reason, manual-review escalation flag, and notification delivery tracking.

_Appears in:_
- [RemediationRequestStatus](#remediationrequeststatus)

| Field| Type| Description|
| ---| ---| ---|
| `failurePhase`| _[FailurePhase](#failurephase)_| FailurePhase indicates which orchestration phase failed.<br />Only set when OverallPhase = Failed.|
| `failureReason`| _string_| FailureReason provides a human-readable reason for the failure<br />Only set when OverallPhase = "failed"|
| `requiresManualReview`| _boolean_| RequiresManualReview indicates that this remediation cannot proceed automatically<br />and requires operator intervention.|
| `outcome`| _string_| Outcome indicates the remediation result when completed.|
| `timeoutPhase`| _[RemediationPhase](#remediationphase)_| TimeoutPhase indicates which orchestration phase timed out.<br />Only set when OverallPhase = TimedOut.|
| `timeoutTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| TimeoutTime records when the timeout occurred<br />Only set when OverallPhase = "timeout"|
| `notificationRequestRefs`| _[ObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectreference-v1-core) array_| NotificationRequestRefs tracks all notification CRDs created for this remediation.|
| `notificationStatus`| _string_| NotificationStatus tracks the delivery status of notification(s) for this remediation.<br />Values: "Pending", "InProgress", "Sent", "Failed", "Cancelled"|
| `approvalNotificationSent`| _boolean_| ApprovalNotificationSent prevents duplicate notifications when AIAnalysis requires approval|


### ConnectionState

_Underlying type:_ _string_

ConnectionState represents the SSE connection state.

_Appears in:_
- [InvestigationSessionStatus](#investigationsessionstatus)


| Value| Description|
| ---| ---|
| `Connected`||
| `Disconnected`||


### DedupContext


DedupContext captures deduplication context .

_Appears in:_
- [NotificationContext](#notificationcontext)

| Field| Type| Description|
| ---| ---| ---|
| `duplicateCount`| _string_| DuplicateCount is the number of duplicate signals.|


### DeduplicationStatus


DeduplicationStatus tracks signal occurrence for deduplication.
OWNER: Gateway Service (exclusive write access)

_Appears in:_
- [RemediationRequestStatus](#remediationrequeststatus)

| Field| Type| Description|
| ---| ---| ---|
| `firstSeenAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| FirstSeenAt is when this signal fingerprint was first observed|
| `lastSeenAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| LastSeenAt is when this signal fingerprint was last observed|
| `occurrenceCount`| _integer_| OccurrenceCount tracks how many times this signal has been seen|


### DeliveryAttempt


DeliveryAttempt records a single delivery attempt to a channel

_Appears in:_
- [NotificationRequestStatus](#notificationrequeststatus)

| Field| Type| Description|
| ---| ---| ---|
| `channel`| _[DeliveryChannelName](#deliverychannelname)_| Channel name|
| `attempt`| _integer_| Attempt number (1-based)|
| `timestamp`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| Timestamp of this attempt|
| `status`| _[DeliveryAttemptStatus](#deliveryattemptstatus)_| Status of this attempt (success, failed, timeout, invalid)|
| `error`| _string_| Error message if failed|
| `durationSeconds`| _float_| Duration of delivery attempt in seconds|


### DeliveryAttemptStatus

_Underlying type:_ _string_


_Appears in:_
- [DeliveryAttempt](#deliveryattempt)

_Validation:_
- Enum: [success failed timeout invalid]

| Value| Description|
| ---| ---|
| `success`||
| `failed`||
| `timeout`||
| `invalid`||


### DeliveryChannelName

_Underlying type:_ _string_


_Appears in:_
- [DeliveryAttempt](#deliveryattempt)


### EAComponents


EAComponents tracks the completion state and scores of each assessment component.
The EM updates these fields as each component check completes.
This enables restart recovery: if EM restarts mid-assessment, it can skip
already-completed components by checking these flags.

_Appears in:_
- [EffectivenessAssessmentStatus](#effectivenessassessmentstatus)

| Field| Type| Description|
| ---| ---| ---|
| `healthAssessed`| _boolean_| HealthAssessed indicates whether the health check has been completed.|
| `healthScore`| _float_| HealthScore is the health check score (0.0-1.0), nil if not yet assessed.|
| `hashComputed`| _boolean_| HashComputed indicates whether the spec hash comparison has been completed.|
| `postRemediationSpecHash`| _string_| PostRemediationSpecHash is the hash of the target resource spec after remediation.|
| `currentSpecHash`| _string_| CurrentSpecHash is the most recent hash of the target resource spec,<br />re-computed on each reconcile after HashComputed is true .<br />If it differs from PostRemediationSpecHash, spec drift was detected.|
| `alertAssessed`| _boolean_| AlertAssessed indicates whether the alert resolution check has been completed.|
| `alertScore`| _float_| AlertScore is the alert resolution score (0.0 or 1.0), nil if not yet assessed.|
| `metricsAssessed`| _boolean_| MetricsAssessed indicates whether the metric comparison has been completed.|
| `metricsScore`| _float_| MetricsScore is the metric comparison score (0.0-1.0), nil if not yet assessed.|
| `alertDecayRetries`| _integer_| AlertDecayRetries tracks the number of times the EM re-checked a firing alert<br />during decay monitoring. Incremented each reconcile where isAlertDecay returns true.<br />A non-zero value means the EM confirmed the resource was healthy but the alert<br />persisted, indicating Prometheus lookback window decay.|


### EAConfig


EAConfig contains assessment configuration set by the RO at creation time.
StabilizationWindow controls how long the EM waits after remediation before
starting assessment checks. HashComputeDelay and AlertCheckDelay are optional
Duration-based delays that the RO computes based on target type and signal mode.
All other assessment parameters (PrometheusEnabled, AlertManagerEnabled,
ValidityWindow) are EM-internal configuration read from effectivenessmonitor.Config.
The EM emits individual component audit events to DataStorage; the overall
effectiveness score is computed by DataStorage on demand, not by the EM.

_Appears in:_
- [EffectivenessAssessmentSpec](#effectivenessassessmentspec)

| Field| Type| Description|
| ---| ---| ---|
| `stabilizationWindow`| _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#duration-v1-meta)_| StabilizationWindow is the duration to wait after remediation before assessment.<br />Set by the Remediation Orchestrator. The EM uses this to delay assessment<br />until the system stabilizes post-remediation.|
| `hashComputeDelay`| _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#duration-v1-meta)_| HashComputeDelay is the duration to defer post-remediation spec hash computation<br />after EA creation. Set by the RO for async-managed targets (GitOps, operator<br />CRDs) where spec changes propagate after the WorkflowExecution completes.<br />The EM computes the deferral deadline as: creation + HashComputeDelay.<br />Nil means compute immediately (sync workflows, backward compatible).|
| `alertCheckDelay`| _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#duration-v1-meta)_| AlertCheckDelay is an additional duration to defer alert resolution checks<br />beyond the StabilizationWindow. Set by the RO for proactive (predictive) alerts<br />where the underlying Prometheus alert (e.g. predict_linear) requires extra time<br />to resolve after remediation.<br />The EM computes AlertManagerCheckAfter as:<br /> creation + StabilizationWindow + AlertCheckDelay<br />Nil means no additional delay (AlertManagerCheckAfter = PrometheusCheckAfter).|


## EffectivenessAssessment


EffectivenessAssessment is the Schema for the effectivenessassessments API.
It is created by the Remediation Orchestrator and watched by the Effectiveness Monitor.


| Field| Type| Description|
| ---| ---| ---|
| `apiVersion`| _string_| `kubernaut.ai/v1alpha1`|
| `kind`| _string_| `EffectivenessAssessment`|
| `metadata`| _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_| Refer to the Kubernetes API documentation for fields of `metadata`.|
| `spec`| _[EffectivenessAssessmentSpec](#effectivenessassessmentspec)_||
| `status`| _[EffectivenessAssessmentStatus](#effectivenessassessmentstatus)_||


### EffectivenessAssessmentSpec


EffectivenessAssessmentSpec defines the desired state of an EffectivenessAssessment.

The spec is set by the Remediation Orchestrator at creation time and is immutable.
Immutability is enforced by CEL validation (self == oldSelf) to prevent tampering.

_Appears in:_
- [EffectivenessAssessment](#effectivenessassessment)

| Field| Type| Description|
| ---| ---| ---|
| `correlationID`| _string_| CorrelationID is the name of the parent RemediationRequest.<br />Used as the correlation ID for audit events .|
| `remediationRequestPhase`| _string_| RemediationRequestPhase is the RemediationRequest's OverallPhase at the time<br />the EA was created. Captured as an immutable spec field so the EM can branch<br />assessment logic based on the RR outcome (Verifying, Completed, Failed, TimedOut).<br />Verifying: happy path — WFE succeeded, EA created while RR awaits assessment .<br />Previously stored as the mutable label kubernaut.ai/rr-phase; moved to spec<br />for immutability and security.|
| `signalTarget`| _[TargetResource](#targetresource)_| SignalTarget is the resource that triggered the alert.<br />Source: RR.Spec.TargetResource (from Gateway alert extraction).<br />Used by: health assessment, alert resolution, metrics queries .|
| `remediationTarget`| _[TargetResource](#targetresource)_| RemediationTarget is the resource the workflow modified.<br />Source: AA.Status.RootCauseAnalysis.RemediationTarget (from KA RCA resolution).<br />Used by: spec hash computation, drift detection .|
| `config`| _[EAConfig](#eaconfig)_| Config contains the assessment configuration parameters.|
| `remediationCreatedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| RemediationCreatedAt is the creation timestamp of the parent RemediationRequest.<br />Set by the RO at EA creation time from rr.CreationTimestamp.<br />Used by the audit manager to compute resolution_time_seconds in the<br />assessment.completed event (CompletedAt - RemediationCreatedAt).|
| `signalName`| _string_| SignalName is the original alert/signal name from the parent RemediationRequest.<br />Set by the RO at EA creation time from rr.Spec.SignalName.<br />Used by the audit manager to populate the signal_name field in assessment.completed<br />events (OBS-1: distinct from CorrelationID which is the RR name).|
| `preRemediationSpecHash`| _string_| PreRemediationSpecHash is the canonical spec hash of the target resource BEFORE<br />remediation was applied. Copied from rr.Status.EnsureOperatorAudit.PreRemediationSpecHash by the RO<br />at EA creation time. The EM uses this to compare pre vs post-remediation state<br />for spec drift detection, eliminating the need to query DataStorage audit events.|
| `clusterID`| _string_| Remote cluster identifier for fleet-managed signals.<br />When non-empty, the EM routes target-facing reads (health, alert, hash)<br />to the remote cluster via ReaderFactory.<br />Propagated from RemediationRequest.Spec.ClusterID by the Remediation Orchestrator.|


### EffectivenessAssessmentStatus


EffectivenessAssessmentStatus defines the observed state of an EffectivenessAssessment.

_Appears in:_
- [EffectivenessAssessment](#effectivenessassessment)

| Field| Type| Description|
| ---| ---| ---|
| `phase`| _string_| Phase is the current lifecycle phase of the assessment.|
| `cancellationRetryCount`| _integer_| CancellationRetryCount records persisted retries while the assessment<br />transitions through the cancellation handshake.|
| `validityDeadline`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| ValidityDeadline is the absolute time after which the assessment expires.<br />Computed by the EM controller on first reconciliation as:<br /> EA.creationTimestamp + validityWindow (from EM config).<br />This follows Kubernetes spec/status convention: the RO sets desired state<br />(StabilizationWindow in spec), and the EM computes observed/derived state<br />(ValidityDeadline in status). This prevents misconfiguration where<br />StabilizationWindow > ValidityDeadline.|
| `prometheusCheckAfter`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| PrometheusCheckAfter is the earliest time to query Prometheus for metrics.<br />Computed by the EM controller on first reconciliation as:<br /> EA.creationTimestamp + StabilizationWindow (from EA spec).<br />Stored in status to avoid recomputation on every reconcile and for<br />operator observability of the assessment timeline.|
| `alertManagerCheckAfter`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| AlertManagerCheckAfter is the earliest time to check AlertManager for alert resolution.<br />Computed by the EM controller on first reconciliation as:<br /> EA.creationTimestamp + StabilizationWindow + AlertCheckDelay (if set).<br />When AlertCheckDelay is nil, equals PrometheusCheckAfter.<br />Stored in status to avoid recomputation on every reconcile and for<br />operator observability of the assessment timeline.|
| `components`| _[EAComponents](#eacomponents)_| Components tracks the completion state of each assessment component.|
| `assessmentReason`| _string_| AssessmentReason describes why the assessment completed with this outcome.|
| `completedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| CompletedAt is the timestamp when the assessment finished.|
| `message`| _string_| Message provides human-readable details about the current state.|
| `conditions`| _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#condition-v1-meta) array_| Conditions represent the latest available observations of the EA's state.|


### EnrichmentConfig


EnrichmentConfig specifies per-signal enrichment settings.
V2.0 PLACEHOLDER: These fields are currently NOT read by the controller.
All signals use the global enrichment config from the controller's YAML configuration
(enrichment.cacheTtl, enrichment.timeout). Per-signal overrides will be implemented in V2.0.

_Appears in:_
- [SignalProcessingSpec](#signalprocessingspec)

| Field| Type| Description|
| ---| ---| ---|
| `enableClusterState`| _boolean_| Enable cluster state enrichment|
| `enableMetrics`| _boolean_| Enable metrics enrichment|
| `enableHistorical`| _boolean_| Enable historical enrichment|
| `timeout`| _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#duration-v1-meta)_| Timeout for enrichment operations|


### Environment

_Underlying type:_ _string_

Environment represents a canonical deployment environment.
 4 canonical environments + Unknown fallback.

_Appears in:_
- [EnvironmentClassification](#environmentclassification)

_Validation:_
- Enum: [Production Staging Development Test Unknown]

| Value| Description|
| ---| ---|
| `Production`||
| `Staging`||
| `Development`||
| `Test`||
| `Unknown`||


### EnvironmentClassification


EnvironmentClassification from .

 V2.0: Removed signal-labels source (security vulnerability)

_Appears in:_
- [SignalProcessingStatus](#signalprocessingstatus)

| Field| Type| Description|
| ---| ---| ---|
| `environment`| _[Environment](#environment)_||
| `source`| _string_| Source of classification: namespace-labels, rego-inference, default|
| `classifiedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| When classification was performed|


### EvidenceFailureClass

_Underlying type:_ _string_

EvidenceFailureClass is a closed, server-owned terminal evidence class.

_Appears in:_
- [EvidenceSourceStatus](#evidencesourcestatus)
- [EvidenceStatus](#evidencestatus)


| Value| Description|
| ---| ---|
| `none`||
| `history_based_ineffective_remediation`||
| `rca_incomplete`||
| `evidence_transport_unavailable`||
| `schema_client_request_failure`||


### EvidenceOutcome

_Underlying type:_ _string_

EvidenceOutcome is a closed source/terminal outcome.

_Appears in:_
- [EvidenceSourceStatus](#evidencesourcestatus)
- [EvidenceStatus](#evidencestatus)


| Value| Description|
| ---| ---|
| `success`||
| `partial`||
| `skipped`||
| `valid_empty`||
| `transport_unavailable`||
| `schema_client_failure`||
| `canceled`||
| `sources_truncated`||


### EvidenceSource

_Underlying type:_ _string_

EvidenceSource identifies a bounded evidence producer.

_Appears in:_
- [EvidenceSourceStatus](#evidencesourcestatus)
- [EvidenceStatus](#evidencestatus)


| Value| Description|
| ---| ---|
| `remediation_history`||
| `owner_chain`||
| `detected_labels`||
| `mcp`||
| `context_tool`||


### EvidenceSourceStatus


EvidenceSourceStatus preserves one bounded status per target/source pair.

_Appears in:_
- [EvidenceStatus](#evidencestatus)

| Field| Type| Description|
| ---| ---| ---|
| `version`| _string_||
| `class`| _[EvidenceFailureClass](#evidencefailureclass)_||
| `source`| _[EvidenceSource](#evidencesource)_||
| `outcome`| _[EvidenceOutcome](#evidenceoutcome)_||
| `targetRef`| _string_||
| `clusterID`| _string_||
| `logicalTool`| _string_||
| `attempts`| _integer_||
| `lastFailureCode`| _string_||
| `correlationID`| _string_||


### EvidenceStatus


EvidenceStatus is the bounded optional evidence projection on AIAnalysis.

_Appears in:_
- [InvestigationMetadata](#investigationmetadata)

| Field| Type| Description|
| ---| ---| ---|
| `version`| _string_||
| `class`| _[EvidenceFailureClass](#evidencefailureclass)_||
| `source`| _[EvidenceSource](#evidencesource)_||
| `outcome`| _[EvidenceOutcome](#evidenceoutcome)_||
| `targetRef`| _string_||
| `clusterID`| _string_||
| `logicalTool`| _string_||
| `attempts`| _integer_||
| `lastFailureCode`| _string_||
| `correlationID`| _string_||
| `sources`| _[EvidenceSourceStatus](#evidencesourcestatus) array_||
| `sourcesTruncated`| _boolean_||


### ExecutionContext


ExecutionContext captures execution and retry data.

_Appears in:_
- [NotificationContext](#notificationcontext)

| Field| Type| Description|
| ---| ---| ---|
| `retryCount`| _string_| RetryCount is the number of retries attempted.|
| `maxRetries`| _string_| MaxRetries is the maximum number of retries allowed.|
| `lastExitCode`| _string_| LastExitCode is the last exit code from the workflow execution.|
| `previousExecution`| _string_| PreviousExecution is the name of the previous WorkflowExecution.|
| `timeoutPhase`| _string_| TimeoutPhase is the phase that timed out.|
| `phaseTimeout`| _string_| PhaseTimeout is the duration string for the phase timeout.|


### ExecutionStatusSummary


ExecutionStatusSummary captures key execution resource status fields
Lightweight summary for both Tekton PipelineRun and K8s Job backends

_Appears in:_
- [WorkflowExecutionStatus](#workflowexecutionstatus)

| Field| Type| Description|
| ---| ---| ---|
| `status`| _[ConditionStatus](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#conditionstatus-v1-core)_| Status of the execution resource (Unknown, True, False)|
| `reason`| _string_| Reason from the execution resource (e.g., "Succeeded", "Failed", "Running")|
| `message`| _string_| Message from the execution resource|
| `completedTasks`| _integer_| CompletedTasks count|
| `totalTasks`| _integer_| TotalTasks count (from pipeline spec)|
| `retryCount`| _integer_| RetryCount is the number of pod-failure attempts tolerated by<br />PodFailurePolicy ( AC10 / ) before the Job reached a<br />terminal state. Captured unconditionally from job.Status.Failed<br />(Job engine only); 0 when no pod failures occurred or for the Tekton<br />engine (PipelineRun has no equivalent retry-tolerance mechanism).|


### FailureDetails


FailureDetails contains structured failure classification information

_Appears in:_
- [WorkflowExecutionStatus](#workflowexecutionstatus)

| Field| Type| Description|
| ---| ---| ---|
| `failedTaskIndex`| _integer_| FailedTaskIndex is 0-indexed position of failed task in pipeline|
| `failedTaskName`| _string_| FailedTaskName is the name of the failed Tekton Task|
| `failedStepName`| _string_| FailedStepName is the name of the failed step within the task (if available)<br />Tekton tasks can have multiple steps; this identifies the specific step|
| `reason`| _string_| Reason is a Kubernetes-style reason code<br />Used for deterministic failure classification by RO|
| `message`| _string_| Message is human-readable error message (for logging/UI/notifications)|
| `exitCode`| _integer_| ExitCode from container (if applicable)<br />Useful for script-based tasks that return specific exit codes|
| `failedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| FailedAt is the timestamp when the failure occurred|
| `executionTimeBeforeFailure`| _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#duration-v1-meta)_| ExecutionTimeBeforeFailure is how long the workflow ran before failing|
| `naturalLanguageSummary`| _string_| NaturalLanguageSummary is a human/LLM-readable failure description<br />Generated by WE controller from structured data above<br />Used by:<br /> - RO: Included in failure notifications<br /> - Notification: Included in user-facing failure alerts|
| `wasExecutionFailure`| _boolean_| WasExecutionFailure indicates whether the failure occurred during workflow execution<br />true = workflow RAN and failed (non-idempotent actions may have occurred)<br />false = workflow failed BEFORE execution (validation, image pull, quota, etc.)<br />CRITICAL: Execution failures (true) block ALL future retries for this target<br /> Pre-execution failures (false) get exponential backoff|


### FailureInfo


FailureInfo bundles the error message and consecutive-failure retry
bookkeeping tracked across SignalProcessing's error/timeout handling
(God-struct decomposition, SignalProcessingStatus previously
carried these as 3 separate top-level fields).

_Appears in:_
- [SignalProcessingStatus](#signalprocessingstatus)

| Field| Type| Description|
| ---| ---| ---|
| `error`| _string_| Error information|
| `consecutiveFailures`| _integer_| ConsecutiveFailures tracks the number of consecutive transient failures.<br />Used with shared backoff for exponential retry delays .<br />Reset to 0 on successful phase transition.|
| `lastFailureTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| LastFailureTime records when the last failure occurred.<br />Used to determine if enough time has passed for retry.|


### FailurePhase

_Underlying type:_ _string_

FailurePhase represents the orchestration phase where a failure occurred.
 PascalCase for CRD phase values.

_Appears in:_
- [CompletionStatus](#completionstatus)

_Validation:_
- Enum: [Configuration SignalProcessing AIAnalysis Approval WorkflowExecution EffectivenessAssessment Blocked Deduplicated]

| Value| Description|
| ---| ---|
| `Configuration`||
| `SignalProcessing`||
| `AIAnalysis`||
| `Approval`||
| `WorkflowExecution`||
| `EffectivenessAssessment`||
| `Blocked`||
| `Deduplicated`| FailurePhaseDeduplicated indicates an RR that inherited a failure from a<br />deduplicated WorkflowExecution collision . Excluded from<br />consecutive failure counting per .|


### InteractiveSessionInfo


InteractiveSessionInfo tracks the dynamic takeover session for MCP interactive mode.
 Observability-only status field showing who is driving the investigation.
 Operators can see the current driver via kubectl.

_Appears in:_
- [AIAnalysisStatus](#aianalysisstatus)

| Field| Type| Description|
| ---| ---| ---|
| `sessionId`| _string_| SessionID is the KA-assigned interactive session identifier|
| `mcpSessionId`| _string_| MCPSessionID is the go-sdk MCP session identifier|
| `actingUser`| _string_| ActingUser is the resolved identity currently driving the investigation|
| `actingUserGroups`| _string array_| ActingUserGroups are the groups of the user driving the investigation<br />(, #774)|
| `startedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| StartedAt is when the user took over|
| `completedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| CompletedAt is when the user disconnected (KA resumed autonomous)|


### InvestigationMetadata


InvestigationMetadata bundles KA execution bookkeeping: correlation ID,
duration, non-fatal warnings, validation-attempt history, degraded-mode
flag, and the retry counter used by 's backoff logic
(God-struct decomposition, #2189 follow-up).

_Appears in:_
- [AIAnalysisStatus](#aianalysisstatus)

| Field| Type| Description|
| ---| ---| ---|
| `evidenceStatus`| _[EvidenceStatus](#evidencestatus)_| EvidenceStatus is the bounded server-owned evidence projection copied from<br />KA. It is additive and does not alter existing reason/subreason routing.|
| `investigationId`| _string_| KA investigation ID for correlation|
| `investigationTime`| _integer_| Investigation duration in seconds|
| `warnings`| _string array_| Non-fatal warnings from KA (e.g., low confidence)|
| `validationAttemptsHistory`| _[ValidationAttempt](#validationattempt) array_| ValidationAttemptsHistory contains complete history of all KA validation attempts<br />Per KA retries up to 3 times with LLM self-correction<br />This field provides audit trail for operator notifications and debugging|
| `degradedMode`| _boolean_| DegradedMode indicates if the analysis ran with degraded capabilities<br />(e.g., Rego policy evaluation failed, using safe defaults)|
| `totalAnalysisTime`| _integer_| TotalAnalysisTime is the total duration of the analysis in milliseconds|
| `consecutiveFailures`| _integer_| ConsecutiveFailures tracks retry attempts for exponential backoff<br /> Reset to 0 on success, increment on transient failure<br />Used with for retry logic with jitter|


## InvestigationSession


InvestigationSession links an A2A task to kubernaut pipeline CRDs.
It enables session persistence across AF restarts and user reconnections.
OwnerReference to the associated RemediationRequest ensures automatic
garbage collection when the RR's retention TTL expires.


| Field| Type| Description|
| ---| ---| ---|
| `apiVersion`| _string_| `kubernaut.ai/v1alpha1`|
| `kind`| _string_| `InvestigationSession`|
| `metadata`| _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_| Refer to the Kubernetes API documentation for fields of `metadata`.|
| `spec`| _[InvestigationSessionSpec](#investigationsessionspec)_||
| `status`| _[InvestigationSessionStatus](#investigationsessionstatus)_||


### InvestigationSessionSpec


InvestigationSessionSpec defines the desired state (immutable after creation).

_Appears in:_
- [InvestigationSession](#investigationsession)

| Field| Type| Description|
| ---| ---| ---|
| `remediationRequestRef`| _[ObjectRef](#objectref)_| RemediationRequestRef references the RR this session investigates.<br />The InvestigationSession MUST be created in the same namespace as the RR.<br />OwnerReference is set to this RR for cascade deletion.|
| `a2aTaskID`| _string_| A2ATaskID is the A2A task identifier for client reconnection.|
| `userIdentity`| _[SessionUser](#sessionuser)_| UserIdentity captures the authenticated user from the originating JWT.|
| `joinMode`| _[SessionJoinMode](#sessionjoinmode)_| JoinMode indicates whether the user started or joined the investigation.|


### InvestigationSessionStatus


InvestigationSessionStatus defines the observed state (mutable, AF-only).

_Appears in:_
- [InvestigationSession](#investigationsession)

| Field| Type| Description|
| ---| ---| ---|
| `phase`| _[SessionPhase](#sessionphase)_| Phase is the current lifecycle state.|
| `aiAnalysisRef`| _string_| AIAnalysisRef is the name of the discovered AIAnalysis CRD.|
| `kaCorrelationID`| _string_| KACorrelationID is the correlation ID from KA's /analyze response.|
| `connectionState`| _[ConnectionState](#connectionstate)_| ConnectionState tracks the SSE connection state.|
| `startedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| StartedAt is the session creation timestamp.|
| `completedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| CompletedAt is the timestamp when the session reached a terminal state.|
| `disconnectedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| DisconnectedAt is the last disconnect timestamp.|
| `reconnectedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| ReconnectedAt is the last reconnect timestamp.|
| `leaseHolder`| _string_| LeaseHolder is the identity of the current session driver (from KA Lease holderIdentity).<br />Empty when no lease is held.|
| `leaseAcquiredAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| LeaseAcquiredAt is the timestamp when the lease was acquired.|
| `message`| _string_| Message is a human-readable description of the current state.|
| `conditions`| _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#condition-v1-meta) array_| Conditions provide detailed status information.|


### KASession


KASession tracks the async Kubernaut Agent session lifecycle.
KA-064.4: AA controller session tracking
KA-064.5: Session regeneration on 404 (KA restart)
the root InvestigationSession type in api/investigationsession/v1alpha1/.

_Appears in:_
- [AIAnalysisStatus](#aianalysisstatus)

| Field| Type| Description|
| ---| ---| ---|
| `id`| _string_| Session ID returned by Kubernaut Agent on submit (cleared on session loss)|
| `agentSessionRef`| _[ObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectreference-v1-core)_| AgentSessionRef is the persisted recovery identity for the Kubernetes<br />AgentSession object. Recovery validates its UID, owner, and immutable spec<br />identity before reuse ( schema foundation).|
| `generation`| _integer_| Generation counter tracking session regenerations (0 = first session, incremented on 404)|
| `interactive`| _boolean_| Interactive indicates the session was submitted with interactive=true (IS CRD present at submit time).<br /> Used to detect takeover/deletion state mismatches during polling.|
| `lastPolled`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| LastPolled timestamp of the last poll attempt|
| `createdAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| CreatedAt timestamp when the current session was created|
| `pollCount`| _integer_| PollCount tracks the number of handleSessionRunning reconciles for<br />observability. #2204 (2026-08-20): no longer tied to a fixed poll<br />interval -- the AgentSession watch drives most reconciles, with a<br />deadline-driven backstop requeue (InvestigatingHandler.backstopRequeueAfter)<br />as the only remaining safety net.|
| `consecutiveGetResultErrors`| _integer_| ConsecutiveGetResultErrors tracks consecutive 409 errors from GetSessionResult.<br />#1390: After 3 consecutive 409s, the session is regenerated to break the polling loop.<br />Reset to 0 on any successful GetSessionResult call.|
| `backoffUntil`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| BackoffUntil is the earliest time the Investigating handler is allowed<br />to run again after a session-lost regeneration. #2080 recurrence: the<br />controller's own self-watch predicate (aiAnalysisUpdatePredicate) wakes<br />the reconciler immediately whenever ID changes -- which handleSessionLost's<br />regeneration writes do on every attempt -- bypassing the RequeueAfter<br />backoff it just computed. This durable deadline is checked BEFORE the<br />handler runs (reconcileInvestigating), regardless of what woke the<br />reconciler, so an early wake-up is absorbed instead of spending another<br />regeneration attempt.|


### LineageContext


LineageContext tracks parent resource references for audit correlation .

_Appears in:_
- [NotificationContext](#notificationcontext)

| Field| Type| Description|
| ---| ---| ---|
| `remediationRequest`| _string_| RemediationRequest is the name of the parent RemediationRequest.|
| `aiAnalysis`| _string_| AIAnalysis is the name of the parent AIAnalysis.|


### NotificationContext


NotificationContext provides structured context for a notification,
replacing the former unstructured Metadata map[string]string.

_Appears in:_
- [NotificationRequestSpec](#notificationrequestspec)

| Field| Type| Description|
| ---| ---| ---|
| `lineage`| _[LineageContext](#lineagecontext)_| Lineage tracks parent resource references for audit correlation.|
| `workflow`| _[WorkflowContext](#workflowcontext)_| Workflow captures selected workflow details (approval/completion notifications).|
| `analysis`| _[AnalysisContext](#analysiscontext)_| Analysis captures AI analysis results (approval/completion notifications).|
| `review`| _[ReviewContext](#reviewcontext)_| Review captures manual review context (manual-review notifications).|
| `execution`| _[ExecutionContext](#executioncontext)_| Execution captures execution and retry context (manual-review WE source, timeout notifications).|
| `dedup`| _[DedupContext](#dedupcontext)_| Dedup captures deduplication context (bulk duplicate notifications).|
| `target`| _[TargetContext](#targetcontext)_| Target captures target resource context (timeout notifications).|
| `verification`| _[VerificationContext](#verificationcontext)_| Verification captures EA verification results (completion notifications, #318).<br />Enables routing rules to match on verification outcome (e.g., inconclusive -> escalation).|


### NotificationPhase

_Underlying type:_ _string_


_Appears in:_
- [NotificationRequestStatus](#notificationrequeststatus)

_Validation:_
- Enum: [Pending Sending Retrying Sent PartiallySent Failed]

| Value| Description|
| ---| ---|
| `Pending`||
| `Sending`||
| `Retrying`||
| `Sent`||
| `PartiallySent`||
| `Failed`||


### NotificationPriority

_Underlying type:_ _string_


_Appears in:_
- [NotificationRequestSpec](#notificationrequestspec)

_Validation:_
- Enum: [Critical High Medium Low]

| Value| Description|
| ---| ---|
| `Critical`||
| `High`||
| `Medium`||
| `Low`||


## NotificationRequest


NotificationRequest is the Schema for the notificationrequests API


| Field| Type| Description|
| ---| ---| ---|
| `apiVersion`| _string_| `kubernaut.ai/v1alpha1`|
| `kind`| _string_| `NotificationRequest`|
| `metadata`| _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_| Refer to the Kubernetes API documentation for fields of `metadata`.|
| `spec`| _[NotificationRequestSpec](#notificationrequestspec)_||
| `status`| _[NotificationRequestStatus](#notificationrequeststatus)_||


### NotificationRequestSpec


NotificationRequestSpec defines the desired state of NotificationRequest

 Spec Immutability
ALL spec fields are immutable after CRD creation. Users cannot update
notification content once created. To change a notification, delete
and recreate the CRD.

Rationale: Notifications are immutable events, not mutable resources.
This prevents race conditions, simplifies controller logic, and provides
perfect audit trail.

Cancellation: Delete the NotificationRequest CRD to cancel delivery.

_Appears in:_
- [NotificationRequest](#notificationrequest)

| Field| Type| Description|
| ---| ---| ---|
| `remediationRequestRef`| _[ObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectreference-v1-core)_| Reference to parent RemediationRequest (if applicable)<br />Used for audit correlation and lineage tracking <br />Optional: NotificationRequest can be standalone (e.g., system-generated alerts)|
| `clusterID`| _string_| ClusterID identifies the source cluster for fleet-scoped remediations .<br />Propagated from RemediationRequest.Spec.ClusterID for audit correlation (SOC2 CC8.1).|
| `type`| _[NotificationType](#notificationtype)_| Type of notification (escalation, simple, status-update)|
| `priority`| _[NotificationPriority](#notificationpriority)_| Priority of notification (critical, high, medium, low)|
| `subject`| _string_| Subject line for notification|
| `body`| _string_| Notification body content|
| `severity`| _string_| Severity from the originating signal (used for routing)<br /> promoted from mutable label to immutable spec field|
| `phase`| _string_| Phase that triggered this notification (for phase-timeout notifications)<br /> promoted from mutable label to immutable spec field|
| `reviewSource`| _[ReviewSourceType](#reviewsourcetype)_| ReviewSource indicates what triggered manual review (for manual-review notifications)<br /> promoted from mutable label to immutable spec field|
| `context`| _[NotificationContext](#notificationcontext)_| Context provides typed, structured notification context replacing the<br />former unstructured Metadata map. Each sub-struct is optional (nil means<br />not applicable for this notification type).|
| `extensions`| _object (keys:string, values:string)_| Extensions holds arbitrary key-value pairs for routing and custom data<br />that don't fit the typed Context schema (e.g., test routing overrides,<br />vendor-specific tags). Routing rules can match on these keys.|
| `actionLinks`| _[ActionLink](#actionlink) array_| Action links to external services|
| `retryPolicy`| _[RetryPolicy](#retrypolicy)_| Retry policy for delivery|
| `retentionDays`| _integer_| Retention period in days after completion|


### NotificationRequestStatus


NotificationRequestStatus defines the observed state of NotificationRequest

_Appears in:_
- [NotificationRequest](#notificationrequest)

| Field| Type| Description|
| ---| ---| ---|
| `phase`| _[NotificationPhase](#notificationphase)_| Phase of notification lifecycle (Pending, Sending, Sent, PartiallySent, Failed)|
| `conditions`| _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#condition-v1-meta) array_| Conditions represent the latest available observations of the notification's state|
| `deliveryAttempts`| _[DeliveryAttempt](#deliveryattempt) array_| List of all delivery attempts across all channels|
| `totalAttempts`| _integer_| Total number of delivery attempts across all channels|
| `successfulDeliveries`| _integer_| Number of successful deliveries|
| `failedDeliveries`| _integer_| Number of failed deliveries|
| `queuedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| Time when notification was queued for processing|
| `processingStartedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| Time when processing started|
| `completionTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| Time when all deliveries completed (success or failure)|
| `observedGeneration`| _integer_| Observed generation from spec|
| `reason`| _[NotificationStatusReason](#notificationstatusreason)_| Reason for current phase|
| `message`| _string_| Human-readable message about current state|


### NotificationStatusReason

_Underlying type:_ _string_


_Appears in:_
- [NotificationRequestStatus](#notificationrequeststatus)


| Value| Description|
| ---| ---|
| `AllDeliveriesSucceeded`||
| `PartialDeliverySuccess`||
| `AllDeliveriesFailed`||
| `NoChannelsResolved`||
| `PartialFailureRetrying`||
| `MaxRetriesExhausted`||


### NotificationType

_Underlying type:_ _string_


_Appears in:_
- [NotificationRequestSpec](#notificationrequestspec)

_Validation:_
- Enum: [Escalation Simple StatusUpdate Approval ManualReview Completion Cancellation]

| Value| Description|
| ---| ---|
| `Escalation`||
| `Simple`||
| `StatusUpdate`||
| `Approval`| NotificationTypeApproval is used for approval request notifications <br />Added Dec 2025 per RO team request for explicit approval workflow support|
| `ManualReview`| NotificationTypeManualReview is used for manual intervention required notifications <br />Added Dec 2025 for ExhaustedRetries/PreviousExecutionFailed scenarios requiring operator action<br />Distinct from 'escalation' to enable spec-field-based routing rules |
| `Completion`| NotificationTypeCompletion is used for successful remediation completion notifications <br />Created when WorkflowExecution completes successfully and RR transitions to Completed phase<br />Enables operators to track successful autonomous remediations|
| `Cancellation`| NotificationTypeCancellation is used for durable cancellation lifecycle<br />notifications (issue #2588). It remains independently reconcilable while<br />child shutdown is verified and uses the normal notification retry policy.|


### ObjectRef


ObjectRef is a lightweight reference to another object in the same namespace

_Appears in:_
- [RemediationApprovalRequestSpec](#remediationapprovalrequestspec)

| Field| Type| Description|
| ---| ---| ---|
| `name`| _string_| Name of the referenced object|


### ObjectReference


ObjectReference contains enough information to let you locate the referenced object.

_Appears in:_
- [SignalProcessingSpec](#signalprocessingspec)

| Field| Type| Description|
| ---| ---| ---|
| `apiVersion`| _string_| API version of the referent|
| `kind`| _string_| Kind of the referent|
| `name`| _string_| Name of the referent|
| `namespace`| _string_| Namespace of the referent|
| `uid`| _string_| UID of the referent|


### OperatorAudit


OperatorAudit tracks SOC2 CC8.1 operator-mutation attribution and the
pre-remediation spec hash captured before workflow execution.

_Appears in:_
- [RemediationRequestStatus](#remediationrequeststatus)

| Field| Type| Description|
| ---| ---| ---|
| `lastModifiedBy`| _string_| LastModifiedBy tracks the last operator who modified this RR's status.<br />Populated by RemediationRequest mutating webhook.|
| `lastModifiedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| LastModifiedAt tracks when the last status modification occurred.<br />Populated by RemediationRequest mutating webhook.|
| `preRemediationSpecHash`| _string_| PreRemediationSpecHash is the canonical spec hash of the target resource captured<br />by the RO BEFORE launching the remediation workflow. This enables the EM to compare<br />pre vs post-remediation state without querying DataStorage audit events.<br />Set once by the RO during the transition to WorkflowExecution phase; immutable after.|


### PhaseProgress


PhaseProgress tracks per-phase start times ( per-phase timeout
detection) and the downstream CRD references accumulated as a remediation
progresses through SignalProcessing, AIAnalysis, WorkflowExecution, and
EffectivenessAssessment.

_Appears in:_
- [RemediationRequestStatus](#remediationrequeststatus)

| Field| Type| Description|
| ---| ---| ---|
| `processingStartTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| ProcessingStartTime is when SignalProcessing phase started.<br />Used for per-phase timeout detection (default: 5 minutes).|
| `analyzingStartTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| AnalyzingStartTime is when AIAnalysis phase started.<br />Used for per-phase timeout detection (default: 10 minutes).|
| `executingStartTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| ExecutingStartTime is when WorkflowExecution phase started.<br />Used for per-phase timeout detection (default: 30 minutes).|
| `verificationDeadline`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| VerificationDeadline is the deadline for the Verifying phase.<br />Computed by RO as EA.Status.ValidityDeadline + 30s buffer.<br />If exceeded, RR transitions to Completed with Outcome "VerificationTimedOut".|
| `signalProcessingRef`| _[ObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectreference-v1-core)_| SignalProcessingRef references the SignalProcessing CRD.|
| `remediationProcessingRef`| _[ObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectreference-v1-core)_| RemediationProcessingRef references the RemediationProcessing CRD.|
| `aiAnalysisRef`| _[ObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectreference-v1-core)_| AIAnalysisRef references the AIAnalysis CRD.|
| `workflowExecutionRef`| _[ObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectreference-v1-core)_| WorkflowExecutionRef references the WorkflowExecution CRD.|
| `effectivenessAssessmentRef`| _[ObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectreference-v1-core)_| EffectivenessAssessmentRef tracks the EffectivenessAssessment CRD created for this remediation.<br />Set by the RO after creating the EA CRD on terminal phase transitions.|
| `currentProcessingRef`| _[ObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectreference-v1-core)_| CurrentProcessingRef references the current SignalProcessing CRD|


### PolicyDecision

_Underlying type:_ _string_

PolicyDecision represents the Rego policy evaluation outcome.

_Appears in:_
- [PolicyEvaluation](#policyevaluation)

_Validation:_
- Enum: [Approved ManualReviewRequired Denied DegradedMode]

| Value| Description|
| ---| ---|
| `Approved`||
| `ManualReviewRequired`||
| `Denied`||
| `DegradedMode`||


### PolicyEvaluation


PolicyEvaluation contains Rego policy evaluation results

_Appears in:_
- [ApprovalContext](#approvalcontext)

| Field| Type| Description|
| ---| ---| ---|
| `policyName`| _string_| Policy name that was evaluated|
| `matchedRules`| _string array_| Rules that matched|
| `decision`| _[PolicyDecision](#policydecision)_| Decision from policy evaluation|
| `policyHash`| _string_| PolicyHash is the SHA256 hash of the Rego policy that produced this decision<br />Provides audit trail and policy version attribution for compliance requirements <br />Expected format: 64-character hexadecimal string (SHA256 hash); empty if no policy was loaded|


### PostRCAContext


PostRCAContext holds data computed by Kubernaut Agent after the RCA phase.
 DetectedLabels are computed at runtime by KA's LabelDetector
and returned in the KA response for storage in the AIAnalysis status.
This data is used by Rego policies for approval gating (e.g., stateful
workload detection) and is immutable once set.

_Appears in:_
- [AIAnalysisStatus](#aianalysisstatus)

| Field| Type| Description|
| ---| ---| ---|
| `detectedLabels`| _DetectedLabels_| DetectedLabels contains cluster characteristics computed by KA's<br />LabelDetector during get_namespaced_resource_context or get_cluster_resource_context tool invocations.|
| `setAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| SetAt records when the PostRCAContext was populated.<br />Used as the immutability guard: once SetAt is non-nil, the entire<br />PostRCAContext becomes immutable via CEL validation.|


### Priority

_Underlying type:_ _string_

Priority represents an operational priority level.


_Appears in:_
- [PriorityAssignment](#priorityassignment)

_Validation:_
- Enum: [P0 P1 P2 P3]

| Value| Description|
| ---| ---|
| `P0`||
| `P1`||
| `P2`||
| `P3`||


### PriorityAssignment


PriorityAssignment from .


_Appears in:_
- [SignalProcessingStatus](#signalprocessingstatus)

| Field| Type| Description|
| ---| ---| ---|
| `priority`| _[Priority](#priority)_||
| `source`| _string_| Source of assignment: rego-policy, severity-fallback, default|
| `policyName`| _string_| Which Rego rule matched (if applicable)|
| `assignedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| When assignment was performed|


### RCAResult


RCAResult bundles the investigation outcome produced by KA's root-cause
analysis and workflow selection (God-struct decomposition, #2189 follow-up:
AIAnalysisStatus previously carried these as 5 separate top-level fields).

_Appears in:_
- [AIAnalysisStatus](#aianalysisstatus)

| Field| Type| Description|
| ---| ---| ---|
| `rcaConfidence`| _float_| RCAConfidence is the RCA score, independently of workflow selection.|
| `rootCause`| _string_| Identified root cause|
| `rootCauseAnalysis`| _[RootCauseAnalysis](#rootcauseanalysis)_| Root cause analysis details|
| `selectedWorkflow`| _[SelectedWorkflow](#selectedworkflow)_| Selected workflow for execution (populated when phase=Completed)|
| `terminalOutcome`| _[TerminalOutcome](#terminaloutcome)_| TerminalOutcome is the server-owned typed investigation terminal state.<br />An absent SelectedWorkflow is not sufficient to establish no-match.|
| `workflowDiscoveryStatus`| _[WorkflowDiscoveryStatus](#workflowdiscoverystatus)_| WorkflowDiscoveryStatus records the phase-aware workflow discovery gate.|
| `historyStatus`| _[HistoryStatus](#historystatus)_| HistoryStatus distinguishes empty target history from an unavailable<br />history/evidence transport.|
| `selectionAssessment`| _[SelectionAssessment](#selectionassessment)_| SelectionAssessment is non-executable context for rejected proposals.<br />It cannot be used by RO/WFE to construct a WorkflowExecution .|
| `alternativeWorkflows`| _[AlternativeWorkflow](#alternativeworkflow) array_| ALTERNATIVE WORKFLOWS <br />Alternative workflows considered but not selected.<br />INFORMATIONAL ONLY - NOT for automatic execution.<br />Helps operators make informed approval decisions and provides audit trail.<br />Per KA team: Alternatives are for CONTEXT, not EXECUTION.|
| `actionability`| _string_| #388: LLM's assessment of whether the alert warrants action.<br />Empty when not yet assessed (pre-investigation or error paths).<br />"Actionable" when the LLM determines the alert warrants action (default for all processed alerts).<br />"NotActionable" when the LLM determines the alert is benign (e.g., orphaned PVCs).|


### RecommendedAction


RecommendedAction describes a remediation action with rationale

_Appears in:_
- [ApprovalContext](#approvalcontext)

| Field| Type| Description|
| ---| ---| ---|
| `workflowId`| _string_| WorkflowId is the catalog workflow identifier for this recommendation|
| `rationale`| _string_| Rationale explaining why this action is recommended|


### RecommendedWorkflowSummary


RecommendedWorkflowSummary contains a summary of the recommended workflow

_Appears in:_
- [RemediationApprovalRequestSpec](#remediationapprovalrequestspec)

| Field| Type| Description|
| ---| ---| ---|
| `workflowId`| _string_| Workflow identifier from catalog|
| `version`| _string_| Workflow version|
| `executionBundle`| _string_| Execution bundle OCI reference (digest-pinned)|
| `rationale`| _string_| Rationale for selecting this workflow|


## RemediationApprovalRequest


RemediationApprovalRequest is the Schema for the remediationapprovalrequests API.

 RemediationApprovalRequest CRD Architecture
- Follows Kubernetes CertificateSigningRequest pattern (immutable spec, mutable status)
- Owned by RemediationRequest 
- AIAnalysis controller uses field index on spec.aiAnalysisRef.name for efficient lookup
- Timeout expiration handled by dedicated controller

Lifecycle:
1. RO creates when AIAnalysis.status.approvalRequired=true
2. Operator approves/rejects via status.conditions update
3. Dedicated controller detects decision or timeout
4. AIAnalysis controller watches and transitions phase accordingly


| Field| Type| Description|
| ---| ---| ---|
| `apiVersion`| _string_| `kubernaut.ai/v1alpha1`|
| `kind`| _string_| `RemediationApprovalRequest`|
| `metadata`| _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_| Refer to the Kubernetes API documentation for fields of `metadata`.|
| `spec`| _[RemediationApprovalRequestSpec](#remediationapprovalrequestspec)_||
| `status`| _[RemediationApprovalRequestStatus](#remediationapprovalrequeststatus)_||


### RemediationApprovalRequestSpec


RemediationApprovalRequestSpec defines the desired state of RemediationApprovalRequest.

 Spec Immutability
ALL spec fields are immutable after CRD creation (follows CertificateSigningRequest pattern).
This provides a complete audit trail and prevents race conditions.

_Appears in:_
- [RemediationApprovalRequest](#remediationapprovalrequest)

| Field| Type| Description|
| ---| ---| ---|
| `rcaConfidence`| _float_| RCAConfidence is nil when the RCA score is unknown.|
| `remediationRequestRef`| _[ObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectreference-v1-core)_| Reference to parent RemediationRequest CRD (owner)<br />RemediationRequest owns this CRD via ownerReferences|
| `aiAnalysisRef`| _[ObjectRef](#objectref)_| Reference to the AIAnalysis that requires approval<br />Used by AIAnalysis controller for efficient field-indexed lookup|
| `clusterID`| _string_| ClusterID identifies the source cluster for fleet-scoped remediations .<br />Propagated from RemediationRequest.Spec.ClusterID for audit correlation (SOC2 CC8.1).|
| `confidence`| _float_| Confidence score from AI analysis (0.0-1.0)<br />Typically 0.6-0.79 triggers approval (below auto-approve threshold)|
| `confidenceLevel`| _string_| Confidence level derived from score|
| `reason`| _string_| Reason why approval is required|
| `recommendedWorkflow`| _[RecommendedWorkflowSummary](#recommendedworkflowsummary)_| Recommended workflow from AI analysis|
| `workflow`| _[WorkflowSnapshot](#workflowsnapshot)_| Workflow freezes the catalog-resolved execution details reviewed by the operator.|
| `parameters`| _[TypedParameterMap](#typedparametermap)_| Parameters freezes the original selected parameter values. An empty map is<br />distinct from missing data.|
| `parameterEvidence`| _string_| ParameterEvidence retains the submitted numeric lexemes.|
| `targetContext`| _[ApprovalTargetContext](#approvaltargetcontext)_| TargetContext freezes the target and cluster context for this review.|
| `investigationSummary`| _string_| Investigation summary from KA|
| `evidenceCollected`| _string array_| Evidence collected during investigation|
| `recommendedActions`| _[ApprovalRecommendedAction](#approvalrecommendedaction) array_| Recommended actions with rationale|
| `alternativesConsidered`| _[ApprovalAlternative](#approvalalternative) array_| Alternative approaches considered|
| `whyApprovalRequired`| _string_| Detailed explanation of why approval is required|
| `policyEvaluation`| _[ApprovalPolicyEvaluation](#approvalpolicyevaluation)_| Policy evaluation results if Rego policy triggered approval|
| `requiredBy`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| Deadline for approval decision (approval expires after this time)<br />Calculated by RO using hierarchy: per-request → policy → namespace → default (15m)|


### RemediationApprovalRequestStatus


RemediationApprovalRequestStatus defines the observed state of RemediationApprovalRequest.

_Appears in:_
- [RemediationApprovalRequest](#remediationapprovalrequest)

| Field| Type| Description|
| ---| ---| ---|
| `decision`| _[ApprovalDecision](#approvaldecision)_| Decision made by operator or system (timeout)<br />Empty string indicates pending decision|
| `decidedBy`| _string_| Who made the decision (username or "system" for timeout)|
| `decidedVia`| _string_| Who facilitated the decision (trusted intermediary SA identity).<br />Empty for direct decisions (kubectl, CLI). Set by webhook when a trusted<br />intermediary (AF SA) delegates approval on behalf of a human user.<br />Operational visibility field — DS audit trail is authoritative.|
| `decidedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| When the decision was made|
| `decisionMessage`| _string_| Optional message from the decision maker|
| `workflowOverride`| _[WorkflowOverride](#workflowoverride)_| Operator workflow/parameter override (#594, ).<br />Only valid when Decision is Approved. Webhook validates the referenced RW.|
| `conditions`| _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#condition-v1-meta) array_| Conditions represent the latest available observations<br />Standard condition types:<br />- "Approved" - Decision is Approved<br />- "Rejected" - Decision is Rejected<br />- "Expired" - Decision timed out|
| `createdAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| Time when the approval request was created|
| `timeRemaining`| _string_| Time remaining until expiration (human-readable, e.g., "5m30s")<br />Updated by controller periodically|
| `expired`| _boolean_| True if the approval request has expired|
| `observedGeneration`| _integer_| ObservedGeneration is the most recent generation observed|
| `reason`| _string_| Reason for current state (machine-readable)|
| `message`| _string_| Human-readable message about current state|


### RemediationPhase

_Underlying type:_ _string_

RemediationPhase represents the orchestration phase of a RemediationRequest.
These constants are exported for external consumers (e.g., Gateway) to enable
type-safe cross-service integration .

Capitalized phase values per Kubernetes API conventions.


_Appears in:_
- [CompletionStatus](#completionstatus)
- [RemediationRequestStatus](#remediationrequeststatus)

_Validation:_
- Enum: [Pending Processing Analyzing AwaitingApproval Executing Verifying Blocked Cancelling Completed Failed TimedOut Skipped Cancelled]

| Value| Description|
| ---| ---|
| `Pending`| PhasePending is the initial state when RemediationRequest is created.|
| `Processing`| PhaseProcessing indicates SignalProcessing is enriching the signal.|
| `Analyzing`| PhaseAnalyzing indicates AIAnalysis is determining remediation workflow.|
| `AwaitingApproval`| PhaseAwaitingApproval indicates human approval is required.|
| `Executing`| PhaseExecuting indicates WorkflowExecution is running remediation.|
| `Verifying`| PhaseVerifying indicates remediation succeeded and EffectivenessAssessment is running.<br />Non-terminal: Gateway deduplicates signals while EA assesses remediation effectiveness.<br />RO transitions to Completed when EA reaches a terminal state or VerificationDeadline expires.|
| `Blocked`| PhaseBlocked indicates remediation cannot proceed due to external blocking condition.<br />This is a NON-terminal phase (Gateway deduplicates, prevents RR flood).<br />V1.0: Unified blocking for 6 scenarios:<br />- ConsecutiveFailures: After cooldown → Failed <br />- ResourceBusy: When resource available → Proceeds to execute<br />- RecentlyRemediated: After cooldown → Proceeds to execute <br />- ExponentialBackoff: After backoff window → Retries execution <br />- DuplicateInProgress: When original completes → Inherits outcome<br />- UnmanagedResource: Retries until scope label added or RR times out|
| `Cancelling`| PhaseCancelling indicates that cancellation has been requested and child<br />controllers are cooperatively stopping their work. It is non-terminal:<br />the RemediationRequest cannot become Cancelled until required children<br />acknowledge a terminal outcome or no remaining work.|
| `Completed`| PhaseCompleted is the terminal success state.|
| `Failed`| PhaseFailed is the terminal failure state.|
| `TimedOut`| PhaseTimedOut is the terminal timeout state.|
| `Skipped`| PhaseSkipped is the terminal state when remediation was not needed.|
| `Cancelled`| PhaseCancelled is the terminal state when remediation was manually cancelled.<br />Gateway treats this as terminal (allows new RR creation for retry)|


## RemediationRequest


RemediationRequest is the Schema for the remediationrequests API.
 Printer columns for operational triage


| Field| Type| Description|
| ---| ---| ---|
| `apiVersion`| _string_| `kubernaut.ai/v1alpha1`|
| `kind`| _string_| `RemediationRequest`|
| `metadata`| _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_| Refer to the Kubernetes API documentation for fields of `metadata`.|
| `spec`| _[RemediationRequestSpec](#remediationrequestspec)_||
| `status`| _[RemediationRequestStatus](#remediationrequeststatus)_||


### RemediationRequestSpec


RemediationRequestSpec defines the desired state of RemediationRequest.

 Spec Immutability
RemediationRequest represents an immutable event (signal received, remediation required).
Once created (by Gateway or external source), spec cannot be modified to ensure:
- Audit trail integrity (remediation matches original signal)
- No signal metadata tampering during remediation lifecycle
- Consistent signal data across all child CRDs (SignalProcessing, AIAnalysis, WorkflowExecution)

Cancellation: Delete the RemediationRequest CRD (Kubernetes-native pattern).
Status updates: Controllers update .status fields (not affected by spec immutability).

Note: Individual field immutability (e.g., signalFingerprint) is redundant with full spec immutability,
but retained for explicit documentation of critical fields.

_Appears in:_
- [RemediationRequest](#remediationrequest)

| Field| Type| Description|
| ---| ---| ---|
| `signalFingerprint`| _string_| Core Signal Identification<br />Unique fingerprint for deduplication (SHA256 of alert/event key fields)<br />This field is immutable and used for querying all occurrences of the same problem|
| `signalName`| _string_| Human-readable signal name (e.g., "HighMemoryUsage", "CrashLoopBackOff")|
| `severity`| _string_| Signal Classification<br />Severity level (external value from signal provider)<br />Examples: "Sev1", "P0", "critical", "HIGH", "warning"<br />SignalProcessing will normalize via Rego policy|
| `signalType`| _string_| Signal type: "alert" (generic signal type; adapter-specific values are deprecated)<br />Used for signal-aware remediation strategies|
| `signalSource`| _string_| Adapter that ingested the signal (e.g., "prometheus-adapter", "k8s-event-adapter")|
| `targetType`| _string_| Target system type: "kubernetes", "aws", "azure", "gcp", "datadog"<br />Indicates which infrastructure system the signal targets|
| `targetResource`| _[ResourceIdentifier](#resourceidentifier)_| TargetResource identifies the Kubernetes resource that triggered this signal.<br />Populated by Gateway from NormalizedSignal.Resource - REQUIRED.<br />Used by SignalProcessing for context enrichment and RO for workflow routing.<br />For Kubernetes signals, this contains Kind, Name, Namespace of the affected resource.|
| `clusterID`| _string_| ClusterID is the unique identifier of the cluster where the signal originated.<br />Corresponds to the Backend CR name in the Envoy AI Gateway.<br />Used by RO and WE for multi-cluster routing of remediation workflows.<br />Empty string indicates the local (hub) cluster.|
| `firingTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| Temporal Data<br />When the signal first started firing (from upstream source)|
| `receivedTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| When Gateway received the signal|
| `signalLabels`| _object (keys:string, values:string)_| Signal labels and annotations extracted from provider-specific data<br />These are populated by Gateway Service after parsing providerData|
| `signalAnnotations`| _object (keys:string, values:string)_||
| `providerData`| _string_| Provider-specific fields in raw JSON format<br />Gateway adapter populates this based on signal source<br />Controllers parse this based on targetType/signalType<br />For Kubernetes (targetType="kubernetes"):<br /> \{"namespace": "...", "resource": \{"kind": "...", "name": "..."\}, "alertmanagerURL": "...", ...\}<br />For AWS (targetType="aws"):<br /> \{"region": "...", "accountId": "...", "instanceId": "...", "resourceType": "...", ...\}<br />For Datadog (targetType="datadog"):<br /> \{"monitorId": 123, "host": "...", "tags": [...], "metricQuery": "...", ...\}|
| `originalPayload`| _string_| Complete original webhook payload for debugging and audit<br /> stored as string to avoid base64 encoding in CEL validation|


### RemediationRequestStatus


RemediationRequestStatus defines the observed state of RemediationRequest.

_Appears in:_
- [RemediationRequest](#remediationrequest)

| Field| Type| Description|
| ---| ---| ---|
| `deduplication`| _[DeduplicationStatus](#deduplicationstatus)_| Deduplication tracks signal occurrence for this remediation.<br />OWNER: Gateway Service (exclusive write access)|
| `observedGeneration`| _integer_| ObservedGeneration is the most recent generation observed by the controller.<br />Used to prevent duplicate reconciliations and ensure idempotency.<br />Per Standard pattern for all Kubernetes controllers.|
| `overallPhase`| _[RemediationPhase](#remediationphase)_| Phase tracking for orchestration.<br />Uses typed RemediationPhase constants for type safety and cross-service integration.<br />Capitalized phase values per Kubernetes API conventions.|
| `message`| _string_| Human-readable message describing current status|
| `startTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| Timestamps|
| `completedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_||
| `phaseProgress`| _[PhaseProgress](#phaseprogress)_| PhaseProgress tracks per-phase start times and downstream CRD references<br />accumulated as the remediation progresses through SignalProcessing,<br />AIAnalysis, WorkflowExecution, and EffectivenessAssessment.<br />God-struct decomposition (issue #2206, following #2205's AIAnalysisStatus<br />precedent). Use GetPhaseProgress/EnsurePhaseProgress for nil-safe access.|
| `routingStatus`| _[RoutingStatus](#routingstatus)_| RoutingStatus tracks centralized routing decisions: skip/block reasons,<br />deduplication tracking, and consecutive-failure cooldown state.|
| `completionStatus`| _[CompletionStatus](#completionstatus)_| CompletionStatus tracks terminal-phase outcome details: failure/timeout<br />reason, manual-review flag, and notification tracking.|
| `operatorAudit`| _[OperatorAudit](#operatoraudit)_| OperatorAudit tracks SOC2 CC8.1 operator-mutation attribution and the<br />pre-remediation spec hash captured before workflow execution.|
| `cancellation`| _[CancellationStatus](#cancellationstatus)_| Cancellation records the idempotent cancellation request accepted by the<br />authorized cancellation API. RO owns the subsequent lifecycle transition<br />and child acknowledgement aggregation.|
| `workflowSelection`| _[WorkflowSelection](#workflowselection)_| WorkflowSelection tracks the AI-selected workflow, its execution reference,<br />the resolved remediation target, and kubectl display strings.|
| `retentionExpiryTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| RetentionExpiryTime indicates when this CRD should be cleaned up (24 hours after completion)|
| `conditions`| _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#condition-v1-meta) array_| Conditions represent observations of RemediationRequest state.<br />Standard condition types:<br />- "NotificationDelivered": True if notification sent successfully, False if cancelled/failed<br /> - Reason "DeliverySucceeded": Notification sent<br /> - Reason "UserCancelled": User deleted NotificationRequest before delivery<br /> - Reason "DeliveryFailed": NotificationRequest failed to deliver<br />Conditions follow Kubernetes API conventions (KEP-1623).|
| `timeoutConfig`| _[TimeoutConfig](#timeoutconfig)_| TimeoutConfig provides operational timeout overrides for this remediation.<br />OWNER: Remediation Orchestrator (sets defaults on first reconcile)<br />MUTABLE BY: Operators (can adjust mid-remediation via kubectl edit)|


### RemediationTarget


RemediationTarget identifies the Kubernetes resource identified by the LLM as the
actual target for remediation. This may differ from the signal's source resource
(e.g., the signal comes from a Pod, but the Deployment should be patched).

_Appears in:_
- [RootCauseAnalysis](#rootcauseanalysis)

| Field| Type| Description|
| ---| ---| ---|
| `kind`| _string_| Kind is the Kubernetes resource kind (e.g., "Deployment", "StatefulSet", "DaemonSet")|
| `name`| _string_| Name is the resource name|
| `namespace`| _string_| Namespace is the resource namespace. Empty for cluster-scoped resources (e.g., Node, PersistentVolume).|
| `apiVersion`| _string_| APIVersion disambiguates the resource's API group when the Kind exists in<br />multiple groups (e.g. Route in route.openshift.io vs serving.knative.dev).<br />Format: "group/version" (e.g. "route.openshift.io/v1"). .|


## RemediationWorkflow


RemediationWorkflow is the Schema for the remediationworkflows API.
 Kubernetes-native workflow schema definition.


| Field| Type| Description|
| ---| ---| ---|
| `apiVersion`| _string_| `kubernaut.ai/v1alpha1`|
| `kind`| _string_| `RemediationWorkflow`|
| `metadata`| _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_| Refer to the Kubernetes API documentation for fields of `metadata`.|
| `spec`| _[RemediationWorkflowSpec](#remediationworkflowspec)_||
| `status`| _[RemediationWorkflowStatus](#remediationworkflowstatus)_||


### RemediationWorkflowDependencies


RemediationWorkflowDependencies declares infrastructure resources

_Appears in:_
- [RemediationWorkflowSpec](#remediationworkflowspec)

| Field| Type| Description|
| ---| ---| ---|
| `secrets`| _[RemediationWorkflowResourceDependency](#remediationworkflowresourcedependency) array_||
| `configMaps`| _[RemediationWorkflowResourceDependency](#remediationworkflowresourcedependency) array_||


### RemediationWorkflowDescription


RemediationWorkflowDescription provides structured information about a workflow

_Appears in:_
- [RemediationWorkflowSpec](#remediationworkflowspec)

| Field| Type| Description|
| ---| ---| ---|
| `what`| _string_| What describes what this workflow concretely does|
| `whenToUse`| _string_| WhenToUse describes conditions under which this workflow is appropriate|
| `whenNotToUse`| _string_| WhenNotToUse describes specific exclusion conditions|
| `preconditions`| _string_| Preconditions describes conditions that must be verified through investigation|


### RemediationWorkflowExecution


RemediationWorkflowExecution contains execution engine configuration

_Appears in:_
- [RemediationWorkflowSpec](#remediationworkflowspec)

| Field| Type| Description|
| ---| ---| ---|
| `engine`| _string_| Engine is the execution engine type|
| `bundle`| _string_| Bundle is the execution bundle or container image reference|
| `bundleDigest`| _string_| BundleDigest is the digest of the execution bundle|
| `engineConfig`| _[JSON](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#json-v1-apiextensions-k8s-io)_| EngineConfig holds engine-specific configuration|
| `serviceAccountName`| _string_| ServiceAccountName is the pre-existing ServiceAccount for the execution<br />resource (Job, PipelineRun, or Ansible TokenRequest).<br /> Operators pre-create SAs with appropriate RBAC in the<br />execution namespace. If absent, K8s assigns the namespace's default SA<br />(Job/Tekton) or the Ansible executor uses the controller's in-cluster<br />credentials (#500 fallback).|
| `clusterId`| _string_| ClusterID declares the fleet cluster this workflow's execution resource<br />(Job/PipelineRun/Ansible run) runs on, decoupled from the cluster the<br />triggering signal originated from (, ). Empty<br />(default): execution runs on the same cluster as the signal, matching<br />today's behavior. When set, it takes precedence over<br />RemediationRequest.Spec.ClusterID for the resulting<br />WorkflowExecution.Spec.ClusterID -- e.g. a GitOps-hub cluster that pushes<br />a commit, or an aggregator cluster capable of reaching a resource-<br />constrained edge device that cannot run workflows itself. Must resolve<br />to a cluster already registered with the fleet MCP Gateway; an unknown<br />or unreachable value fails at WorkflowExecution dispatch time, the same<br />fail-closed behavior as an RR-supplied ClusterID typo today (no separate<br />admission-time cluster-registry validation, ).|
| `resources`| _[ResourceRequirements](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#resourcerequirements-v1-core)_| Resources declares CPU and memory requests/limits for the workflow<br />container when using the Job execution engine ( / ).|


### RemediationWorkflowLabels


RemediationWorkflowLabels contains mandatory matching/filtering criteria

_Appears in:_
- [RemediationWorkflowSpec](#remediationworkflowspec)

| Field| Type| Description|
| ---| ---| ---|
| `severity`| _string array_| Severity is the severity level(s)|
| `environment`| _string array_| Environment is the target environment(s)|
| `component`| _string array_| Component is the Kubernetes resource type(s)|
| `priority`| _string_| Priority is the business priority level|
| `cluster`| _string array_| Cluster restricts this workflow to signals whose SP-derived<br />ClusterClassification matches one of these values.<br />Empty/omitted is valid: in non-fleet deployments (no ClusterClassification<br />produced) this dimension is never evaluated. In fleet-enabled deployments,<br />once a concrete classification is supplied by KA, workflows with no<br />`cluster` entries are excluded unless they explicitly opt in with "*"<br />(see Matching Semantics -- this is a query-time exclusion,<br />not schema-level validation).<br />, .|


### RemediationWorkflowMaintainer


RemediationWorkflowMaintainer contains maintainer contact information

_Appears in:_
- [RemediationWorkflowSpec](#remediationworkflowspec)

| Field| Type| Description|
| ---| ---| ---|
| `name`| _string_||
| `email`| _string_| Email must contain exactly one "@" with a non-empty local part, domain,<br />and TLD, and no whitespace. Intentionally permissive (not full RFC 5322)<br />since this is a contact-hint field, not an auth credential. .|


### RemediationWorkflowParameter


RemediationWorkflowParameter defines a workflow input parameter

_Appears in:_
- [RemediationWorkflowSpec](#remediationworkflowspec)

| Field| Type| Description|
| ---| ---| ---|
| `name`| _string_||
| `type`| _string_||
| `required`| _boolean_||
| `description`| _string_||
| `enum`| _string array_||
| `pattern`| _string_||
| `minimum`| _float_||
| `maximum`| _float_||
| `default`| _[JSON](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#json-v1-apiextensions-k8s-io)_||
| `dependsOn`| _string array_||


### RemediationWorkflowResourceDependency


RemediationWorkflowResourceDependency identifies a Kubernetes resource by name

_Appears in:_
- [RemediationWorkflowDependencies](#remediationworkflowdependencies)

| Field| Type| Description|
| ---| ---| ---|
| `name`| _string_||


### RemediationWorkflowSpec


RemediationWorkflowSpec defines the desired state of RemediationWorkflow.
Declared as a Kubernetes resource; registered via kubectl apply .
Workflow name is derived from the CRD's metadata.name (not duplicated in spec).

_Appears in:_
- [RemediationWorkflow](#remediationworkflow)

| Field| Type| Description|
| ---| ---| ---|
| `version`| _string_| Version is the semantic version (e.g., "1.0.0").<br />Pattern enforces semver-core (MAJOR.MINOR.PATCH, numeric, no leading "v")<br />with optional "-<pre-release>" and "+<build>" suffixes per semver.org §9-10.<br /> (CRD schema format hardening).|
| `description`| _[RemediationWorkflowDescription](#remediationworkflowdescription)_| Description is a structured description for LLM and operator consumption|
| `actionType`| _string_| ActionType is the action type from the taxonomy (PascalCase).<br />Pattern requires an uppercase leading letter followed by alphanumerics<br />only (no underscores/hyphens/spaces), matching ActionType.spec.name's<br />own PascalCase contract so the two stay in lockstep. .|
| `labels`| _[RemediationWorkflowLabels](#remediationworkflowlabels)_| Labels contains mandatory matching/filtering criteria for discovery|
| `customLabels`| _object (keys:string, values:string)_| CustomLabels contains operator-defined key-value labels for additional filtering|
| `detectedLabels`| _[JSON](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#json-v1-apiextensions-k8s-io)_| DetectedLabels contains author-declared infrastructure requirements|
| `execution`| _[RemediationWorkflowExecution](#remediationworkflowexecution)_| Execution contains execution engine configuration|
| `dependencies`| _[RemediationWorkflowDependencies](#remediationworkflowdependencies)_| Dependencies declares infrastructure resources required by the workflow|
| `maintainers`| _[RemediationWorkflowMaintainer](#remediationworkflowmaintainer) array_| Maintainers is optional maintainer information|
| `parameters`| _[RemediationWorkflowParameter](#remediationworkflowparameter) array_| Parameters defines the workflow input parameters|
| `rollbackParameters`| _[RemediationWorkflowParameter](#remediationworkflowparameter) array_| RollbackParameters defines parameters needed for rollback|


### RemediationWorkflowStatus


RemediationWorkflowStatus defines the observed state of RemediationWorkflow

_Appears in:_
- [RemediationWorkflow](#remediationworkflow)

| Field| Type| Description|
| ---| ---| ---|
| `workflowId`| _string_| WorkflowID is the deterministic UUID derived from the workflow's content<br />hash (DeterministicUUID(ComputeContentHash(spec))). Computed locally by<br />AuthWebhook (#1661 Change 8a/8c) rather than assigned by Data Storage --<br />stable across the etcd-single-source-of-truth migration .|
| `contentHash`| _string_| ContentHash is the sha256 hex digest of the workflow's clean CRD content<br />(apiVersion/kind/metadata.name/spec), computed locally by AuthWebhook<br />(#1661 Change 8c). Lets DELETE/UPDATE flows and downstream consumers<br />verify content identity without any Data Storage round-trip.|
| `catalogStatus`| _[CatalogStatus](#catalogstatus)_| CatalogStatus reflects the workflow's lifecycle state. Always "Active"<br />once admitted -- there is no external catalog decision to defer to<br />(#1661 Change 8c, ).|
| `registeredBy`| _string_| RegisteredBy is the identity of the registrant|
| `registeredAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| RegisteredAt is the timestamp of initial registration|
| `previouslyExisted`| _boolean_| PreviouslyExisted indicates if this workflow was re-registered after deletion|
| `conditions`| _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#condition-v1-meta) array_| Conditions represent the latest available observations of the workflow's state.|


### ResourceIdentifier


ResourceIdentifier identifies the target resource for remediation.

_Appears in:_
- [SignalData](#signaldata)

| Field| Type| Description|
| ---| ---| ---|
| `apiVersion`| _string_| API version of the target resource (e.g. "v1" or "apps/v1").<br />The value is propagated from Gateway through RemediationRequest and must<br />be explicit for remote/federated reads so a Kind collision cannot select<br />the wrong API group.|
| `kind`| _string_| Resource kind (e.g., "Pod", "Deployment", "StatefulSet")|
| `name`| _string_| Resource name|
| `namespace`| _string_| Resource namespace. Empty for cluster-scoped resources (e.g., Node, PersistentVolume).|


### RetryPolicy


RetryPolicy defines retry behavior for notification delivery

_Appears in:_
- [NotificationRequestSpec](#notificationrequestspec)

| Field| Type| Description|
| ---| ---| ---|
| `maxAttempts`| _integer_| Maximum number of delivery attempts|
| `initialBackoffSeconds`| _integer_| Initial backoff duration in seconds|
| `backoffMultiplier`| _integer_| Backoff multiplier (exponential backoff)|
| `maxBackoffSeconds`| _integer_| Maximum backoff duration in seconds|


### ReviewContext


ReviewContext captures manual review details .

_Appears in:_
- [NotificationContext](#notificationcontext)

| Field| Type| Description|
| ---| ---| ---|
| `reason`| _string_| Reason is the high-level failure reason (e.g., "WorkflowResolutionFailed").|
| `subReason`| _string_| SubReason provides granular detail (e.g., "WorkflowNotFound").|
| `humanReviewReason`| _string_| HumanReviewReason from Kubernaut Agent when needs_human_review=true .|
| `rootCauseAnalysis`| _string_| RootCauseAnalysis from AIAnalysis if available.|
| `alignmentVerdict`| _string_| AlignmentVerdict is the shadow agent's overall verdict (aligned/suspicious).<br /> Present when shadow agent alignment check is enabled.|
| `circuitBreakerActivated`| _boolean_| CircuitBreakerActivated indicates whether the circuit breaker terminated the investigation early.|


### ReviewSourceType

_Underlying type:_ _string_


_Appears in:_
- [NotificationRequestSpec](#notificationrequestspec)

_Validation:_
- Enum: [AIAnalysis WorkflowExecution RoutingEngine]

| Value| Description|
| ---| ---|
| `AIAnalysis`||
| `WorkflowExecution`||
| `RoutingEngine`||


### ReviewStatus


ReviewStatus bundles human-review signaling set by Kubernaut Agent when
the AI cannot produce a reliable result, plus the shadow-agent alignment
verdict (, ; God-struct decomposition #2189 follow-up).

_Appears in:_
- [AIAnalysisStatus](#aianalysisstatus)

| Field| Type| Description|
| ---| ---| ---|
| `needsHumanReview`| _boolean_| True if human review required (KA decision: RCA incomplete/unreliable)<br /> Triggers NotificationRequest creation in RO<br />BR-496 v2: Set when root_owner missing (rca_incomplete) or validation/confidence issues.|
| `humanReviewReason`| _string_| Reason why human review needed (when NeedsHumanReview=true)<br /> Maps to KA's human_review_reason enum values<br /> alignment_check_failed added for shadow agent alignment verdicts<br />#2019/#2020: decision_expired added for a discovered-and-presented<br />workflow whose decision was not answered before the interactive<br />session's inactivity timeout (distinct from no_matching_workflows).|
| `alignmentVerdict`| _[AlignmentVerdictStatus](#alignmentverdictstatus)_| Shadow agent alignment verdict from KA (, #1076).<br />When CircuitBreakerActivated=true, the investigation was terminated early<br />and LLM results (RootCauseAnalysis, SelectedWorkflow) may be incomplete<br />or compromised. Users should treat shadow findings as the primary content.|


### RootCauseAnalysis


RootCauseAnalysis contains detailed RCA results

_Appears in:_
- [RCAResult](#rcaresult)

| Field| Type| Description|
| ---| ---| ---|
| `summary`| _string_| Brief summary of root cause|
| `severity`| _string_| Severity classified by SignalProcessing Rego policy ; KA's RCA must preserve this input value.<br /> Aligned with KA/workflow catalog (critical, high, warning, info, unknown)|
| `signalType`| _string_| Signal type determined by RCA (may differ from input)|
| `contributingFactors`| _string array_| Contributing factors|
| `remediationTarget`| _[RemediationTarget](#remediationtarget)_| RemediationTarget identifies the actual resource the LLM determined should be remediated.<br /> The LLM may identify a higher-level resource (e.g., Deployment) rather than<br />the Pod that generated the signal. The WFE creator should prefer this over the RR's<br />TargetResource when available to ensure the correct resource is patched.|


### RoutingStatus


RoutingStatus tracks centralized routing decisions made by the Remediation
Orchestrator: skip/block reasons, deduplication tracking, and
consecutive-failure backoff cooldown state.
/033/034/042, (Exponential Backoff).

_Appears in:_
- [RemediationRequestStatus](#remediationrequeststatus)

| Field| Type| Description|
| ---| ---| ---|
| `skipReason`| _[SkipReason](#skipreason)_| SkipReason indicates why this remediation was skipped.<br />Only set when OverallPhase = Skipped or Failed.|
| `skipMessage`| _string_| SkipMessage provides human-readable details about why remediation was skipped<br />Only set when OverallPhase = "Skipped" or "Failed"|
| `blockingWorkflowExecution`| _string_| BlockingWorkflowExecution references the WorkflowExecution causing the block<br />Set for block reasons: ResourceBusy, RecentlyRemediated, ExponentialBackoff<br />Nil for: ConsecutiveFailures, DuplicateInProgress|
| `duplicateOf`| _string_| DuplicateOf references the parent RemediationRequest that this is a duplicate of|
| `duplicateCount`| _integer_| DuplicateCount tracks the number of duplicate remediations that were skipped<br />because this RR's workflow was already executing (resource lock)|
| `duplicateRefs`| _string array_| DuplicateRefs lists the names of RemediationRequests that were skipped<br />because they targeted the same resource as this RR|
| `deduplicatedByWE`| _string_| DeduplicatedByWE stores the name of the original WorkflowExecution whose<br />outcome this RR is waiting to inherit .|
| `blockReason`| _[BlockReason](#blockreason)_| BlockReason indicates why this remediation is blocked (non-terminal)<br />Only set when OverallPhase = "Blocked"|
| `blockMessage`| _string_| BlockMessage provides human-readable details about why remediation is blocked<br />Only set when OverallPhase = "Blocked"|
| `blockedUntil`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| BlockedUntil indicates when blocking expires (time-based blocks)|
| `nextAllowedExecution`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| NextAllowedExecution indicates when this RR can be retried after exponential backoff.|
| `consecutiveFailureCount`| _integer_| ConsecutiveFailureCount tracks how many times this fingerprint has failed consecutively.|


### SelectedWorkflow


SelectedWorkflow contains the AI-selected workflow for execution
 Output format for RO to create WorkflowExecution
Field-by-field per on K8s v1.31.x, whole-object "self ==
oldSelf" can spuriously evaluate false when nullable execution metadata is
absent on both sides, rejecting identical idempotent resubmits and causing an
infinite reconcile loop. engineConfig is excluded from the comparison
entirely: x-kubernetes-preserve-unknown-fields makes it CEL-inaccessible
("undefined field 'engineConfig'" at compile time) -- a documented, narrow
trade-off (see EngineConfig's own doc comment for the precedent of pushing
that validation to the Go/RO layer).

_Appears in:_
- [RCAResult](#rcaresult)

| Field| Type| Description|
| ---| ---| ---|
| `workflowId`| _string_| WorkflowID is the catalog lookup key (DS-assigned UUID).|
| `workflowName`| _string_| WorkflowName is the human-readable workflow identifier, always equal<br />to RemediationWorkflow.metadata.name -- a Kubernetes-guaranteed<br />non-empty value on every object, making this Required safe on both<br />embedding CRDs. Surfaced for kubectl/operator readability so CRD<br />consumers aren't limited to the opaque WorkflowID UUID.<br />Catalog-authoritative: always sourced from DataStorage, never<br />LLM-suppliable ( Change 12).|
| `actionType`| _string_| ActionType is the taxonomy action type (e.g.,<br />ScaleReplicas, RestartPod), resolved from the DS catalog at selection<br />time. Required here because the upstream source of truth,<br />RemediationWorkflow.Spec.ActionType, is itself<br />so it is always non-empty once a workflow has been resolved from the<br />catalog. Audit-readability only -- WorkflowID remains the<br />functional/join key for SOC2 CC8.1 reconstruction regardless<br />(IT-AW-1111-001).|
| `version`| _string_| Version is the workflow's semantic version.|
| `executionBundle`| _string_| ExecutionBundle is the OCI execution bundle reference (digest-pinned),<br />resolved from the DS workflow catalog.|
| `executionBundleDigest`| _string_| ExecutionBundleDigest is retained for audit trail and reproducibility.|
| `executionEngine`| _string_| ExecutionEngine specifies the backend engine for workflow execution,<br />resolved from the DS workflow catalog at selection time. Deliberately<br />NOT Required: unlike WorkflowID/WorkflowName/ActionType/Version/<br />ExecutionBundle (whose upstream sources guarantee non-empty values),<br />AIAnalysis legitimately persists a SelectedWorkflow with this field<br />empty on its partial/degenerate paths (e.g. workflow-resolution<br />failure, low-confidence preservation -- see<br />preservePartialSelectedWorkflow/preserveLowConfidenceWorkflow in<br />pkg/aianalysis/handlers/response_processor.go) before<br />RemediationOrchestrator's validateSelectedWorkflow ever runs its own<br />Go-level fail-closed check. Tightening this to Required+no-omitempty<br />broke exactly that: an empty string is present-but-invalid against the<br />Enum, not merely "missing" (#1661 Change 12 CI regression, confirmed<br />against IT-AA-344-001 and three sibling suites -- 100go.co "validate<br />at the right layer": RO's runtime check, not CRD admission, is the<br />correct gate here).|
| `engineConfig`| _[JSON](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#json-v1-apiextensions-k8s-io)_| EngineConfig holds engine-specific configuration .<br />For ansible: \{"playbookPath": "...", "jobTemplateName": "...", "inventoryName": "..."\}.<br />For tekton/job: nil.|
| `serviceAccountName`| _string_| ServiceAccountName is the pre-existing ServiceAccount resolved from<br />the DS workflow catalog at selection time , used for pod<br />execution.|
| `executionClusterId`| _string_| ExecutionClusterID is the workflow-declared fleet cluster this<br />workflow's execution resource (Job/PipelineRun/Ansible run) runs on,<br />resolved from the DS workflow catalog at selection time (,<br />, ). Empty means unset: execution runs on the<br />same cluster as the triggering signal, the pre-existing default<br />behavior. When set, RemediationOrchestrator's WorkflowExecutionCreator<br />uses this value in preference to RemediationRequest.Spec.ClusterID for<br />WorkflowExecution.Spec.ClusterID -- e.g. a GitOps-hub cluster, or an<br />aggregator cluster reaching a resource-constrained edge device.|
| `dependencies`| _[WorkflowDependencies](#workflowdependencies)_| Dependencies declares the Secrets/ConfigMaps the workflow's schema<br />requires in the execution namespace .|
| `resources`| _[ResourceRequirements](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#resourcerequirements-v1-core)_| Resources declares the per-workflow Job container CPU/memory<br />requests/limits ( / ). Nil preserves BestEffort QoS.|
| `confidence`| _float_| Confidence score (0.0-1.0)|
| `parameters`| _[TypedParameterMap](#typedparametermap)_| Workflow parameters (UPPER_SNAKE_CASE keys).<br />Nil indicates missing data; an explicitly empty map is preserved.|
| `parameterEvidence`| _string_| ParameterEvidence preserves the original numeric JSON lexemes for audit.<br />It is not a schema copy and is immutable with the selected values.|
| `rationale`| _string_| Rationale explaining why this workflow was selected|
| `repeatJustification`| _[RepeatJustification](#repeatjustification)_| / reasoning is not execution configuration. Nil<br />confidence/flags mean unknown, not zero/false. These freeze with SelectedAt.|
| `workflowSelectionConfidence`| _float_||
| `repeatJustificationRequired`| _boolean_||
| `priorWorkflowMatch`| _boolean_||
| `repeatValidationOutcome`| _string_||
| `handoffDigest`| _string_| HandoffDigest is computed by KA, not supplied by the LLM.|
| `priorRemediationUIDs`| _string array_| PriorRemediationUIDs are trusted target-scoped links for audit/history<br />reconstruction only, never for live Console delivery or execution.|
| `selectedAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| SelectedAt records when this snapshot was first populated. Once<br />non-nil, the entire SelectedWorkflow becomes immutable via the<br />XValidation rule above — mirroring PostRCAContext's guard —<br />to prevent tampering with the execution snapshot RO/WFE will trust.|


### SelectionAssessment


SelectionAssessment is a bounded non-executable sibling of SelectedWorkflow.
 rejected/incomplete explanations remain visible without satisfying
the executable reasoning schema. No parameters, bundles or handoff body.

_Appears in:_
- [RCAResult](#rcaresult)

| Field| Type| Description|
| ---| ---| ---|
| `proposedWorkflowId`| _string_||
| `workflowName`| _string_||
| `workflowSelectionConfidence`| _float_||
| `repeatJustification`| _[RepeatJustificationAssessment](#repeatjustificationassessment)_||
| `repeatJustificationRequired`| _boolean_||
| `priorWorkflowMatch`| _boolean_||
| `repeatValidationOutcome`| _string_||
| `handoffDigest`| _string_||
| `priorRemediationUIDs`| _string array_||


### SessionJoinMode

_Underlying type:_ _string_

SessionJoinMode indicates how the session was initiated.

_Appears in:_
- [InvestigationSessionSpec](#investigationsessionspec)


| Value| Description|
| ---| ---|
| `start`||
| `takeover`||


### SessionPhase

_Underlying type:_ _string_

SessionPhase represents the lifecycle state of an InvestigationSession.

_Appears in:_
- [InvestigationSessionStatus](#investigationsessionstatus)


| Value| Description|
| ---| ---|
| `Active`||
| `Disconnected`||
| `Completed`||
| `Cancelled`||
| `Failed`||


### SessionUser


SessionUser captures the authenticated user's identity from JWT.
Named SessionUser (not UserIdentity) to avoid collision with internal/auth.UserIdentity.

_Appears in:_
- [InvestigationSessionSpec](#investigationsessionspec)

| Field| Type| Description|
| ---| ---| ---|
| `username`| _string_| Username from JWT sub claim.|
| `groups`| _string array_| Groups from JWT groups claim (RBAC-relevant only).|


### SignalClassification


SignalClassification bundles the severity, policy attribution, cluster
business classification, and signal-mode/name normalization determined
by the SignalProcessing controller's Classifying phase (God-struct
decomposition, SignalProcessingStatus previously carried
these as 6 separate top-level fields).

_Appears in:_
- [SignalProcessingStatus](#signalprocessingstatus)

| Field| Type| Description|
| ---| ---| ---|
| `severity`| _string_| Severity determination (, )<br />Normalized severity determined by Rego policy: "critical", "high", "warning", "info", or "unknown"<br />Aligned with KA/workflow catalog severity levels for consistency across platform<br />Enables downstream services (AIAnalysis, RemediationOrchestrator, Notification)<br />to interpret alert urgency without understanding external severity schemes.|
| `policyHash`| _string_| PolicyHash is the SHA256 hash of the Rego policy used for severity determination<br />Provides audit trail and policy version tracking for compliance requirements<br />Expected format: 64-character hexadecimal string (SHA256 hash)|
| `clusterClassification`| _string_| ClusterClassification is the optional cluster business classification<br />(e.g. "production", "staging-eu") derived by Rego from the signal's<br />fleet cluster-registration labels (KubernetesContext.Cluster.Labels).<br />, . Empty when fleet mode is disabled, the<br />cluster is unregistered, or no Rego `cluster` rule matched -- this is<br />a normal, non-error outcome (unlike Severity, which is mandatory).<br />Propagates to AIAnalysis.Spec.SignalContext.Cluster for DataStorage<br />workflow-discovery filtering.|
| `signalMode`| _string_| SignalMode indicates whether this is a reactive or proactive signal.<br /> Proactive Signal Mode Classification<br /> Proactive Signal Mode Classification and Prompt Strategy<br />Set during the Classifying phase alongside severity, environment, and priority.<br />All signals MUST be classified — "reactive" is the default for unmapped types.|
| `signalName`| _string_| SignalName is the normalized signal name after proactive-to-base mapping.<br /> Signal Name Normalization<br />For proactive signals (e.g., "PredictedOOMKill"), this is the base name (e.g., "OOMKilled").<br />For reactive signals, this matches Spec.Signal.Name unchanged.<br />This is the AUTHORITATIVE signal name for all downstream consumers (RO, AA, KA).|
| `sourceSignalName`| _string_| SourceSignalName preserves the pre-normalization signal name for audit trail.<br /> Audit trail preservation (SOC2 CC7.4)<br />Only populated for proactive signals (e.g., "PredictedOOMKill").<br />Empty for reactive signals.|


### SignalContextInput


SignalContextInput contains enriched signal context from SignalProcessing
 Structured types replace map[string]string anti-pattern

_Appears in:_
- [AnalysisRequest](#analysisrequest)

| Field| Type| Description|
| ---| ---| ---|
| `fingerprint`| _string_| Signal fingerprint for correlation|
| `severity`| _string_| Signal severity: critical, high, warning, info, unknown (normalized by SignalProcessing Rego - , )|
| `signalName`| _string_| Signal name (e.g., OOMKilled, CrashLoopBackOff)<br />Normalized by SignalProcessing: proactive names mapped to base names|
| `signalMode`| _string_| SignalMode indicates whether this is a reactive or proactive signal.<br /> Proactive Signal Mode Prompt Strategy<br />Copied from SignalProcessing status by RemediationOrchestrator.<br />Used by Kubernaut Agent to switch investigation prompt (RCA vs. predict & prevent).|
| `environment`| _string_| Environment classification<br />Examples: "production", "staging", "development", "qa-eu", "canary"|
| `businessPriority`| _string_| Business priority<br />Best practice examples: P0 (critical), P1 (high), P2 (normal), P3 (low)|
| `targetResource`| _[TargetResource](#targetresource)_| Target resource identification|
| `enrichmentResults`| _EnrichmentResults_| Complete enrichment results from SignalProcessing|
| `signalAnnotations`| _object (keys:string, values:string)_| SignalAnnotations from the original alert (e.g., description, summary from AlertManager).<br />Untrusted content — sanitized by KA prompt builder before reaching the LLM.|
| `cluster`| _string_| Cluster is the optional cluster business classification (e.g. "production",<br />"staging-eu") derived by SignalProcessing's Rego policy from fleet<br />cluster-registration labels (, #1511). Copied from<br />SignalProcessing.Status.ClusterClassification. Empty when fleet mode is<br />disabled, the cluster is unregistered, or no Rego `cluster` rule matched --<br />a normal, non-error outcome (unlike Severity, which is mandatory).<br />Propagates to Kubernaut Agent's discovery tool-call `cluster` parameter for<br />DataStorage workflow-discovery filtering.|


### SignalData


SignalData contains all signal information copied from RemediationRequest.
This makes SignalProcessing self-contained for processing.

_Appears in:_
- [SignalProcessingSpec](#signalprocessingspec)

| Field| Type| Description|
| ---| ---| ---|
| `fingerprint`| _string_| Unique fingerprint for deduplication (SHA256 of signal key fields)|
| `name`| _string_| Human-readable signal name (e.g., "HighMemoryUsage", "CrashLoopBackOff")|
| `severity`| _string_| Severity level (external/raw value from monitoring system)<br /> No enum restriction - allows external severity schemes (Sev1-4, P0-P4, etc.)<br />Normalized severity is stored in Status.Severity|
| `type`| _string_| Signal type: "alert" (generic signal type; adapter-specific values like "prometheus-alert" or "kubernetes-event" are deprecated)|
| `source`| _string_| Adapter that ingested the signal|
| `clusterID`| _string_| ClusterID identifies the cluster where the signal originated.<br />Empty string indicates the local hub cluster.<br />When non-empty, the enricher reads from the remote cluster via MCP Gateway.|
| `targetType`| _string_| Target system type.<br />V2.0 PLACEHOLDER: Currently only "kubernetes" is supported by the enricher.<br />Non-kubernetes values are accepted by validation but enrichment will run in degraded mode.|
| `targetResource`| _[ResourceIdentifier](#resourceidentifier)_| Target resource identification|
| `labels`| _object (keys:string, values:string)_| Signal labels extracted from provider-specific data|
| `annotations`| _object (keys:string, values:string)_| Signal annotations extracted from provider-specific data|
| `firingTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| When the signal first started firing|
| `receivedTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| When Gateway received the signal|
| `providerData`| _string_| Provider-specific fields in raw JSON format|


## SignalProcessing


SignalProcessing is the Schema for the signalprocessings API.
 

| Field| Type| Description|
| ---| ---| ---|
| `apiVersion`| _string_| `kubernaut.ai/v1alpha1`|
| `kind`| _string_| `SignalProcessing`|
| `metadata`| _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_| Refer to the Kubernetes API documentation for fields of `metadata`.|
| `spec`| _[SignalProcessingSpec](#signalprocessingspec)_||
| `status`| _[SignalProcessingStatus](#signalprocessingstatus)_||


### SignalProcessingPhase

_Underlying type:_ _string_

SignalProcessingPhase represents the current phase of SignalProcessing reconciliation.
 Phase State Machine
 Capitalized phase values per Kubernetes API conventions

_Appears in:_
- [SignalProcessingStatus](#signalprocessingstatus)

_Validation:_
- Enum: [Pending Enriching Classifying Categorizing Cancelling Completed Failed Cancelled]

| Value| Description|
| ---| ---|
| `Pending`| PhasePending is the initial state when SignalProcessing is created.|
| `Enriching`| PhaseEnriching is when K8s context enrichment is in progress.|
| `Classifying`| PhaseClassifying is when environment/priority classification is in progress.|
| `Categorizing`| PhaseCategorizing is when business categorization is in progress.|
| `Cancelling`| PhaseCancelling indicates parent cancellation is being acknowledged.|
| `Completed`| PhaseCompleted is the terminal success state.|
| `Failed`| PhaseFailed is the terminal error state.|
| `Cancelled`| PhaseCancelled is the terminal state after cancellation acknowledgement.|


### SignalProcessingSpec


SignalProcessingSpec defines the desired state of SignalProcessing.


 Spec Immutability
SignalProcessing represents an immutable event (signal enrichment).
Once created by RemediationOrchestrator, spec cannot be modified to ensure:
- Audit trail integrity (processed signal matches original signal)
- No signal data tampering during enrichment
- Consistent context passed to AIAnalysis

To reprocess a signal, delete and recreate the SignalProcessing CRD.

_Appears in:_
- [SignalProcessing](#signalprocessing)

| Field| Type| Description|
| ---| ---| ---|
| `remediationRequestRef`| _[ObjectReference](#objectreference)_| Reference to parent RemediationRequest|
| `signal`| _[SignalData](#signaldata)_| Signal data (copied from RemediationRequest for processing)|
| `enrichmentConfig`| _[EnrichmentConfig](#enrichmentconfig)_| Configuration for processing|
| `timesOutAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| TimesOutAt is the absolute deadline for the SignalProcessing phase,<br />propagated verbatim from RemediationRequest.Status.TimeoutConfig.Processing<br />by the RemediationOrchestrator creator at SignalProcessing creation time<br />. An absolute timestamp (rather than a relative<br />duration) avoids clock-skew ambiguity between RO and the<br />SignalProcessing controller. If nil, the SignalProcessing controller<br />performs no self-enforced wall-clock timeout and relies solely on<br />RemediationOrchestrator's outer backstop.|


### SignalProcessingStatus


SignalProcessingStatus defines the observed state of SignalProcessing.


_Appears in:_
- [SignalProcessing](#signalprocessing)

| Field| Type| Description|
| ---| ---| ---|
| `observedGeneration`| _integer_| ObservedGeneration is the most recent generation observed by the controller.<br />Used to prevent duplicate reconciliations and ensure idempotency.<br />Per Standard pattern for all Kubernetes controllers.|
| `phase`| _[SignalProcessingPhase](#signalprocessingphase)_| Phase: Pending, Enriching, Classifying, Categorizing, Completed, Failed|
| `startTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| Processing timestamps|
| `completionTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_||
| `kubernetesContext`| _KubernetesContext_| Enrichment results|
| `environmentClassification`| _[EnvironmentClassification](#environmentclassification)_| Categorization results|
| `priorityAssignment`| _[PriorityAssignment](#priorityassignment)_||
| `businessClassification`| _BusinessClassification_||
| `signalClassification`| _[SignalClassification](#signalclassification)_| SignalClassification bundles the severity/policy/cluster/mode/name<br />determinations produced by the Classifying phase's Rego evaluation.<br />Nil until the Classifying phase runs; callers MUST nil-check before<br />dereferencing directly, or use Get*/Ensure* below.|
| `conditions`| _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#condition-v1-meta) array_| Conditions for detailed status|
| `failureInfo`| _[FailureInfo](#failureinfo)_| FailureInfo bundles the error message and consecutive-failure retry<br />bookkeeping. Nil until the first failure occurs; callers MUST<br />nil-check before dereferencing directly, or use Get*/Ensure* below.|


### SkipReason

_Underlying type:_ _string_

SkipReason represents the reason why a RemediationRequest was skipped.

_Appears in:_
- [RoutingStatus](#routingstatus)

_Validation:_
- Enum: [RecentlyRemediated ResourceBusy ExhaustedRetries PreviousExecutionFailed]

| Value| Description|
| ---| ---|
| `RecentlyRemediated`||
| `ResourceBusy`||
| `ExhaustedRetries`||
| `PreviousExecutionFailed`||


### TargetContext


TargetContext captures target resource context.

_Appears in:_
- [NotificationContext](#notificationcontext)

| Field| Type| Description|
| ---| ---| ---|
| `targetResource`| _string_| TargetResource in "Kind/Name" format.|


### TargetResource


TargetResource identifies a Kubernetes resource by kind, name, and namespace.

_Appears in:_
- [EffectivenessAssessmentSpec](#effectivenessassessmentspec)

| Field| Type| Description|
| ---| ---| ---|
| `kind`| _string_| Kind is the Kubernetes resource kind (e.g., "Deployment", "StatefulSet").|
| `name`| _string_| Name is the resource name.|
| `namespace`| _string_| Namespace is the resource namespace.<br />Empty for cluster-scoped resources (e.g., Node, PersistentVolume).|
| `apiVersion`| _string_| APIVersion disambiguates the resource's API group when the Kind exists in<br />multiple groups (e.g. Route in route.openshift.io vs serving.knative.dev).<br />Format: "group/version" (e.g. "route.openshift.io/v1"). .|


### TimeoutConfig


TimeoutConfig provides fine-grained timeout configuration for remediations.
Supports both global workflow timeout and per-phase timeouts for granular control.


_Appears in:_
- [RemediationRequestStatus](#remediationrequeststatus)

| Field| Type| Description|
| ---| ---| ---|
| `global`| _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#duration-v1-meta)_| Global timeout for entire remediation workflow.<br />Overrides controller-level default (1 hour).|
| `processing`| _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#duration-v1-meta)_| Processing phase timeout (SignalProcessing enrichment).<br />Overrides controller-level default (5 minutes).|
| `analyzing`| _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#duration-v1-meta)_| Analyzing phase timeout (AIAnalysis investigation).<br />Overrides controller-level default (10 minutes).|
| `executing`| _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#duration-v1-meta)_| Executing phase timeout (WorkflowExecution remediation).<br />Overrides controller-level default (30 minutes).|


### ValidationAttempt


ValidationAttempt contains details of a single KA validation attempt
Per KA retries up to 3 times with LLM self-correction
Each attempt feeds validation errors back to the LLM for correction

_Appears in:_
- [InvestigationMetadata](#investigationmetadata)

| Field| Type| Description|
| ---| ---| ---|
| `attempt`| _integer_| Attempt number (1, 2, or 3)|
| `workflowId`| _string_| WorkflowID that the LLM tried in this attempt|
| `isValid`| _boolean_| Whether validation passed (always false for failed attempts in history)|
| `errors`| _string array_| Validation errors encountered|
| `timestamp`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| When this attempt occurred|


### VerificationContext


VerificationContext captures EA verification results for completion notifications .
Enables programmatic routing (e.g., inconclusive outcomes -> escalation channel).

_Appears in:_
- [NotificationContext](#notificationcontext)

| Field| Type| Description|
| ---| ---| ---|
| `assessed`| _boolean_| Assessed indicates whether verification was performed at all.|
| `outcome`| _string_| Outcome is the high-level result: "passed", "completed", "partial", "inconclusive", "unavailable".<br />"completed" indicates all components were assessed but some scores < 1.0 .|
| `reason`| _string_| Reason maps to EffectivenessAssessment.Status.AssessmentReason.|
| `summary`| _string_| Summary is the operator-facing human-readable message.|
| `degraded`| _boolean_| Degraded indicates that the EA was unable to reliably compare pre- and<br />post-remediation state because hash capture failed .<br />Routing rules can match on this to escalate degraded notifications.|
| `degradedReason`| _string_| DegradedReason describes why the EA is degraded (e.g., RBAC Forbidden for<br />the target CRD). Empty when Degraded is false.|


### WorkflowContext


WorkflowContext captures selected workflow details.

_Appears in:_
- [NotificationContext](#notificationcontext)

| Field| Type| Description|
| ---| ---| ---|
| `selectedWorkflow`| _string_| SelectedWorkflow is the ID of the workflow selected by AI.|
| `confidence`| _string_| Confidence is the AI confidence score (as string, e.g. "0.95").|
| `workflowId`| _string_| WorkflowID is the ID of the executed workflow.|
| `workflowName`| _string_| WorkflowName is the human-readable workflow name, sourced directly from<br />AIAnalysis.Status.SelectedWorkflow.WorkflowName (catalog-authoritative,<br />Required field -- never LLM-suppliable). Phase 1: lets<br />Notification render a friendly name without a live DataStorage lookup.|
| `actionType`| _string_| ActionType is the workflow's action type, sourced directly from<br />AIAnalysis.Status.SelectedWorkflow.ActionType. Phase 1.|
| `executionEngine`| _string_| ExecutionEngine is the engine used to execute the workflow.|


## WorkflowExecution


WorkflowExecution is the Schema for the workflowexecutions API


| Field| Type| Description|
| ---| ---| ---|
| `apiVersion`| _string_| `kubernaut.ai/v1alpha1`|
| `kind`| _string_| `WorkflowExecution`|
| `metadata`| _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectmeta-v1-meta)_| Refer to the Kubernetes API documentation for fields of `metadata`.|
| `spec`| _[WorkflowExecutionSpec](#workflowexecutionspec)_||
| `status`| _[WorkflowExecutionStatus](#workflowexecutionstatus)_||


### WorkflowExecutionSpec


WorkflowExecutionSpec defines the desired state of WorkflowExecution

 Spec Immutability
WorkflowExecution represents an immutable event (workflow execution attempt).
Once created by RemediationOrchestrator, spec cannot be modified to ensure:
- Audit trail integrity (executed spec matches approved spec)
- No parameter tampering after KA validation
- No target resource changes after routing decisions

To change execution parameters, delete and recreate the WorkflowExecution.

Field-by-field per on K8s v1.31.x, whole-object "self ==
oldSelf" can spuriously evaluate false when nullable workflow metadata is
absent on both sides. Unlike AIAnalysis's SelectedWorkflow rule, this one is
unconditional (no selectedAt-style guard), so the bug hit here on the very
first post-create Update call (finalizer registration), preventing the
WorkflowExecution from ever progressing past creation. engineConfig is
excluded from the comparison entirely: x-kubernetes-preserve-unknown-fields
makes it CEL-inaccessible ("undefined field 'engineConfig'" at compile time)
-- a documented, narrow trade-off, mirrored from the same exclusion in
AIAnalysis.SelectedWorkflow's rule above.

_Appears in:_
- [WorkflowExecution](#workflowexecution)

| Field| Type| Description|
| ---| ---| ---|
| `remediationRequestRef`| _[ObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectreference-v1-core)_| RemediationRequestRef references the parent RemediationRequest CRD|
| `workflowRef`| _[WorkflowRef](#workflowref)_| WorkflowRef contains the workflow catalog reference<br />Resolved from AIAnalysis.Status.SelectedWorkflow by RemediationOrchestrator|
| `targetResource`| _string_| TargetResource identifies the K8s resource being remediated, as the<br />canonical resource identity:<br /> namespaced: namespace/group/version/Kind/name<br /> cluster-scoped: group/version/Kind/name<br />The group and version are ordinary path parts of the identity, so a<br />resource registered in several API groups (e.g. Ingress in<br />networking.k8s.io and extensions) gets a distinct lock/busy/cooldown<br />identity per group without any annotation on the name. The core group<br />renders as "core"; an apiVersion that could not be established renders<br />"unresolved" in both the group and version slots.<br />The version slot follows the CRD rule ParseAPIVersion accepts (DNS1035<br />label), so a CRD served at a non-v<N> version such as<br />"example.com/stable" is a legal identity; the group slot follows the<br />DNS1123 subdomain rule, so hyphenated groups (cert-manager.io,<br />external-secrets.io) are legal too.<br />Example: "payment/apps/v1/Deployment/payment-api", "core/v1/Node/worker-node-1",<br /> "prod/example.com/stable/Gateway/edge",<br /> "prod/unresolved/unresolved/Pod/api"|
| `clusterID`| _string_| ClusterID identifies the target cluster for remote execution.<br />When empty, execution runs on the local (hub) cluster.<br />When set, execution resources (Jobs, PipelineRuns) are created on the<br />remote cluster via the MCP Gateway .<br />Resolved by the RO creator (, ): the selected<br />workflow's catalog-declared WorkflowRef.ExecutionClusterID takes<br />precedence when set (e.g. a GitOps-hub cluster, or an aggregator<br />cluster reaching a resource-constrained edge device); otherwise falls<br />back to RemediationRequest.Spec.ClusterID, the signal's origin<br />cluster (pre- default behavior).|
| `parameters`| _[TypedParameterMap](#typedparametermap)_| Parameters from LLM selection <br />Keys are UPPER_SNAKE_CASE for Tekton PipelineRun params|
| `parameterEvidence`| _string_| ParameterEvidence retains effective submitted numeric lexemes.|
| `confidence`| _float_| Confidence score from LLM (for audit trail)|
| `rationale`| _string_| Rationale from LLM (for audit trail)|
| `timesOutAt`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| TimesOutAt is the absolute deadline for workflow execution,<br />propagated verbatim from RemediationRequest.Status.TimeoutConfig.Executing<br />by the RemediationOrchestrator creator at WorkflowExecution creation<br />time . An absolute timestamp (rather than a relative<br />duration) avoids clock-skew ambiguity between RO and the<br />WorkflowExecution executor. If nil, the executor falls back to its<br />configured default execution duration.|


### WorkflowExecutionStatus


WorkflowExecutionStatus defines the observed state

_Appears in:_
- [WorkflowExecution](#workflowexecution)

| Field| Type| Description|
| ---| ---| ---|
| `observedGeneration`| _integer_| ObservedGeneration is the most recent generation observed by the controller.<br />Used to prevent duplicate reconciliations and ensure idempotency.<br />Per Standard pattern for all Kubernetes controllers.|
| `phase`| _string_| Phase tracks current execution stage<br />V1.0: Skipped phase removed - RO makes routing decisions before WFE creation|
| `cancellationRetryCount`| _integer_| CancellationRetryCount records persisted backend stop/verification<br />attempts so controller restarts preserve bounded cancellation progress.|
| `startTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| StartTime when execution started|
| `completionTime`| _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#time-v1-meta)_| CompletionTime when execution completed (success or failure)|
| `duration`| _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#duration-v1-meta)_| Duration of the execution|
| `executionRef`| _[LocalObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#localobjectreference-v1-core)_| ExecutionRef references the created execution resource (PipelineRun or Job)|
| `executionStatus`| _[ExecutionStatusSummary](#executionstatussummary)_| ExecutionStatus mirrors key execution resource status fields|
| `failureReason`| _string_| FailureReason explains why execution failed (if applicable)<br />Deprecated: Use FailureDetails for structured failure information.|
| `failureDetails`| _[FailureDetails](#failuredetails)_| FailureDetails contains structured failure information<br />Populated when Phase=Failed|
| `blockClearance`| _[BlockClearanceDetails](#blockclearancedetails)_| BlockClearance tracks the clearing of PreviousExecutionFailed blocks<br />When set, allows new executions despite previous execution failure<br />Preserves audit trail of WHO cleared the block and WHY|
| `ephemeralCredentialIDs`| _integer array_| EphemeralCredentialIDs stores AWX credential IDs created by the ansible<br />executor for cleanup after execution . Written via the status<br />subresource to avoid violating spec immutability .|
| `awxLaunchLabel`| _string_| AWXLaunchLabel is a unique, persisted AWX launch label. The Ansible<br />executor writes it before sending the launch request so cancellation can<br />discover and stop a job even when the launch response is lost.|
| `awxLaunchRecoveryRetryCount`| _integer_| AWXLaunchRecoveryRetryCount records bounded attempts to discover an AWX<br />job after an ambiguous launch response. The WFE remains Pending when the<br />budget is exhausted so cancellation cannot mistake a failed recovery for a<br />verified terminal backend.|
| `workflowName`| _string_| WorkflowName is the human-readable workflow name. Superseded (Issue<br />#1661 Change 12): the authoritative value now lives on<br />Spec.WorkflowRef.WorkflowName (immutable, set at creation time from<br />AIAnalysis.Status.SelectedWorkflow.WorkflowName) -- mirroring the<br />ActionType precedent from Change 11f. This Status field is never<br />populated by the controller and is kept only for audit-payload schema<br />back-compat; read Spec.WorkflowRef.WorkflowName instead. WorkflowID<br />remains the functional/join key for SOC2 CC8.1 reconstruction<br />regardless of whether either name field is populated<br />(IT-AW-1111-001).|
| `deduplicatedBy`| _string_| DeduplicatedBy stores the name of the original WorkflowExecution that owns<br />the conflicting execution resource. Set atomically inside AtomicStatusUpdate<br />when FailureDetails.Reason == Deduplicated (, M5 constraint).<br />Immutable after initial assignment.|
| `conditions`| _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#condition-v1-meta) array_| Conditions provide detailed status information|


### WorkflowOverride


WorkflowOverride allows operators to override the AI-recommended workflow
and/or parameters when approving a RemediationApprovalRequest .
The RO resolves the final spec from either this override or the AIA default.

_Appears in:_
- [RemediationApprovalRequestStatus](#remediationapprovalrequeststatus)

| Field| Type| Description|
| ---| ---| ---|
| `workflowName`| _string_| WorkflowName is a legacy field. Parameter-only approvals reject a non-empty value.|
| `parameters`| _[TypedParameterMap](#typedparametermap)_| Parameters contains partial changes to the original values. Omitted keys<br />are unchanged; nil and an explicitly empty map are both no-ops.|
| `parameterEvidence`| _string_| ParameterEvidence retains the submitted override numeric lexemes.|
| `rationale`| _string_| Rationale for the override decision (audit trail).|


### WorkflowRef


WorkflowRef contains the catalog-resolved workflow reference.


CRD-EMBEDDED EXECUTION SNAPSHOT ( Change 11c/12, )

WorkflowRef is now (Change 12) nothing but an inline embed of
sharedtypes.WorkflowSnapshot -- the same type embedded in
AIAnalysis.Status.SelectedWorkflow. All fields (WorkflowID, WorkflowName,
ActionType, Version, ExecutionBundle, ExecutionBundleDigest,
ExecutionEngine, EngineConfig, ServiceAccountName, Dependencies,
Resources) are copied verbatim from
AIAnalysis.Status.SelectedWorkflow (Change 11b) by RemediationOrchestrator
when building this WorkflowExecution. Parameter declarations are instead
obtained from the verified live RemediationWorkflow. Sharing one type (rather
than two independently hand-copied field lists) makes it structurally
impossible for the two to drift again -- see git history: ActionType was
originally left off this list once, and WorkflowName was never wired at
all until Change 12 closed that gap.

Correction: the claim that WorkflowExecutionSpec's 
"self == oldSelf" rule covers WorkflowRef "as a whole" with no per-field
rule needed was true structurally but incomplete operationally -- a
whole-object CEL comparison is exactly what caused 's infinite
reconcile loop (the K8s v1.31.x CEL nullable-field false-negative bug), so
's rule was rewritten to the same has-guarded field-by-field form
as AIAnalysis.SelectedWorkflow's rule above. WorkflowRef's own type
definition here is unchanged; only the enclosing spec's XValidation rule
changed.

_Appears in:_
- [WorkflowExecutionSpec](#workflowexecutionspec)

| Field| Type| Description|
| ---| ---| ---|
| `workflowId`| _string_| WorkflowID is the catalog lookup key (DS-assigned UUID).|
| `workflowName`| _string_| WorkflowName is the human-readable workflow identifier, always equal<br />to RemediationWorkflow.metadata.name -- a Kubernetes-guaranteed<br />non-empty value on every object, making this Required safe on both<br />embedding CRDs. Surfaced for kubectl/operator readability so CRD<br />consumers aren't limited to the opaque WorkflowID UUID.<br />Catalog-authoritative: always sourced from DataStorage, never<br />LLM-suppliable ( Change 12).|
| `actionType`| _string_| ActionType is the taxonomy action type (e.g.,<br />ScaleReplicas, RestartPod), resolved from the DS catalog at selection<br />time. Required here because the upstream source of truth,<br />RemediationWorkflow.Spec.ActionType, is itself<br />so it is always non-empty once a workflow has been resolved from the<br />catalog. Audit-readability only -- WorkflowID remains the<br />functional/join key for SOC2 CC8.1 reconstruction regardless<br />(IT-AW-1111-001).|
| `version`| _string_| Version is the workflow's semantic version.|
| `executionBundle`| _string_| ExecutionBundle is the OCI execution bundle reference (digest-pinned),<br />resolved from the DS workflow catalog.|
| `executionBundleDigest`| _string_| ExecutionBundleDigest is retained for audit trail and reproducibility.|
| `executionEngine`| _string_| ExecutionEngine specifies the backend engine for workflow execution,<br />resolved from the DS workflow catalog at selection time. Deliberately<br />NOT Required: unlike WorkflowID/WorkflowName/ActionType/Version/<br />ExecutionBundle (whose upstream sources guarantee non-empty values),<br />AIAnalysis legitimately persists a SelectedWorkflow with this field<br />empty on its partial/degenerate paths (e.g. workflow-resolution<br />failure, low-confidence preservation -- see<br />preservePartialSelectedWorkflow/preserveLowConfidenceWorkflow in<br />pkg/aianalysis/handlers/response_processor.go) before<br />RemediationOrchestrator's validateSelectedWorkflow ever runs its own<br />Go-level fail-closed check. Tightening this to Required+no-omitempty<br />broke exactly that: an empty string is present-but-invalid against the<br />Enum, not merely "missing" (#1661 Change 12 CI regression, confirmed<br />against IT-AA-344-001 and three sibling suites -- 100go.co "validate<br />at the right layer": RO's runtime check, not CRD admission, is the<br />correct gate here).|
| `engineConfig`| _[JSON](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#json-v1-apiextensions-k8s-io)_| EngineConfig holds engine-specific configuration .<br />For ansible: \{"playbookPath": "...", "jobTemplateName": "...", "inventoryName": "..."\}.<br />For tekton/job: nil.|
| `serviceAccountName`| _string_| ServiceAccountName is the pre-existing ServiceAccount resolved from<br />the DS workflow catalog at selection time , used for pod<br />execution.|
| `executionClusterId`| _string_| ExecutionClusterID is the workflow-declared fleet cluster this<br />workflow's execution resource (Job/PipelineRun/Ansible run) runs on,<br />resolved from the DS workflow catalog at selection time (,<br />, ). Empty means unset: execution runs on the<br />same cluster as the triggering signal, the pre-existing default<br />behavior. When set, RemediationOrchestrator's WorkflowExecutionCreator<br />uses this value in preference to RemediationRequest.Spec.ClusterID for<br />WorkflowExecution.Spec.ClusterID -- e.g. a GitOps-hub cluster, or an<br />aggregator cluster reaching a resource-constrained edge device.|
| `dependencies`| _[WorkflowDependencies](#workflowdependencies)_| Dependencies declares the Secrets/ConfigMaps the workflow's schema<br />requires in the execution namespace .|
| `resources`| _[ResourceRequirements](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#resourcerequirements-v1-core)_| Resources declares the per-workflow Job container CPU/memory<br />requests/limits ( / ). Nil preserves BestEffort QoS.|


### WorkflowReference


WorkflowReference captures workflow catalog information for audit trail.
Used in RemediationRequestStatus.SelectedWorkflowRef .

_Appears in:_
- [WorkflowSelection](#workflowselection)

| Field| Type| Description|
| ---| ---| ---|
| `workflowId`| _string_| WorkflowID is the catalog lookup key|
| `version`| _string_| Version of the workflow|
| `executionBundle`| _string_| ExecutionBundle resolved from workflow catalog<br />OCI bundle reference for Tekton PipelineRun|
| `executionBundleDigest`| _string_| ExecutionBundleDigest for audit trail and reproducibility|


### WorkflowSelection


WorkflowSelection tracks the AI-selected workflow, its execution reference,
the resolved remediation target, and the kubectl-printer display strings
derived from them.
, (RemediationTarget), (display columns).

_Appears in:_
- [RemediationRequestStatus](#remediationrequeststatus)

| Field| Type| Description|
| ---| ---| ---|
| `selectedWorkflowRef`| _[WorkflowReference](#workflowreference)_| SelectedWorkflowRef captures the workflow selected by AI for this remediation.<br />Populated from workflowexecution.selection.completed audit event.|
| `executionRef`| _[ObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v/#objectreference-v1-core)_| ExecutionRef references the WorkflowExecution CRD for this remediation.<br />Populated from workflowexecution.execution.started audit event.|
| `remediationTarget`| _[ResourceIdentifier](#resourceidentifier)_| RemediationTarget identifies the Kubernetes resource the LLM determined should be<br />remediated. Populated from AIAnalysis.Status.RootCauseAnalysis.RemediationTarget.<br />May differ from Spec.TargetResource (e.g., Deployment vs Pod).|
| `targetDisplay`| _string_| TargetDisplay is the Kubernetes-idiomatic Kind/Name of the RCA target<br />(e.g., "Deployment/web-frontend"). Populated when RemediationTarget is set.|
| `confidence`| _string_| Confidence is the AI analysis confidence score as a display string<br />(e.g., "0.97"). Populated from AIAnalysis.SelectedWorkflow.Confidence.|
| `workflowDisplayName`| _string_| WorkflowDisplayName is the human-readable workflow identifier<br />(e.g., "GitRevertCommit/git-revert-v2"). Populated from AIAnalysis.SelectedWorkflow.|
| `signalTargetDisplay`| _string_| SignalTargetDisplay is the Kubernetes-idiomatic Kind/Name of the signal target<br />(e.g., "Pod/web-frontend-cdbdbc4f8-6kn6j"). Populated from Spec.TargetResource.|


