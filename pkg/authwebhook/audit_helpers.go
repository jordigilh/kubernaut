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

package authwebhook

import (
	"context"
	"fmt"
	"time"

	"github.com/jordigilh/kubernaut/pkg/audit"
	api "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// Config hot-reload audit-trail parity event types (GAP-11, Issue #2285):
// mirrors gateway.config.{reloaded,rejected}'s component-based shape.
const (
	EventTypeConfigReloaded = "authwebhook.config.reloaded"
	EventTypeConfigRejected = "authwebhook.config.rejected"
	EventCategorySecurity   = "security"
	ActorIDAuthWebhook      = "authwebhook"
)

// WebhookAuditOpts holds the parameters for constructing a webhook audit event envelope.
// The envelope fields are identical across all AW handlers; only the payload differs.
type WebhookAuditOpts struct {
	EventType    string
	Category     string
	Action       string
	Outcome      api.AuditEventRequestEventOutcome
	ResourceKind string
	ResourceID   string
	LoggerName   string
	ClusterID    string
}

// buildAuditEnvelope creates a fully populated audit event envelope from an admission
// request and options. The caller sets EventData on the returned event before storing.
func buildAuditEnvelope(req admission.Request, opts WebhookAuditOpts) *api.AuditEventRequest {
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, opts.EventType)
	audit.SetEventCategory(event, opts.Category)
	audit.SetEventAction(event, opts.Action)
	audit.SetEventOutcome(event, opts.Outcome)
	audit.SetActor(event, "user", req.UserInfo.Username)
	audit.SetResource(event, opts.ResourceKind, opts.ResourceID)
	audit.SetCorrelationID(event, string(req.UID))
	audit.SetNamespace(event, req.Namespace)
	audit.SetClusterID(event, opts.ClusterID)
	return event
}

// auditWebhookResponseMargin is reserved at the front of the admission
// webhook deadline for handler work that precedes the audit emit plus
// writing the admission response (CodeRabbit #2851, comment 4922874532).
const auditWebhookResponseMargin = 2 * time.Second

// admissionRequestBudget establishes the SHARED admission budget at HANDLER
// ENTRY (CodeRabbit #2851, comment 4924711594): one deadline spans the
// lookup, the audit emit (including a buffer-full admission wait), and the
// response — no stage restarts the clock, so a slow lookup consumes the
// audit wait's budget rather than extending past the apiserver deadline.
//
//	budget = audit.AdmissionWebhookDeadline - auditWebhookResponseMargin
//
// Every admission Handle() wraps its request context with this ONCE and
// passes it through; storeAuditBestEffort/storeAuditBudgeted inherit the
// remaining time (see admissionAuditCtx). Background emitters
// (config-reload-watcher, startup-reconciler) pass context.Background()
// without a deadline and get the same full budget applied at the audit
// seam — bounded, just not shared with any lookup.
func admissionRequestBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, audit.AdmissionWebhookDeadline-auditWebhookResponseMargin)
}

// admissionAuditCtx bounds the audit-store portion of an admission request
// by the SHARED budget established at handler entry (admissionRequestBudget):
//
//   - a parent context whose remaining time is SHORTER than the budget
//     (every admission Handle()) inherits its REMAINING time — the audit
//     wait cannot restart the clock after a slow lookup (CodeRabbit #2851,
//     comment 4924711594);
//   - a parent without a deadline (background emitters) gets the full
//     budget applied here;
//   - a parent whose deadline is LATER than the budget (e.g. the
//     notification-request validator's standalone path carrying an
//     unrelated 30s deadline) is still CAPPED at the budget — the audit
//     wait can never outlive the response margin even when no
//     entry-level budget was established (CodeRabbit #2851, 4929851122).
//
// BufferedAuditStore's bounded blocking admission honors this context, so a
// buffer-full wait can never consume the margin the handler needs to
// respond; the apiserver's own request-context cancellation remains the
// hard backstop.
func admissionAuditCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := audit.AdmissionWebhookDeadline - auditWebhookResponseMargin
	if parentDeadline, ok := ctx.Deadline(); ok {
		if time.Until(parentDeadline) <= budget {
			// The handler already established the shared entry-level budget
			// (or any earlier parent deadline) — inherit its remaining time
			// instead of creating a fresh one.
			return context.WithCancel(ctx)
		}
		// An unrelated LATER parent deadline: cap the audit wait at the
		// budget; the earlier deadline (the cap) wins either way.
		return context.WithTimeout(ctx, budget)
	}
	return admissionRequestBudget(ctx)
}

// storeAuditBestEffort persists an audit event, logging any error without propagating.
func storeAuditBestEffort(ctx context.Context, store audit.AuditStore, event *api.AuditEventRequest, loggerName, eventType string) {
	budgetedCtx, cancel := admissionAuditCtx(ctx)
	defer cancel()
	if err := store.StoreAudit(budgetedCtx, event); err != nil {
		logger := log.FromContext(ctx).WithName(loggerName)
		logger.Error(err, "Audit event storage failed (non-blocking)", "eventType", eventType)
	}
}

// storeAuditBudgeted persists an audit event under the admission audit
// budget (see admissionAuditCtx), PROPAGATING the error — for admission-path
// sites whose contract reacts to audit failure (e.g. notificationrequest
// denial). CodeRabbit #2851 (4922874532).
func storeAuditBudgeted(ctx context.Context, store audit.AuditStore, event *api.AuditEventRequest) error {
	auditCtx, cancel := admissionAuditCtx(ctx)
	defer cancel()
	return store.StoreAudit(auditCtx, event)
}

// RecordConfigReloaded records a hot-reloadable component's reload outcome
// (GAP-11, Issue #2285: CA hot-reload audit-trail parity). component
// identifies which hot-reloadable component fired (e.g. "ca_cert" for the
// TLS_CA_FILE watcher); reloadErr is nil on success (emits
// authwebhook.config.reloaded) or non-nil on rejection, in which case the
// previous configuration is kept in place (emits authwebhook.config.rejected).
//
// Mirrors Gateway's EmitConfigReloadAudit shape (pkg/gateway/audit_emission.go),
// the shipped reference implementation for this exact event pair. Unlike the
// admission-webhook audit envelope above, this event is not tied to an
// admission.Request (process-level config change, not a user action), so it
// is built directly rather than via buildAuditEnvelope.
func RecordConfigReloaded(ctx context.Context, store audit.AuditStore, component string, reloadErr error) {
	if store == nil {
		return
	}

	event := audit.NewAuditEventRequest()
	audit.SetEventCategory(event, EventCategorySecurity)
	audit.SetActor(event, "service", ActorIDAuthWebhook)
	audit.SetResource(event, "Config", component)
	audit.SetCorrelationID(event, fmt.Sprintf("config-reload-%s-%d", component, time.Now().UnixNano()))

	if reloadErr != nil {
		audit.SetEventType(event, EventTypeConfigRejected)
		audit.SetEventAction(event, "rejected")
		audit.SetEventOutcome(event, audit.OutcomeFailure)
		event.EventData = api.NewAuthwebhookConfigRejectedPayloadAuditEventRequestEventData(api.AuthwebhookConfigRejectedPayload{
			EventType:       api.AuthwebhookConfigRejectedPayloadEventTypeAuthwebhookConfigRejected,
			Component:       component,
			RejectionReason: reloadErr.Error(),
		})
	} else {
		audit.SetEventType(event, EventTypeConfigReloaded)
		audit.SetEventAction(event, "reloaded")
		audit.SetEventOutcome(event, audit.OutcomeSuccess)
		event.EventData = api.NewAuthwebhookConfigReloadedPayloadAuditEventRequestEventData(api.AuthwebhookConfigReloadedPayload{
			EventType: api.AuthwebhookConfigReloadedPayloadEventTypeAuthwebhookConfigReloaded,
			Component: component,
		})
	}

	storeAuditBestEffort(ctx, store, event, "config-reload-watcher", event.EventType)
}
