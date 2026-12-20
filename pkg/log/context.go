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

import (
	"context"

	"github.com/go-logr/logr"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

type contextField string

// WithCorrelationID attaches the RR name or a specific audit event's ID.
func WithCorrelationID(ctx context.Context, id string) context.Context {
	return withID(ctx, KeyCorrelationID, id)
}

// WithRequestID attaches a service's per-request identifier at ingress.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	return withID(ctx, KeyRequestID, requestID)
}

// The first non-empty ID of each kind owns the field on this context branch.
// logr cannot inspect fields added directly with WithValues.
func withID(ctx context.Context, key, id string) context.Context {
	if id == "" || ctx.Value(contextField(key)) != nil {
		return ctx
	}
	logger := ctrllog.FromContext(ctx, key, id)
	return ctrllog.IntoContext(context.WithValue(ctx, contextField(key), id), logger)
}

// FromContextOr keeps the injected component logger for callers outside a reconcile.
func FromContextOr(ctx context.Context, fallback logr.Logger) logr.Logger {
	logger, err := logr.FromContext(ctx)
	if err != nil {
		return fallback
	}
	return logger
}
