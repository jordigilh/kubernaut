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
	"time"

	"go.uber.org/zap/zapcore"
)

// DD-METRICS-002 v1.7 (Issue #2820): flat JSONL line schema. Every line a
// pkg/log logger writes carries timestamp, level, service, message and
// schema_version. These keys are reserved: a call site must not pass them as
// its own key/value pair, because zap does not deduplicate keys and DuckDB's
// read_json rejects a whole file on one object with a repeated key.
const (
	// KeyTimestamp is the fixed-width UTC RFC 3339 nanosecond time.
	KeyTimestamp = "timestamp"
	// KeyLevel is the lowercase level (debug, info, warn, error).
	KeyLevel = "level"
	// KeyMessage is the log message.
	KeyMessage = "message"
	// KeyLogger is the logr name chain (WithName), never the service.
	KeyLogger = "logger"
	// KeySchemaVersion identifies the line schema.
	KeySchemaVersion = "schema_version"

	// SchemaVersion is the current value of KeySchemaVersion. Promoting a
	// field to mandatory is a schema change: bump it and update the DD.
	SchemaVersion = "1"
)

// timestampLayout is RFC 3339 with a fixed 9-digit fraction. Applied to a
// UTC time the zone always renders as "Z", so every timestamp has the same
// width and byte order equals time order (time.RFC3339Nano trims trailing
// zeros, which breaks both).
const timestampLayout = "2006-01-02T15:04:05.000000000Z07:00"

// encodeTimestamp is the one time encoder of the schema: UTC, RFC 3339,
// fixed 9 fractional digits (e.g. 2026-12-10T09:00:00.120000000Z). zap uses
// the encoder config's EncodeTime for time.Time field values as well, so a
// time field (e.g. "deadline", t) is written the same way, in UTC.
func encodeTimestamp(t time.Time, enc zapcore.PrimitiveArrayEncoder) {
	enc.AppendString(t.UTC().Format(timestampLayout))
}

// schemaFields returns the construction-time fields every line carries:
// schema_version always, service when the binary passed its constant.
func schemaFields(serviceName string) map[string]interface{} {
	fields := map[string]interface{}{KeySchemaVersion: SchemaVersion}
	if serviceName != "" {
		fields[KeyService] = serviceName
	}
	return fields
}
