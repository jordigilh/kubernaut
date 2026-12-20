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

package mustgather

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// jsonObject is an insertion-ordered JSON object. The bats suite pins
// exact compact output lines (jq -c shape, key order preserved --
// redact_struct.py's python dicts preserved insertion order), and
// encoding/json's map marshalling would sort keys; the walker therefore
// builds ordered objects and re-encodes them itself.
type jsonObject struct {
	keys   []string
	values map[string]any
}

func newJSONObject() *jsonObject {
	return &jsonObject{values: map[string]any{}}
}

func (o *jsonObject) set(key string, value any) {
	if _, exists := o.values[key]; !exists {
		o.keys = append(o.keys, key)
	}
	o.values[key] = value
}

func (o *jsonObject) get(key string) (any, bool) {
	v, ok := o.values[key]
	return v, ok
}

// encodeJSON serializes a decoded value tree compactly (separators ","
// and ":", one document per line is the caller's job), preserving
// insertion order and json.Number literals verbatim.
func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := encodeJSONValue(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func encodeJSONValue(buf *bytes.Buffer, v any) error {
	switch value := v.(type) {
	case *jsonObject:
		return encodeJSONObject(buf, value)
	case []any:
		return encodeJSONArray(buf, value)
	default:
		return encodeScalar(buf, v)
	}
}

func encodeJSONObject(buf *bytes.Buffer, value *jsonObject) error {
	buf.WriteByte('{')
	for i, key := range value.keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		if err := encodeScalar(buf, key); err != nil {
			return err
		}
		buf.WriteByte(':')
		if err := encodeJSONValue(buf, value.values[key]); err != nil {
			return err
		}
	}
	buf.WriteByte('}')
	return nil
}

func encodeJSONArray(buf *bytes.Buffer, value []any) error {
	buf.WriteByte('[')
	for i, item := range value {
		if i > 0 {
			buf.WriteByte(',')
		}
		if err := encodeJSONValue(buf, item); err != nil {
			return err
		}
	}
	buf.WriteByte(']')
	return nil
}

func encodeScalar(buf *bytes.Buffer, v any) error {
	encoded, err := json.Marshal(v)
	if err != nil {
		return err
	}
	buf.Write(encoded)
	return nil
}

// RedactJSON parses text as a stream of whitespace-separated JSON
// documents (matching jq's streaming behavior, so multi-object files --
// one JSON value per line -- parse instead of failing), redacts each
// document, and re-serializes them compactly, one per line (the shape the
// bats suite pins).
//
// Duplicate object members are rejected (CodeRabbit r4985857295: the
// parser would collapse them last-wins while the original bytes keep the
// first, and byte-preservation would ship the dropped plaintext member).
// identity parses and re-serializes WITHOUT redaction (the semantic
// baseline used by sanitize-all.sh: clean files keep their original bytes
// because the file is only rewritten when identity != redacted).
func RedactJSON(text string, identity bool) (string, ParseOutcome, error) {
	docs, outcome, err := decodeJSONStream(text)
	if err != nil {
		return "", outcome, err
	}
	var buf bytes.Buffer
	for i, doc := range docs {
		var redacted any
		if identity {
			redacted = doc
		} else {
			redacted, err = redactJSONValue(doc)
			if err != nil {
				// Exit 3: unexpected error after successful parse -- fail
				// closed; a file that parses but cannot be redacted must
				// never be claimed sanitized.
				return "", OutcomeOK, fmt.Errorf("redaction failure: %w", err)
			}
		}
		if i > 0 {
			buf.WriteByte('\n')
		}
		encoded, err := encodeJSON(redacted)
		if err != nil {
			return "", OutcomeOK, fmt.Errorf("redaction failure: re-encode: %w", err)
		}
		buf.Write(encoded)
	}
	buf.WriteByte('\n')
	return buf.String(), OutcomeOK, nil
}

func parseOutcomeFor(err error) ParseOutcome {
	if errors.Is(err, ErrDuplicateMembers) {
		return OutcomeDuplicateMembers
	}
	return OutcomeParseFailure
}

func decodeJSONStream(text string) ([]any, ParseOutcome, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var docs []any
	for dec.More() {
		value, err := decodeJSONValue(dec)
		if err != nil {
			return nil, parseOutcomeFor(err), err
		}
		docs = append(docs, value)
	}
	// More() is false at a top-level closing delimiter too, so EOF must
	// be confirmed explicitly: for `] {"password":"..."}` the loop would
	// otherwise decode nothing and return success, silently hiding the
	// remaining input (CodeRabbit PR #2893, CWE-200).
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, OutcomeParseFailure, fmt.Errorf("parse failure: trailing data after JSON stream")
	}
	return docs, OutcomeOK, nil
}

func decodeJSONValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil // string, json.Number, bool, nil
	}
	switch delim {
	case '{':
		return decodeJSONObject(dec)
	case '[':
		return decodeJSONArray(dec)
	default:
		return nil, fmt.Errorf("unexpected delimiter %q", delim)
	}
}

func decodeJSONObject(dec *json.Decoder) (*jsonObject, error) {
	obj := newJSONObject()
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("object key is not a string: %v", keyTok)
		}
		if _, dup := obj.get(key); dup {
			// The member's text is intentionally absent from the error
			// (CWE-532: failure diagnostics are operator-visible).
			return nil, fmt.Errorf("%w: duplicate object member", ErrDuplicateMembers)
		}
		value, err := decodeJSONValue(dec)
		if err != nil {
			return nil, err
		}
		obj.set(key, value)
	}
	if _, err := dec.Token(); err != nil { // consume closing '}'
		return nil, err
	}
	return obj, nil
}

func decodeJSONArray(dec *json.Decoder) ([]any, error) {
	arr := []any{}
	for dec.More() {
		value, err := decodeJSONValue(dec)
		if err != nil {
			return nil, err
		}
		arr = append(arr, value)
	}
	if _, err := dec.Token(); err != nil { // consume closing ']'
		return nil, err
	}
	return arr, nil
}

// redactJSONValue is the structural walker (port of redact_struct.py
// redact() for JSON). Decisions use the ORIGINAL key; the written key has
// secret literals masked, disambiguated on collision
// (CodeRabbit r4989011468: distinct input keys can redact to the SAME
// placeholder, and the second insertion would silently drop the first).
func redactJSONValue(node any) (any, error) {
	switch value := node.(type) {
	case *jsonObject:
		return redactJSONObject(value)
	case []any:
		items := make([]any, 0, len(value))
		for _, item := range value {
			redacted, err := redactJSONValue(item)
			if err != nil {
				return nil, err
			}
			items = append(items, redacted)
		}
		return items, nil
	case string:
		return MaskStringValue(value), nil
	default:
		return node, nil
	}
}

func redactJSONObject(value *jsonObject) (*jsonObject, error) {
	kind, _ := value.get(kindMember)
	kindStr, _ := kind.(string)
	out := newJSONObject()
	for _, key := range value.keys {
		member := value.values[key]
		newKey := uniqueJSONKey(out, MaskStringValue(key))
		redacted, err := redactJSONMember(kindStr, key, member, value)
		if err != nil {
			return nil, err
		}
		out.set(newKey, redacted)
	}
	return out, nil
}

// redactJSONMember redacts one mapping member's value under the ORIGINAL
// key's semantics.
func redactJSONMember(kindStr, key string, member any, value *jsonObject) (any, error) {
	switch {
	case excludedKeys.MatchString(key):
		return redactJSONValue(member)
	case kindStr == secretKind && (key == dataMember || key == stringDataMember) && isJSONObject(member):
		mask := MaskBase64
		if key == stringDataMember {
			mask = MaskPassword
		}
		src, ok := member.(*jsonObject)
		if !ok {
			return nil, fmt.Errorf("secret member is not an object")
		}
		return redactJSONSecretMembers(src, mask)
	case passwordKeys.MatchString(key):
		return MaskPassword, nil
	case tokenKeys.MatchString(key):
		return MaskToken, nil
	case key == valueMember && sensitiveParamContext(value):
		return MaskPassword, nil
	default:
		return redactJSONValue(member)
	}
}

func isJSONObject(v any) bool {
	_, ok := v.(*jsonObject)
	return ok
}

func redactJSONSecretMembers(src *jsonObject, mask string) (*jsonObject, error) {
	sub := newJSONObject()
	for _, k := range src.keys {
		v := src.values[k]
		subKey := uniqueJSONKey(sub, MaskStringValue(k))
		if _, isString := v.(string); isString {
			sub.set(subKey, mask)
		} else {
			redacted, err := redactJSONValue(v)
			if err != nil {
				return nil, err
			}
			sub.set(subKey, redacted)
		}
	}
	return sub, nil
}

// sensitiveParamContext reports whether a mapping's value: member sits
// next to a sensitive parameter reference: either a sibling KEY whose
// name looks sensitive (password_hint: ..., value: ...) or a Tekton-style
// name: member whose VALUE looks sensitive
// (- name: REDIS_PASSWORD / value: ...).
func sensitiveParamContext(node *jsonObject) bool {
	for _, k := range node.keys {
		v := node.values[k]
		if k == valueMember {
			continue
		}
		if excludedKeys.MatchString(k) {
			continue
		}
		if paramNameKeys.MatchString(k) {
			return true
		}
		if k == nameMember {
			if s, ok := v.(string); ok && paramNameKeys.MatchString(s) && !excludedKeys.MatchString(s) {
				return true
			}
		}
	}
	return false
}

func uniqueJSONKey(out *jsonObject, key string) string {
	if _, exists := out.get(key); !exists {
		return key
	}
	// Distinct input keys can redact to the SAME placeholder; append a
	// deterministic counter on collision. The suffix cannot rematch a
	// content pattern, so masked output stays idempotent.
	n := 1
	for {
		candidate := fmt.Sprintf("%s__%d", key, n)
		if _, exists := out.get(candidate); !exists {
			return candidate
		}
		n++
	}
}
