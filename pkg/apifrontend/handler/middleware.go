package handler

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
)

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) { //nolint:revive // implements http.ResponseWriter
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

// Flush implements http.Flusher, required for MCP SSE streaming through
// the metrics middleware wrapper.
func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap returns the underlying ResponseWriter so that
// http.NewResponseController can traverse the middleware chain to reach
// connection-level methods like SetWriteDeadline. Without this, SSE
// streams cannot clear the server's WriteTimeout and are silently killed.
func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

// normalizePath maps request paths to a fixed set of known route labels,
// preventing unbounded Prometheus cardinality from arbitrary request paths.
func normalizePath(p string) string {
	switch {
	case p == "/healthz", p == "/readyz", p == "/metrics":
		return p
	case p == "/" || strings.HasPrefix(p, "/a2a/"):
		return "/a2a/invoke"
	case p == "/mcp":
		return "/mcp"
	case p == "/.well-known/agent-card.json":
		return "/.well-known/agent-card.json"
	case p == backendContractPath:
		return backendContractPath
	case p == consoleAuditLifecyclePath, p == consolePolicyScopePath, p == consolePolicyContextPath,
		p == consoleInventoryListPath, p == consoleClusterListPath,
		p == consoleWorkflowListPath:
		// Fixed console read routes (#2584, #2749, #2750, #2751, #2772):
		// real path labels for CC7.2 monitoring with bounded cardinality.
		// Parameterized exact-read routes collapse to their template; every
		// other path under the prefix (unregistered, arbitrary junk) stays
		// "unknown" so an unauthenticated client cannot mint label values.
		return p
	case strings.HasPrefix(p, consoleInventoryListPath+"/"):
		return consoleInventoryListPath + "/{resourceID}"
	case strings.HasPrefix(p, consoleClusterListPath+"/"):
		return consoleClusterListPath + "/{clusterID}"
	case strings.HasPrefix(p, consoleSessionTranscriptBasePath+"/") && strings.HasSuffix(p, "/events"):
		// #2903: the parameterized session-transcript read collapses to its
		// template; every other path under the prefix falls through to the
		// "unknown" default so an unauthenticated client cannot mint labels.
		return consoleSessionTranscriptPathPattern
	case strings.HasPrefix(p, consoleWorkflowListPath+"/"):
		return consoleWorkflowDetailPattern
	default:
		return "unknown"
	}
}

// backendIncarnationMiddleware adds the process identity to authenticated lifecycle responses.
func backendIncarnationMiddleware(incarnation string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(backendIncarnationHeader, incarnation)
		next.ServeHTTP(w, r)
	})
}

func metricsMiddleware(reg *metrics.Registry, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rec, r)

		duration := time.Since(start).Seconds()
		status := strconv.Itoa(rec.status)
		path := normalizePath(r.URL.Path)

		reg.HTTPRequestsTotal.WithLabelValues(r.Method, path, status).Inc()
		reg.HTTPRequestDuration.WithLabelValues(r.Method, path, status).Observe(duration)
	})
}

// securityHeadersMiddleware adds defense-in-depth HTTP security headers.
// TLS termination is expected at ingress/mesh; these headers provide additional
// protection in case responses reach browsers or non-standard clients.
func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		next.ServeHTTP(w, r)
	})
}
