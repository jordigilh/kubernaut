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

// Package logschema holds the shared checks every DD-METRICS-002 schema test
// runs on real encoder output (Issue #2820): the duplicate-key detector and
// the always-mandatory field check. DuckDB 2.0.1 read_json rejects a whole
// file on one object with a repeated key, and zap does not deduplicate keys,
// so every schema spec runs DuplicateKeys on every line it decodes.
package logschema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// SchemaVersion is the schema_version value the shared encoder writes.
const SchemaVersion = "1"

// MandatoryKeys are the always-mandatory fields of DD-METRICS-002.
var MandatoryKeys = []string{"timestamp", "level", "service", "message", "schema_version"}

// TimestampPattern is the fixed-width UTC RFC 3339 form with 9 fractional
// digits (e.g. 2026-12-10T09:00:00.120000000Z).
var TimestampPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{9}Z$`)

var validLevels = map[string]bool{
	"debug": true, "info": true, "warn": true, "error": true,
	"dpanic": true, "panic": true, "fatal": true,
}

// Lines splits captured log output into its non-empty lines.
func Lines(output string) []string {
	var lines []string
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// DuplicateKeys walks line token by token and returns every key that appears
// more than once inside the same JSON object (nested objects are checked on
// their own). It returns an error if line is not exactly one JSON value.
func DuplicateKeys(line []byte) ([]string, error) {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	var dups []string
	if err := walkValue(dec, &dups); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("trailing data after the JSON value")
	}
	return dups, nil
}

func walkValue(dec *json.Decoder, dups *[]string) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("read JSON token: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return fmt.Errorf("read JSON key: %w", err)
			}
			key, isString := keyTok.(string)
			if !isString {
				return fmt.Errorf("JSON object key is not a string: %v", keyTok)
			}
			if seen[key] {
				*dups = append(*dups, key)
			}
			seen[key] = true
			if err := walkValue(dec, dups); err != nil {
				return err
			}
		}
	case '[':
		for dec.More() {
			if err := walkValue(dec, dups); err != nil {
				return err
			}
		}
	}
	if _, err := dec.Token(); err != nil {
		return fmt.Errorf("read closing delimiter: %w", err)
	}
	return nil
}

// Decode unmarshals one log line into a map.
func Decode(line string) (map[string]any, error) {
	var entry map[string]any
	if err := json.Unmarshal([]byte(line), &entry); err != nil {
		return nil, fmt.Errorf("line is not a JSON object: %w: %s", err, line)
	}
	return entry, nil
}

// CheckLine verifies one line against the DD-METRICS-002 schema: a JSON
// object with no duplicate key, the five always-mandatory fields as
// non-empty strings, `service` equal to wantService, `schema_version` = "1",
// a lowercase level, a fixed-width UTC RFC 3339 nanosecond timestamp, and no
// `ts` or `msg` key.
func CheckLine(line, wantService string) error {
	dups, err := DuplicateKeys([]byte(line))
	if err != nil {
		return fmt.Errorf("%w: %s", err, line)
	}
	if len(dups) > 0 {
		return fmt.Errorf("duplicate keys %v: %s", dups, line)
	}
	entry, err := Decode(line)
	if err != nil {
		return err
	}
	for _, key := range MandatoryKeys {
		value, isString := entry[key].(string)
		if !isString || value == "" {
			return fmt.Errorf("mandatory field %q missing or not a non-empty string: %s", key, line)
		}
	}
	for _, legacy := range []string{"ts", "msg"} {
		if _, found := entry[legacy]; found {
			return fmt.Errorf("legacy key %q present: %s", legacy, line)
		}
	}
	if entry["service"] != wantService {
		return fmt.Errorf("service = %q, want %q: %s", entry["service"], wantService, line)
	}
	if entry["schema_version"] != SchemaVersion {
		return fmt.Errorf("schema_version = %q, want %q: %s", entry["schema_version"], SchemaVersion, line)
	}
	if level, _ := entry["level"].(string); !validLevels[level] {
		return fmt.Errorf("level %q is not a lowercase zap level: %s", level, line)
	}
	if ts, _ := entry["timestamp"].(string); !TimestampPattern.MatchString(ts) {
		return fmt.Errorf("timestamp %q is not fixed-width UTC RFC 3339 with 9 fractional digits: %s", ts, line)
	}
	return nil
}

// FindByMessage returns the decoded lines whose `message` equals message.
// Lines that are not JSON objects are skipped.
func FindByMessage(lines []string, message string) []map[string]any {
	var found []map[string]any
	for _, line := range lines {
		entry, err := Decode(line)
		if err != nil {
			continue
		}
		if entry["message"] == message {
			found = append(found, entry)
		}
	}
	return found
}
