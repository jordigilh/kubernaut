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

// Package log provides a unified logging interface for all Kubernaut services.
//
// Authority: DD-005 v2.0 (Observability Standards - Unified Logging Interface)
//
// This package provides:
// - logr.Logger as the unified interface across all services
// - zap as the high-performance backend via zapr adapter
// - Consistent configuration for production and development
// - Helper functions for common logging patterns
//
// Usage:
//
// Stateless HTTP Services (Gateway, Data Storage, Context API):
//
//	logger := log.NewLogger(log.Options{
//	    Development: false,
//	    Level:       0, // INFO
//	})
//	defer log.Sync(logger)
//
//	// Pass to components
//	server := NewServer(cfg, logger.WithName("server"))
//	handler := NewHandler(logger.WithName("handler"))
//
// CRD Controllers:
//
//	// Use native logr from controller-runtime
//	logger := ctrl.Log.WithName("notification-controller")
//
//	// Pass to shared libraries (compatible interface)
//	auditStore := audit.NewBufferedStore(client, config, "notification", logger.WithName("audit"))
//
// Shared Libraries (pkg/*):
//
//	// Accept logr.Logger - works with both stateless services and CRD controllers
//	func NewComponent(logger logr.Logger) *Component {
//	    return &Component{logger: logger.WithName("component")}
//	}
package log

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Options configures the logger behavior.
//
// DD-005: Standard configuration options for all services
type Options struct {
	// Development enables development mode with human-readable output.
	// Default: false (production mode with JSON output)
	Development bool

	// Level sets the minimum logging level.
	// DD-005 verbosity levels:
	// - 0 = INFO (default, always shown)
	// - 1 = DEBUG (shown when verbosity >= 1)
	// - 2 = TRACE (shown when verbosity >= 2)
	//
	// In production, use 0. In development, use 1 or 2.
	Level int

	// ServiceName is written as the `service` field of every log entry
	// (DD-METRICS-002). Pass the binary's canonical constant, e.g.
	// ServiceGateway; see CanonicalServiceNames.
	ServiceName string

	// DisableCaller disables caller information in log entries.
	// Default: false (caller info enabled)
	DisableCaller bool

	// DisableStacktrace disables stack traces for error-level logs.
	// Default: false (stack traces enabled for errors)
	DisableStacktrace bool

	// Output, when set, receives the encoded log lines instead of stderr.
	// Production code leaves it nil (stderr, as before); tests set it to
	// capture what the production encoder writes (Issue #2820). Honoured by
	// NewLogger and NewLoggerWithAtomicLevel; NewSecurityEventLogger always
	// writes to stderr and ignores it.
	Output io.Writer
}

// DefaultOptions returns production-ready default options.
//
// DD-005: Production defaults
// - JSON output format
// - INFO level (V=0)
// - Caller info enabled
// - Stack traces enabled for errors
func DefaultOptions() Options {
	return Options{
		Development:       false,
		Level:             0,
		DisableCaller:     false,
		DisableStacktrace: false,
	}
}

// DevelopmentOptions returns development-friendly options.
//
// DD-005: Development defaults
// - Human-readable console output
// - DEBUG level (V=1)
// - Caller info enabled
// - Stack traces enabled for errors
func DevelopmentOptions() Options {
	return Options{
		Development:       true,
		Level:             1,
		DisableCaller:     false,
		DisableStacktrace: false,
	}
}

// NewLogger creates a new logr.Logger with the specified options.
//
// DD-005 v2.0: This is the primary way to create loggers for stateless services.
// CRD controllers should use ctrl.Log from controller-runtime instead.
//
// Example:
//
//	logger := log.NewLogger(log.Options{
//	    Development: false,
//	    Level:       0,
//	    ServiceName: log.ServiceDataStorage,
//	})
//	defer log.Sync(logger)
func NewLogger(opts Options) logr.Logger {
	zapLogger := newZapLogger(opts)
	logger := zapr.NewLogger(zapLogger)

	if opts.ServiceName != "" {
		logger = logger.WithName(opts.ServiceName)
	}

	return logger
}

// NewLoggerWithAtomicLevel creates a logr.Logger whose level is controlled by
// the provided zap.AtomicLevel. The caller retains the AtomicLevel reference
// and can mutate it at runtime for hot-reload (e.g., via FileWatcher).
//
// Issue #875: Config-file-only log level with hot-reload.
//
// Example:
//
//	atomicLevel := cfg.Logging.NewAtomicLevel()
//	logger := log.NewLoggerWithAtomicLevel(log.Options{ServiceName: log.ServiceGateway}, atomicLevel)
//	defer log.Sync(logger)
//	// Later, on hot-reload:
//	atomicLevel.SetLevel(zapcore.DebugLevel)
func NewLoggerWithAtomicLevel(opts Options, level zap.AtomicLevel) logr.Logger {
	zapLogger := newZapLoggerWithLevel(opts, level)
	logger := zapr.NewLogger(zapLogger)

	if opts.ServiceName != "" {
		logger = logger.WithName(opts.ServiceName)
	}

	return logger
}

// NewLoggerFromEnvironment creates a logger configured from environment variables.
//
// Environment variables:
// - LOG_LEVEL: "debug", "info", "warn", "error" (default: "info")
// - LOG_FORMAT: "json", "console" (default: "json")
// - SERVICE_NAME: Service identifier for logs
//
// DD-005: Environment-driven configuration for Kubernetes deployments
func NewLoggerFromEnvironment() logr.Logger {
	opts := DefaultOptions()

	// Parse LOG_LEVEL
	switch os.Getenv("LOG_LEVEL") {
	case "debug":
		opts.Level = 1
	case "trace":
		opts.Level = 2
	default:
		opts.Level = 0 // INFO
	}

	// Parse LOG_FORMAT
	if os.Getenv("LOG_FORMAT") == "console" {
		opts.Development = true
	}

	// Parse SERVICE_NAME
	if name := os.Getenv("SERVICE_NAME"); name != "" {
		opts.ServiceName = name
	}

	return NewLogger(opts)
}

// Sync flushes any buffered log entries.
//
// Call this before the application exits to ensure all logs are written.
// This is a best-effort operation - errors are ignored.
//
// Example:
//
//	logger := log.NewLogger(opts)
//	defer log.Sync(logger)
func Sync(logger logr.Logger) {
	// Extract the underlying zap logger and sync it
	if underlying, ok := logger.GetSink().(zapr.Underlier); ok {
		_ = underlying.GetUnderlying().Sync()
	}
}

// GetZapLogger extracts the underlying *zap.Logger from a logr.Logger.
//
// This is useful for interoperability with libraries that require *zap.Logger.
// Returns nil if the logger is not backed by zap.
//
// DD-005: Migration helper - use sparingly, prefer logr.Logger interface
//
// Example:
//
//	logger := log.NewLogger(opts)
//	zapLogger := log.GetZapLogger(logger)
//	if zapLogger != nil {
//	    // Use with legacy code that requires *zap.Logger
//	    legacyComponent := NewLegacyComponent(zapLogger)
//	}
func GetZapLogger(logger logr.Logger) *zap.Logger {
	if underlying, ok := logger.GetSink().(zapr.Underlier); ok {
		return underlying.GetUnderlying()
	}
	return nil
}

// newZapLogger creates the underlying zap logger with the specified options.
func newZapLogger(opts Options) *zap.Logger {
	// Map Options.Level to a zap.AtomicLevel
	var level zap.AtomicLevel
	switch opts.Level {
	case 0:
		level = zap.NewAtomicLevelAt(zap.InfoLevel)
	case 1:
		level = zap.NewAtomicLevelAt(zap.DebugLevel)
	default:
		level = zap.NewAtomicLevelAt(zap.DebugLevel)
	}
	return newZapLoggerWithLevel(opts, level)
}

// newZapLoggerWithLevel creates the underlying zap logger with an externally
// supplied AtomicLevel. Shared by NewLogger, NewLoggerWithAtomicLevel and the
// security-event logger construction.
func newZapLoggerWithLevel(opts Options, level zap.AtomicLevel) *zap.Logger {
	config := baseZapConfig(opts, level)
	// Registered here, where the output paths are final: the security-event
	// logger sets its own paths and never registers opts.Output.
	if opts.Output != nil {
		config.OutputPaths = []string{writerOutputPath(opts.Output)}
	}
	return buildZapLogger(config, os.Stderr)
}

// baseZapConfig returns the zap configuration assembled from the given
// options, shared by NewLogger, NewLoggerWithAtomicLevel and the
// security-event logger construction so they share one assembly path and
// one line schema (DD-METRICS-002). The security-event logger is built from
// caller-supplied Options (not the host's), so a service running
// Development-mode console logging still gets JSON security_event records --
// a deliberate, audit-friendly difference.
func baseZapConfig(opts Options, level zap.AtomicLevel) zap.Config {
	var config zap.Config

	if opts.Development {
		config = zap.NewDevelopmentConfig()
		config.EncoderConfig.EncodeLevel = zapcore.CapitalColorLevelEncoder
	} else {
		config = zap.NewProductionConfig()
	}

	config.Level = level
	config.DisableCaller = opts.DisableCaller
	config.DisableStacktrace = opts.DisableStacktrace

	// DD-METRICS-002 v1.7 (Issue #2820): flat JSONL schema keys, one
	// fixed-width UTC timestamp, and the per-binary service constant plus
	// schema_version stamped on every line. NameKey stays "logger" (zap's
	// default) so WithName chains never leak into `service`.
	config.EncoderConfig.TimeKey = KeyTimestamp
	config.EncoderConfig.MessageKey = KeyMessage
	config.EncoderConfig.LevelKey = KeyLevel
	config.EncoderConfig.NameKey = KeyLogger
	config.EncoderConfig.EncodeTime = encodeTimestamp
	config.InitialFields = schemaFields(opts.ServiceName)

	return config
}

func buildZapLogger(config zap.Config, stderr io.Writer) *zap.Logger {
	logger, err := config.Build()
	if err != nil {
		// The configured sink may be the failure. Write directly to stderr
		// without constructing another logger or retrying a failed write.
		service, _ := config.InitialFields[KeyService].(string)
		if service == "" {
			service = "unknown"
		}
		record := schemaFields(service)
		record[KeyTimestamp] = time.Now().UTC().Format(timestampLayout)
		record[KeyLevel] = "error"
		record[KeyMessage] = "failed to initialize logger"
		record[KeyError] = err.Error()
		_ = json.NewEncoder(stderr).Encode(record)
		return zap.NewNop()
	}

	return logger
}

// NewSecurityEventLogger returns a logger for ADR-034 security_event records
// (Issue #2694, BR-SECURITY-016, FedRAMP AU-2) that is not sampled and not
// gated by the host service's configured log level.
//
// When host is zap-backed (including FleetMetadataCache), the
// returned logger is a fresh zap logger using the same production JSON
// envelope as NewLogger but with zap's sampler disabled and a fixed Info
// level. It is deliberately NOT tied to the host's AtomicLevel: hot-reloading
// the service level to WARN/ERROR (#875) must never suppress security events,
// and zap's production sampler (100 entries then every 100th per
// message+level) must never drop a burst of grant records sharing one
// message key.
//
// When host is not zap-backed (Ginkgo capture sinks, controller-runtime
// loggers), host is returned unchanged: such sinks apply no zap sampling or
// level gating, and passing them through keeps security-event capture in
// wiring tests working through the production construction paths.
//
// Note: opts.Level, opts.DisableCaller and opts.DisableStacktrace are
// ignored here -- the level is fixed at Info by design -- and output always
// goes to stderr (zap resolves output paths at Build time), matching every
// current production host logger's destination.
//
// Example:
//
//	securityLogger := log.NewSecurityEventLogger(logger, log.Options{ServiceName: log.ServiceGateway})
//	mw := auth.NewMiddleware(authenticator, authorizer, auth.MiddlewareConfig{
//	    // ...
//	    SecurityEventLogger: securityLogger,
//	}, logger)
func NewSecurityEventLogger(host logr.Logger, opts Options) logr.Logger {
	if GetZapLogger(host) == nil {
		return host
	}
	logger, err := buildSecurityEventLogger(opts, []string{"stderr"})
	if err != nil {
		// A fixed valid config cannot fail to build; if it ever does, fall
		// back to the host logger so events are still delivered (sampled)
		// rather than silently discarded (fail-open safety: no silent loss).
		return host
	}
	return logger
}

// buildSecurityEventLogger constructs the unsampled, fixed-Info zap-backed
// logr logger for security_event records. outputPaths is injectable so tests
// can capture the log stream; zap resolves output paths at Build time, so
// the production "stderr" destination cannot be redirected afterwards.
func buildSecurityEventLogger(opts Options, outputPaths []string) (logr.Logger, error) {
	config := baseZapConfig(opts, zap.NewAtomicLevelAt(zap.InfoLevel))
	// Issue #2694 (AU-2): no sampler, and a level fixed at Info so the host
	// service's level (including hot-reload) cannot gate security events.
	config.Sampling = nil
	config.OutputPaths = outputPaths
	config.ErrorOutputPaths = outputPaths

	zapLogger, err := config.Build()
	if err != nil {
		return logr.Logger{}, fmt.Errorf("build security event logger: %w", err)
	}

	logger := zapr.NewLogger(zapLogger)
	if opts.ServiceName != "" {
		logger = logger.WithName(opts.ServiceName)
	}
	return logger, nil
}
