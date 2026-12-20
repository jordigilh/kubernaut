# Logging Standard - Kubernaut Services

**Version**: v2.2
**Last Updated**: December 20, 2026
**Status**: APPROVED & STANDARDIZED
**Scope**: All 10 Services
**Standard**: `go.uber.org/zap` via `pkg/log` (logr.Logger interface)
**Log Level Source**: Config file only (no CLI flags) -- Issue #875
**Hot-Reload**: Supported via `zap.AtomicLevel` + `FileWatcher` except for APIFrontend, which requires a restart

---

## v2.2 Changes (Issue #2820)

Application lines for a remediation use its RemediationRequest name.
A service's HTTP request ID has a separate field. See [Correlation IDs](#4-correlation-ids)
and the [service matrix](../testing/2820/TEST_PLAN.md#44-scenario-matrix-on-behalf-of-an-rr-per-service)
for the rollout and exceptions.

## v2.1 Changes (Issue #2820, DD-METRICS-002 v1.7)

pkg/log loggers (Gateway, DataStorage, Notification's service lines, Kubernaut Agent, and the `security_event` logger) write one flat JSONL line schema: `timestamp` (UTC RFC 3339, fixed 9 fractional digits), `level` (lowercase), `service` (the binary's `cmd/` directory name, `Options.ServiceName`), `message` and `schema_version` (`"1"`), plus `logger` for the `WithName` chain. The old `ts`/`msg` keys are gone from these loggers. One shared line changes for every service: the audit store's "Audit store initialized" line names its source `audit_service` instead of `service`. KA renames reserved keys the MCP go-sdk passes on its own records with an `mcp_` prefix (e.g. `level` → `mcp_log_level`). The one time encoder also formats `time.Time` field values (zap applies the encoder config's time encoder to fields too), so a time field that used to be written in the value's own zone with millisecond precision (`2026-12-10T14:30:00.000+0530`) is now UTC with 9 fractional digits (`2026-12-10T09:00:00.000005000Z`). PR 2a implements sites 1–7 with setupControllerLogger and pkg/log.NewControllerLogger. Controller lines use the shared encoder and retain Kubernetes object metadata. PR 2b implements sites 19–26 with pkg/log and removes unused constructor 27. The audit source stays in audit_service. APIFrontend rejects invalid levels at startup. Changing the effective `logging.level` on reload requires a restart and triggers a config rejection. See [Line Schema](#line-schema-dd-metrics-002) and [DD-METRICS-002](decisions/DD-METRICS-002-jsonl-sql-log-search.md).

---

## Official Standard: Config-File-Only Log Level (v2.0)

### v2.0 Changes (Issue #875)

| Aspect | v1.0 (Old) | v2.0 (Current) |
|--------|-----------|----------------|
| **Log level source** | CLI flags (`--zap-log-level`) for CRD controllers; hardcoded for HTTP services | Config file (`logging.level` in YAML ConfigMap) for ALL services |
| **Hot-reload** | Not supported | Supported via `zap.AtomicLevel` + `pkg/shared/hotreload/FileWatcher` for the services listed with hot-reload below. APIFrontend validates changes only. |
| **RBAC impact** | Changing log level required Deployment edit (deployments write access) | ConfigMap edit only for hot-reload. APIFrontend also needs a restart. |
| **Restart required** | Yes | Yes for APIFrontend. No for services with hot-reload. |
| **Shared type** | None (each service rolled its own) | APIFrontend uses `pkg/apifrontend/config.LoggingConfig`. Services with hot-reload use `internal/config.LoggingConfig` with `ZapLevel()`, `NewAtomicLevel()`, `ParseAndSetLevel()` |

### Codebase Analysis

| Library | Files | Status | Action |
|---------|-------|--------|--------|
| **go.uber.org/zap** | 496+ files (99.8%) | STANDARD | APPROVED |
| **log/slog** | 0 files | Removed | Migrated to logr/zap (Issue #935) |

### Unified Strategy (v2.0)

APIFrontend reads `logging.level` at startup. Its watcher audits a changed level as rejected and continues watching, even if the change arrives before the initial read. Restart APIFrontend to apply the new level.

Services with hot-reload use this pattern:

1. **Config file** (`logging.level`) is the single source of truth
2. **`zap.AtomicLevel`** enables runtime level changes without logger recreation
3. **`pkg/shared/hotreload/FileWatcher`** watches the ConfigMap-mounted config file
4. **`internal/config.LoggingConfig`** provides shared parsing, validation, and level mapping

---

## Architecture

### Shared Type: `internal/config.LoggingConfig`

Services with hot-reload embed `internal/config.LoggingConfig` in their config struct:

```go
type LoggingConfig struct {
    Level  string `yaml:"level"`            // DEBUG, INFO, WARN, ERROR
    Format string `yaml:"format,omitempty"` // json, console
}
```

Key methods:
- `ZapLevel()` -- converts to `zapcore.Level`
- `NewAtomicLevel()` -- creates a `zap.AtomicLevel` for runtime mutation
- `Validate()` -- rejects unrecognised level and format strings
- `IsConsoleFormat()` -- true for `format: console`. Only Kubernaut Agent reads it (`Options.Development`); console output is human-facing and exempt from the line schema, collection requires `format: json`
### Hot-Reload Helper: `ParseAndSetLevel()`

```go
func ParseAndSetLevel(atomicLvl zap.AtomicLevel, level string) error
```

Validates the new level string and atomically updates the running logger.
Used as the callback body inside `FileWatcher`.

---

## Standard Pattern: CRD Controllers (AA, EM, SP, WE, RO)

```go
// 1. Bootstrap at INFO before config is loaded
atomicLevel := internalconfig.DefaultLoggingConfig().NewAtomicLevel()
ctrl.SetLogger(zap.New(zap.Level(atomicLevel)))

// 2. Load config from YAML file
cfg, err := config.LoadFromFile(configPath)

// 3. Apply config-driven level
atomicLevel.SetLevel(cfg.Logging.ZapLevel())

// 4. Hot-reload watcher (before mgr.Start)
logLevelWatcher, _ := hotreload.NewFileWatcher(configPath, func(content string) error {
    var partial struct { Logging internalconfig.LoggingConfig `yaml:"logging"` }
    yaml.Unmarshal([]byte(content), &partial)
    return internalconfig.ParseAndSetLevel(atomicLevel, partial.Logging.Level)
}, setupLog.WithName("log-level-watcher"))
logLevelWatcher.Start(ctx)
```

No CLI flags (`--zap-log-level`, `--zap-devel`, etc.) are used. The config file is the single source of truth.

---

## Standard Pattern: kubelog Services (Gateway, Notification, DataStorage)

```go
// 1. Bootstrap logger with AtomicLevel
bootstrapLevel := internalconfig.DefaultLoggingConfig().NewAtomicLevel()
logger := kubelog.NewLoggerWithAtomicLevel(kubelog.Options{
    ServiceName: "gateway",
}, bootstrapLevel)

// 2. Load config and apply level
cfg, _ := config.LoadFromFile(configPath)
atomicLevel := cfg.Logging.NewAtomicLevel()
logger = kubelog.NewLoggerWithAtomicLevel(kubelog.Options{
    ServiceName: "gateway",
}, atomicLevel)

// 3. Hot-reload watcher (same pattern as CRD controllers)
```

### `pkg/log.NewLoggerWithAtomicLevel()`

Added in v2.0 (Issue #875). Creates a `logr.Logger` backed by zap whose level is
controlled by the caller-provided `zap.AtomicLevel`. Mutations to the `AtomicLevel`
take effect immediately on all log calls.

---

## AuthWebhook

Same pattern as CRD controllers, but uses `zap.New(zap.Level(atomicLevel))` directly
(no `BindFlags`, no `UseFlagOptions`). Previously hardcoded `zap.UseDevMode(true)`.

---

## Kubernaut Agent

The kubernaut-agent uses `pkg/log` (zap-backed `logr.Logger`), the same standard
as Gateway, Notification, and DataStorage. It bootstraps with
`kubelog.NewLoggerWithAtomicLevel()` and supports config-driven hot-reload via
`zap.AtomicLevel`. All internal packages (MCP, LLM adapters) accept `logr.Logger`
directly — no slog bridge remains (Issue #885).

---

## Helm Chart Configuration

All services expose `logging.level` in their Helm values:

```yaml
gateway:
  logging:
    level: "INFO"

aianalysis:
  logging:
    level: "INFO"
```

After a ConfigMap edit or `helm upgrade`, services with hot-reload apply the new level without a restart. Restart APIFrontend to apply a changed level.

Valid values: `DEBUG`, `INFO`, `WARN`, `ERROR`. Default: `INFO`.

---

## 🎯 **Structured Logging Best Practices**

### **1. Use Structured Fields** (Type-Safe)

```go
// ✅ CORRECT: Structured logging with type-safe fields
logger.Info("User action",
    zap.String("user_id", userID),
    zap.String("action", "login"),
    zap.String("ip", remoteIP),
    zap.Duration("response_time", duration),
    zap.Int("status_code", 200),
)

// ❌ WRONG: String interpolation (loses structure, poor performance)
logger.Info(fmt.Sprintf("User %s performed action %s from %s", userID, "login", remoteIP))
```

**Why Structured Logging?**
- ✅ **Queryable**: Log aggregation tools can search by field
- ✅ **Type-safe**: Compile-time error detection
- ✅ **Performance**: Zero-allocation fields
- ✅ **Consistent**: Standardized field names

---

### **2. Log Levels** (Use Appropriately)

| Level | Use Case | Example | When to Use |
|-------|----------|---------|-------------|
| **Debug** | Detailed diagnostic info | Function entry/exit, variable values | Development only |
| **Info** | General informational | Request received, operation completed | Normal operation |
| **Warn** | Non-critical issues | Deprecated API usage, fallback triggered | Potential problems |
| **Error** | Error conditions | Operation failed, external service error | Recoverable errors |
| **DPanic** | Panic in development | Critical bug detected | Development assertions |
| **Panic** | Panic immediately | Unrecoverable error | Critical failures |
| **Fatal** | Log + os.Exit(1) | Application cannot continue | Startup failures |

**Example**:
```go
// Debug (development only)
logger.Debug("Entering function",
    zap.String("function", "ProcessSignal"),
    zap.Any("args", args),
)

// Info (normal operation)
logger.Info("Request processed",
    zap.String("path", "/api/v1/signals"),
    zap.Int("status", 200),
    zap.Duration("latency", 45*time.Millisecond),
)

// Warn (potential issue)
logger.Warn("Using fallback provider",
    zap.String("primary", "redis"),
    zap.String("fallback", "memory"),
    zap.Error(redisErr),
)

// Error (recoverable error)
logger.Error("Database query failed",
    zap.Error(err),
    zap.String("query", query),
    zap.String("table", "incident_embeddings"),
)

// Fatal (unrecoverable)
logger.Fatal("Failed to connect to database",
    zap.Error(err),
    zap.String("host", dbHost),
)
```

---

### **3. Error Logging** (With Context)

```go
// ✅ CORRECT: Error with full context
logger.Error("Database query failed",
    zap.Error(err),
    zap.String("query", query),
    zap.String("table", tableName),
    zap.Duration("duration", queryDuration),
    zap.String("correlation_id", correlationID),
)

// ✅ CORRECT: Error with stack trace (development)
logger.DPanic("Critical error",
    zap.Error(err),
    zap.Stack("stacktrace"),
)

// ❌ WRONG: Error without context
logger.Error("Query failed", zap.Error(err))
```

**Why Context Matters**:
- ✅ Easier debugging (know what failed)
- ✅ Better root cause analysis
- ✅ Correlation across services
- ✅ Performance insights

---

### **4. Correlation IDs**

On an RR reconcile the name is known at entry. On a child reconcile,
fetch the object first and read its RR reference. Pass the derived
context to helpers, including cancellation and error handling.

```go
// Imports: kubelog from pkg/log and log from controller-runtime/pkg/log
ctx = kubelog.WithCorrelationID(ctx, req.Name)
logger := log.FromContext(ctx)
logger.Info("Initializing new RemediationRequest")
```

Use `kubelog.WithRequestID(ctx, requestID)` for the per-request ID.
Both helpers leave the context unchanged on empty input. Each field
belongs at a single boundary. Avoid adding it again on a child logger.
For audit echoes and background work, see the
[correlation standard](LOG_CORRELATION_ID_STANDARD.md).

---

### **5. Performance Considerations**

```go
// ✅ CORRECT: Check log level before expensive operations
if logger.Core().Enabled(zap.DebugLevel) {
    expensiveData := computeExpensiveData()
    logger.Debug("Expensive debug data",
        zap.Any("data", expensiveData),
    )
}

// ✅ CORRECT: Use Logger for structured (fastest)
logger.Info("User logged in",
    zap.String("username", username),
    zap.String("email", email),
)

// ⚠️ ACCEPTABLE: Use SugaredLogger for printf-style (slightly slower)
sugar := logger.Sugar()
sugar.Infof("User %s logged in from %s", username, ip)
defer sugar.Sync()

// ❌ WRONG: Format in hot path
logger.Info(fmt.Sprintf("User %s logged in", username))
```

**Performance Tips**:
- ✅ Use `logger.Core().Enabled()` for expensive debug logs
- ✅ Reuse logger instances (don't create per-request)
- ✅ Use type-specific fields (`zap.String()`, not `zap.Any()`)
- ⚠️ `SugaredLogger` is convenient but 10-20% slower

---

## 📦 **Common Field Names** (Standardized)

### Line Schema (DD-METRICS-002)

Written on every JSON line by migrated `pkg/log` loggers (`service` only when `Options.ServiceName` is set). These keys are reserved: a call site must not pass them as its own key/value pair, since zap doesn't deduplicate keys and DuckDB's `read_json` rejects a whole file on one object with a repeated key.

| Field Name | Type | Description | Example |
|------------|------|-------------|---------|
| `timestamp` | string | UTC RFC 3339, fixed 9 fractional digits | `2026-12-10T09:00:00.120000000Z` |
| `level` | string | lowercase level | `info` |
| `service` | string | the binary's `cmd/` directory name, from `Options.ServiceName` (`pkg/log` `Service*` constants) | `gateway` |
| `message` | string | log message | `Signal processed` |
| `schema_version` | string | line schema version | `"1"` |
| `logger` | string | `WithName` chain (present on named loggers) | `gateway.server` |

Migrated `pkg/log` loggers (Gateway, DataStorage, Notification's service lines, Kubernaut Agent and the `security_event` logger) set `Options.ServiceName` to the binary's `Service*` constant because an empty name omits `service` and fails the mandatory-field check. The seven controller-runtime mains pass the same constants to NewControllerLogger in #2820 PR 2a. In #2820 PR 2b the separate audit stores, FleetMetadataCache host and apifrontend pass those constants too.

If the shared host logger cannot initialize, it writes one best-effort JSONL error to stderr and returns a no-op logger. Only this diagnostic uses `service=unknown` when the caller supplied no service name.

Also don't pass `error` to `Error(err, ...)` with a non-nil `err` (zapr already writes it), or a key a logger already carries (e.g. `correlation_id` on a logger that has it).

### **Standard Fields**

| Field Name | Type | Description | Example |
|------------|------|-------------|---------|
| `correlation_id` | string | RR metadata.name on RR-scoped lines, audit correlation value for event echoes as defined in the correlation standard | `rr-example` |
| `request_id` | string | per-HTTP-request id of the logging service (Gateway UUID, apifrontend `X-Request-ID` or UUID, chi `RequestID` in DataStorage, Kubernaut Agent, FleetMetadataCache); `security_event` records carry their request id here | `5b0c3f7e-...` |
| `user_id` | string | User identifier | `user-12345` |
| `namespace` | string | Kubernetes namespace | `production` |
| `component` | string | Component name | `signal-processor` |
| `operation` | string | Operation name | `process_signal` |
| `duration` | duration | Operation duration | `45ms` |
| `status_code` | int | HTTP status code | `200` |
| `error` | error | Error object | `err` |
| `path` | string | HTTP path | `/api/v1/signals` |
| `method` | string | HTTP method | `POST` |

**Example**:
```go
logger.Info("Signal processed",
    zap.String("correlation_id", correlationID),
    zap.String("component", "signal-processor"),
    zap.String("operation", "process_signal"),
    zap.String("namespace", namespace),
    zap.Duration("duration", duration),
    zap.Int("status_code", 200),
)
```

---

---

## Quick Reference: Service Logging Matrix

| Service | Logger Type | Config Import | Hot-Reload | Status |
|---------|------------|--------------|------------|--------|
| **APIFrontend** | pkg/log (kubelog) | `pkg/apifrontend/config` | Validate only | Restart required |
| **AI Analysis** | controller-runtime/zap | `internal/config` | FileWatcher | Done (Issue #875) |
| **Effectiveness Monitor** | controller-runtime/zap | `internal/config` | FileWatcher | Done (Issue #875) |
| **Signal Processing** | controller-runtime/zap | `internal/config` | FileWatcher | Done (Issue #875) |
| **Workflow Execution** | controller-runtime/zap | `internal/config` | FileWatcher | Done (Issue #875) |
| **Remediation Orchestrator** | controller-runtime/zap | `internal/config` | FileWatcher | Done (Issue #875) |
| **AuthWebhook** | controller-runtime/zap | `internal/config` | FileWatcher | Done (Issue #876) |
| **Gateway** | pkg/log (kubelog) | `internal/config` | FileWatcher | Done (Issue #877) |
| **Notification** | pkg/log (kubelog) | `internal/config` | FileWatcher | Done (Issue #878) |
| **DataStorage** | pkg/log (kubelog) | `internal/config` | FileWatcher | Done (Issue #875) |
| **Kubernaut Agent** | pkg/log (kubelog) | `internal/config` | FileWatcher | Done (Issue #885) |

---

## Logging Standard Checklist (v2.0)

### For services with hot-reload (v2.0 mandatory):

1. Log level read from config file (`logging.level` in YAML)
2. No CLI flags for log level (`--zap-log-level` removed)
3. `internal/config.LoggingConfig` embedded in service config struct
4. `zap.AtomicLevel` used for runtime-mutable log level
5. `FileWatcher` registered to watch config path for hot-reload
6. Bootstrap logger at INFO before config load, re-configure after load
7. Helm `values.yaml` exposes `<service>.logging.level` with default `"INFO"`
8. `values.schema.json` validates level is one of `DEBUG|INFO|WARN|ERROR`

### For Structured Logging:

1. Use type-safe fields (`zap.String()`, `zap.Int()`, etc.)
2. Include the RR name on RR-scoped application lines and the request ID where available
3. Include error context: `log.Error(err, "message", "key", value)`
4. Check log level before expensive debug operations
5. Use standardized field names (see Common Field Names below)
6. `defer kubelog.Sync(logger)` or `defer logger.Sync()` on exit

---

## Related Documentation

- [LOG_CORRELATION_ID_STANDARD.md](./LOG_CORRELATION_ID_STANDARD.md) - Correlation ID patterns
- [ERROR_RESPONSE_STANDARD.md](./ERROR_RESPONSE_STANDARD.md) - Error handling
- [OPERATIONAL_STANDARDS.md](./OPERATIONAL_STANDARDS.md) - Operational best practices

---

## Decision Summary

### Approved Standard: Config-File-Only Log Level + Hot-Reload (v2.0)

**Issue**: #875 (hardcoded log levels), #876 (authwebhook), #877 (gateway), #878 (notification)

**Rationale**:
1. RBAC separation: ConfigMap edit (low privilege) vs Deployment edit (high privilege)
2. No pod restart needed for log level changes in services with hot-reload. APIFrontend requires a restart.
3. Single source of truth for all services (`logging.level` in config YAML)
4. `zap.AtomicLevel` is thread-safe and zero-allocation

**Migration**:
- All 10 services fully migrated to config-file-only log level with hot-reload
- kubernaut-agent: migrated from slog to logr/zap in Issue #885

---

**Document Status**: Complete & Approved
**Standard**: `go.uber.org/zap` via config file
**Last Updated**: December 20, 2026
**Version**: 2.2