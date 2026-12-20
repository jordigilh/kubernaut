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
	"errors"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"
)

// yaml.v3 node tags and member names used by the walker.
const (
	strTag           = "!!str"
	binaryTag        = "!!binary" // base64 binary scalar; content is opaque to the pattern engine
	mergeTag         = "!!merge"  // YAML merge key (<<)
	kindMember       = "kind"
	secretKind       = "Secret"
	dataMember       = "data"
	stringDataMember = "stringData"
	valueMember      = "value"
	nameMember       = "name"
)

// RedactYAML parses text as a (possibly multi-document) YAML stream,
// redacts every document via the comment-preserving yaml.v3 Node API, and
// re-serializes. Comments survive redaction (PyYAML dropped them); a
// comment carrying a credential is MASKED in place rather than dropping
// all comments -- the over-mask residual from the #2880 comment sweep is
// gone. identity parses and re-serializes WITHOUT redaction (the semantic
// baseline; clean files keep their original bytes because the file is
// only rewritten when identity != redacted).
//
// Duplicate mapping members are rejected per mapping node, including
// recursively inside merge sources, while a legal explicit override of a
// merged key still passes (CodeRabbit r4985857295/r4987802099/
// r4989011472).
//
// Scalars and keys carrying tags the pattern engine cannot reason about
// (custom tags like !mytag, !!binary outside Secret data, non-scalar
// keys) fail as PARSE failures (exit 2) so the caller falls back to the
// free-text rules, which mask the content -- parity with redact_struct.py,
// whose safe_load raised ConstructorError on unknown tags.
func RedactYAML(text string, identity bool) (string, ParseOutcome, error) {
	decoder := yaml.NewDecoder(strings.NewReader(text))
	var buf bytes.Buffer
	docs := 0
	for {
		var doc yaml.Node
		err := decoder.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// Exit 2: not parseable; the caller falls back to the
			// free-text rules.
			return "", OutcomeParseFailure, fmt.Errorf("parse failure: %w", err)
		}
		encoded, outcome, err := redactYAMLDocument(&doc, identity)
		if err != nil {
			return "", outcome, err
		}
		if docs > 0 {
			buf.WriteString("---\n")
		}
		buf.Write(encoded)
		docs++
	}
	if docs == 0 {
		return "", OutcomeParseFailure, fmt.Errorf("parse failure: no YAML document in input")
	}
	return buf.String(), OutcomeOK, nil
}

func redactYAMLDocument(doc *yaml.Node, identity bool) ([]byte, ParseOutcome, error) {
	walker := &yamlWalker{identity: identity, visited: map[visitKey]bool{}}
	if err := walker.walk(doc, ""); err != nil {
		if errors.Is(err, ErrDuplicateMembers) {
			// Exit 4: the free-text fallback cannot guarantee
			// complete masking of what the parser decodes --
			// fail closed rather than downgrade.
			return nil, OutcomeDuplicateMembers, fmt.Errorf("%w: duplicate mapping key", ErrDuplicateMembers)
		}
		if errors.Is(err, errUnmaskableTag) {
			// Exit 2: an opaque tag cannot be structurally masked --
			// the caller falls back to the free-text rules, which mask
			// the content (PyYAML ConstructorError parity).
			return nil, OutcomeParseFailure, fmt.Errorf("parse failure: %w", err)
		}
		// Exit 3: unexpected error after successful parse.
		return nil, OutcomeOK, fmt.Errorf("redaction failure: %w", err)
	}
	encoded, err := yaml.Marshal(doc)
	if err != nil {
		return nil, OutcomeOK, fmt.Errorf("redaction failure: re-encode: %w", err)
	}
	return encoded, OutcomeOK, nil
}

// errUnmaskableTag reports a scalar or key whose tag the pattern engine
// cannot reason about (custom tags, !!binary outside Secret data,
// non-scalar keys): the document must fall back to the free-text rules.
var errUnmaskableTag = errors.New("scalar or key carries a tag that cannot be structurally masked")

// standardScalarTags are the yaml.v3-resolved tags whose content the
// pattern engine can treat as text or safely ignore (dates, numbers,
// booleans, nulls carry no free-form credential text).
var standardScalarTags = map[string]bool{
	"!!str":       true,
	"!!bool":      true,
	"!!int":       true,
	"!!float":     true,
	"!!null":      true,
	"!!timestamp": true,
}

func checkScalarTag(node *yaml.Node) error {
	if node.Tag == binaryTag {
		// An opaque base64 blob outside Secret data/stringData cannot
		// be guaranteed masked by any content pattern; as a mapping KEY
		// it must not silently pass through either.
		return fmt.Errorf("%w: !!binary %q", errUnmaskableTag, node.Value)
	}
	if !standardScalarTags[node.Tag] {
		// Custom tags (!mytag ...): PyYAML's safe_load raised
		// ConstructorError here, sending the file to the free-text
		// fallback; silently passing the content through would be a
		// leak regression.
		return fmt.Errorf("%w: %s", errUnmaskableTag, node.Tag)
	}
	return nil
}

// visitKey guards against cyclic anchor/alias graphs: a node is walked at
// most once per kind context (the kind context matters because merge
// targets must be re-walked under an outer Secret kind -- mutations are
// idempotent).
type visitKey struct {
	node *yaml.Node
	kind string
}

type yamlWalker struct {
	identity bool
	visited  map[visitKey]bool
}

// mappingKind returns the value of the mapping's kind: member when it is
// a scalar string, else inheritedKind.
func mappingKind(node *yaml.Node, inheritedKind string) string {
	if node.Kind != yaml.MappingNode {
		return inheritedKind
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		if keyNode.Kind == yaml.ScalarNode && keyNode.Value == kindMember {
			valueNode := node.Content[i+1]
			if valueNode.Kind == yaml.ScalarNode && valueNode.Tag == strTag {
				return valueNode.Value
			}
		}
	}
	return inheritedKind
}

func (w *yamlWalker) visitOnce(node *yaml.Node, kind string) bool {
	key := visitKey{node, kind}
	if w.visited[key] {
		return false
	}
	w.visited[key] = true
	return true
}

func (w *yamlWalker) walk(node *yaml.Node, inheritedKind string) error {
	if node == nil {
		return nil
	}
	switch node.Kind {
	case yaml.DocumentNode:
		if !w.visitOnce(node, inheritedKind) || len(node.Content) == 0 {
			return nil
		}
		w.maskComments(node)
		return w.walk(node.Content[0], inheritedKind)
	case yaml.AliasNode:
		if !w.visitOnce(node, inheritedKind) {
			return nil
		}
		return w.walk(node.Alias, inheritedKind)
	case yaml.MappingNode:
		if !w.visitOnce(node, inheritedKind) {
			return nil
		}
		return w.walkMapping(node, inheritedKind)
	case yaml.SequenceNode:
		if !w.visitOnce(node, inheritedKind) {
			return nil
		}
		return w.walkSequence(node, inheritedKind)
	case yaml.ScalarNode:
		return w.walkScalar(node)
	default: // zero Kind (empty document content) and anything else
		return nil
	}
}

func (w *yamlWalker) walkSequence(node *yaml.Node, inheritedKind string) error {
	w.maskComments(node)
	for _, item := range node.Content {
		if err := w.walk(item, inheritedKind); err != nil {
			return err
		}
	}
	return nil
}

// walkScalar enforces the scalar-tag policy and masks string content.
//
// Tag policy (round-3 review): an opaque base64 blob (!!!binary) outside
// Secret data/stringData cannot be guaranteed masked by any content
// pattern -- redact mode fails closed (PyYAML's dumper could not
// represent bytes either -> exit 3 -> run abort); identity mode skips
// the gate (the dump is only compared, never shipped) so the Secret-data
// !!binary masking stays reachable through sanitize-all.sh's
// identity-first pipeline. Any other non-standard tag (custom !mytag)
// fails as a PARSE failure in both modes -- PyYAML's safe_load raised
// ConstructorError here, sending the file to the free-text fallback;
// passing the content through verbatim would be a leak regression.
func (w *yamlWalker) walkScalar(node *yaml.Node) error {
	w.maskComments(node)
	if node.Tag == binaryTag {
		if !w.identity {
			return fmt.Errorf("!!binary scalar %q cannot be guaranteed masked", node.Value)
		}
		return nil
	}
	if node.Tag != strTag {
		return checkScalarTag(node) // dates, numbers, booleans, nulls pass
	}
	if !w.identity {
		node.Value = MaskStringValue(node.Value)
	}
	return nil
}

// walkMapping redacts a mapping node. Sibling-aware rules (Tekton
// name/value params, Secret kind/data) use this mapping. Decisions use
// the ORIGINAL key; the written key has secret literals masked,
// disambiguated on collision (CodeRabbit r4989011468).
func (w *yamlWalker) walkMapping(node *yaml.Node, inheritedKind string) error {
	kind := mappingKind(node, inheritedKind)
	if err := w.checkDuplicateKeys(node); err != nil {
		return err
	}
	w.maskComments(node)

	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		valueNode := node.Content[i+1]

		// Merge keys (<<) are walked with the OUTER kind context so a
		// Secret's merged data members mask exactly as flattened
		// members did in redact_struct.py (PyYAML flattened merges, so
		// the outer kind applied to merged values).
		if keyNode.Tag == mergeTag {
			if err := w.walk(valueNode, kind); err != nil {
				return err
			}
			continue
		}

		// Keys carrying opaque tags (custom !tags, !!binary,
		// non-scalar keys) must not silently pass through: PyYAML's
		// safe_load rejected them, sending the file to the free-text
		// fallback.
		if keyNode.Kind != yaml.ScalarNode || !standardScalarTags[keyNode.Tag] {
			return fmt.Errorf("%w: mapping key with tag %q", errUnmaskableTag, keyNode.Tag)
		}

		newKey := w.maskedKey(keyNode)
		newKey = uniqueYAMLKey(seen, newKey)

		// Comments attach to key and value nodes too (a leading
		// document comment lands on the first key's HeadComment); mask
		// them wherever they hang.
		w.maskComments(keyNode)
		w.maskComments(valueNode)

		masked, handled, err := w.redactMember(kind, keyNode, valueNode, node)
		if err != nil {
			return err
		}
		w.applyKey(keyNode, newKey)
		if handled {
			if masked != "" {
				w.replaceScalar(valueNode, masked)
			}
			continue
		}
		if err := w.walk(valueNode, inheritedKind); err != nil {
			return err
		}
	}
	return nil
}

// redactMember decides the member's value treatment. It returns the mask
// constant to replace the value with ("" = keep walking), whether the
// member was handled here (no generic walk needed), and any error.
func (w *yamlWalker) redactMember(kind string, keyNode, valueNode, mapping *yaml.Node) (mask string, handled bool, err error) {
	if w.identity || keyNode.Kind != yaml.ScalarNode {
		return "", false, nil
	}
	keyStr := keyNode.Value
	switch {
	case excludedKeys.MatchString(keyStr):
		return "", false, nil
	case kind == secretKind && (keyStr == dataMember || keyStr == stringDataMember):
		return "", true, w.walkSecretMembers(valueNode, kind, keyStr, map[*yaml.Node]bool{})
	case passwordKeys.MatchString(keyStr):
		return MaskPassword, true, nil
	case tokenKeys.MatchString(keyStr):
		return MaskToken, true, nil
	case keyStr == valueMember && w.sensitiveParamContext(mapping):
		return MaskPassword, true, nil
	default:
		return "", false, nil
	}
}

// maskedKey masks a scalar string key's content literals; other keys are
// returned unchanged.
func (w *yamlWalker) maskedKey(keyNode *yaml.Node) string {
	if !w.identity && keyNode.Kind == yaml.ScalarNode && keyNode.Tag == strTag {
		return MaskStringValue(keyNode.Value)
	}
	return keyNode.Value
}

// walkSecretMembers masks every member of a Secret data:/stringData:
// mapping (data -> [REDACTED-BASE64], stringData -> ********). Aliases
// are resolved so `data: *anchor` behaves like an inline mapping, and
// merge keys (<<) are resolved recursively with the SAME mask -- parity
// with redact_struct.py, whose loader flattened merges so merged values
// reached the Secret masking path (CodeRabbit r4987802099).
func (w *yamlWalker) walkSecretMembers(valueNode *yaml.Node, kind, secretDataKey string, visited map[*yaml.Node]bool) error {
	mask := MaskBase64
	if secretDataKey == stringDataMember {
		mask = MaskPassword
	}
	resolved := valueNode
	if resolved.Kind == yaml.AliasNode {
		resolved = resolved.Alias
	}
	switch resolved.Kind {
	case yaml.MappingNode:
		if visited[resolved] {
			return nil
		}
		visited[resolved] = true
		return w.maskSecretMapping(resolved, kind, secretDataKey, mask, visited)
	case yaml.SequenceNode:
		for _, item := range resolved.Content {
			if err := w.walkSecretMembers(item, kind, secretDataKey, visited); err != nil {
				return err
			}
		}
		return nil
	default:
		// Non-mapping data (a scalar or unexpected shape): fall through
		// to the generic walk so it is still redacted.
		return w.walk(valueNode, kind)
	}
}

func (w *yamlWalker) maskSecretMapping(resolved *yaml.Node, kind, secretDataKey, mask string, visited map[*yaml.Node]bool) error {
	if err := w.checkDuplicateKeys(resolved); err != nil {
		return err
	}
	w.maskComments(resolved)
	seen := map[string]bool{}
	for i := 0; i+1 < len(resolved.Content); i += 2 {
		keyNode := resolved.Content[i]
		member := resolved.Content[i+1]
		if keyNode.Tag == mergeTag {
			// merged members are Secret data too
			if err := w.walkSecretMembers(member, kind, secretDataKey, visited); err != nil {
				return err
			}
			continue
		}
		if keyNode.Kind != yaml.ScalarNode || !standardScalarTags[keyNode.Tag] {
			// Opaque Secret data keys (!!binary, custom tags) must not
			// silently pass through -- fall back to the free-text rules.
			return fmt.Errorf("%w: secret data key with tag %q", errUnmaskableTag, keyNode.Tag)
		}
		newKey := uniqueYAMLKey(seen, w.maskedKey(keyNode))
		w.applyKey(keyNode, newKey)
		w.maskComments(keyNode)
		w.maskComments(member)
		if member.Kind == yaml.ScalarNode && (member.Tag == strTag || member.Tag == binaryTag) {
			w.replaceScalar(member, mask)
			continue
		}
		if err := w.walk(member, kind); err != nil {
			return err
		}
	}
	return nil
}

// sensitiveParamContext reports whether a mapping's value: member sits
// next to a sensitive parameter reference: either a sibling KEY whose
// name looks sensitive (password_hint: ..., value: ...) or a Tekton-style
// name: member whose VALUE looks sensitive
// (- name: REDIS_PASSWORD / value: ...).
func (w *yamlWalker) sensitiveParamContext(node *yaml.Node) bool {
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		valueNode := node.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode || keyNode.Value == valueMember {
			continue
		}
		if excludedKeys.MatchString(keyNode.Value) {
			continue
		}
		if paramNameKeys.MatchString(keyNode.Value) {
			return true
		}
		if keyNode.Value == nameMember &&
			valueNode.Kind == yaml.ScalarNode && valueNode.Tag == strTag &&
			paramNameKeys.MatchString(valueNode.Value) &&
			!excludedKeys.MatchString(valueNode.Value) {
			return true
		}
	}
	return false
}

// checkDuplicateKeys enforces per-mapping-node uniqueness of explicit
// keys. Merge keys (<<) are skipped in the pre-check of the OUTER mapping
// and their sources are checked recursively -- per-mapping uniqueness, so
// a legal explicit override of a merged key at the outer level still
// passes (CodeRabbit r4987802099/r4989011472: an INLINE merge source and
// each member of a merge SEQUENCE are checked for duplicates among their
// OWN explicit keys).
func (w *yamlWalker) checkDuplicateKeys(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return nil
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		valueNode := node.Content[i+1]
		if keyNode.Tag == mergeTag {
			if err := w.checkMergeSourceDupes(valueNode); err != nil {
				return err
			}
			continue
		}
		identity := nodeIdentity(keyNode)
		if seen[identity] {
			return fmt.Errorf("%w: duplicate mapping key %q", ErrDuplicateMembers, keyNode.Value)
		}
		seen[identity] = true
	}
	return nil
}

// checkMergeSourceDupes checks a merge value (alias, mapping, or sequence
// of mappings) for duplicates among its OWN explicit keys.
func (w *yamlWalker) checkMergeSourceDupes(valueNode *yaml.Node) error {
	resolved := valueNode
	if resolved.Kind == yaml.AliasNode {
		resolved = resolved.Alias
	}
	switch resolved.Kind {
	case yaml.MappingNode:
		return w.checkDuplicateKeys(resolved)
	case yaml.SequenceNode:
		for _, item := range resolved.Content {
			target := item
			if target.Kind == yaml.AliasNode {
				target = target.Alias
			}
			if target.Kind == yaml.MappingNode {
				if err := w.checkDuplicateKeys(target); err != nil {
					return err
				}
			}
		}
		return nil
	default:
		return nil
	}
}

// nodeIdentity yields a comparable identity for a mapping key node
// (scalar value, or tag+value for non-scalar keys).
func nodeIdentity(node *yaml.Node) string {
	if node.Kind == yaml.ScalarNode {
		return node.Value
	}
	return node.Tag + "\x00" + node.Value
}

// replaceScalar overwrites a scalar node with a mask constant. The mask
// literals are plain-safe strings, so style resets to plain.
func (w *yamlWalker) replaceScalar(node *yaml.Node, mask string) {
	if node.Kind == yaml.AliasNode {
		w.replaceScalar(node.Alias, mask)
		return
	}
	node.Kind = yaml.ScalarNode
	node.Tag = strTag
	node.Value = mask
	node.Style = 0
	node.Content = nil
}

// applyKey writes the (possibly masked, possibly suffixed) key while
// preserving the key node's comments.
func (w *yamlWalker) applyKey(keyNode *yaml.Node, newKey string) {
	if newKey != keyNode.Value {
		keyNode.Value = newKey
	}
}

// maskComments masks credentials in a node's attached comments
// (HeadComment, LineComment, FootComment). PyYAML DROPPED comments, which
// forced the #2880 comment sweep to strip every comment from any YAML
// file whose comments merely mentioned a pattern; masking in place keeps
// the diagnostic context and removes that over-mask residual.
func (w *yamlWalker) maskComments(node *yaml.Node) {
	if w.identity {
		return
	}
	if node.HeadComment != "" {
		node.HeadComment = MaskStringValue(node.HeadComment)
	}
	if node.LineComment != "" {
		node.LineComment = MaskStringValue(node.LineComment)
	}
	if node.FootComment != "" {
		node.FootComment = MaskStringValue(node.FootComment)
	}
}

func uniqueYAMLKey(seen map[string]bool, key string) string {
	if !seen[key] {
		seen[key] = true
		return key
	}
	// Distinct input keys can redact to the SAME placeholder; append a
	// deterministic counter on collision. The suffix cannot rematch a
	// content pattern, so masked output stays idempotent.
	n := 1
	for {
		candidate := fmt.Sprintf("%s__%d", key, n)
		if !seen[candidate] {
			seen[candidate] = true
			return candidate
		}
		n++
	}
}
