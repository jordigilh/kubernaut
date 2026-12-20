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
	"regexp"
	"strings"
	"time"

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
// fail as PARSE failures (exit 2) so the caller falls back to the
// free-text rules, which mask the content -- parity with redact_struct.py,
// whose safe_load raised ConstructorError on unknown tags. Opaque
// !!binary content outside Secret data ABORTS fail-closed instead
// (exit 3): the free-text rules cannot decode a base64 blob.
func RedactYAML(text string, identity bool) (string, ParseOutcome, error) {
	decoder := yaml.NewDecoder(strings.NewReader(text))
	var buf bytes.Buffer
	docs := 0
	var parseFailure error
	for {
		var doc yaml.Node
		err := decoder.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// A stream decode error cannot be recovered from (the
			// decoder cannot resync mid-stream).
			if parseFailure == nil {
				parseFailure = fmt.Errorf("parse failure: %w", err)
			}
			break
		}
		encoded, outcome, err := redactYAMLDocument(&doc, identity)
		if err != nil {
			// Exit 2 for THIS document defers, not aborts: a later
			// document may carry a binary refusal (exit 3), which has
			// precedence across the whole stream (CodeRabbit PR #2893
			// round 3) -- otherwise the fallback would ship the later
			// document's opaque content. Exit 3 and exit 4 abort
			// immediately: both outrank any deferred exit-2.
			if !deferDocError(outcome, err, &parseFailure) {
				continue
			}
			return "", outcome, err
		}
		if docs > 0 {
			buf.WriteString("---\n")
		}
		buf.Write(encoded)
		docs++
	}
	if parseFailure != nil {
		return "", OutcomeParseFailure, parseFailure
	}
	if docs == 0 {
		return "", OutcomeParseFailure, fmt.Errorf("parse failure: no YAML document in input")
	}
	return buf.String(), OutcomeOK, nil
}

// deferDocError records a per-document walk error; it returns true when
// the stream must abort immediately (exit 3/4 outrank a deferred exit-2).
func deferDocError(outcome ParseOutcome, err error, parseFailure *error) bool {
	if outcome == OutcomeParseFailure {
		if *parseFailure == nil {
			*parseFailure = err
		}
		return false
	}
	return true
}

func redactYAMLDocument(doc *yaml.Node, identity bool) ([]byte, ParseOutcome, error) {
	walker := &yamlWalker{
		identity:      identity,
		visited:       map[visitKey]bool{},
		preDone:       map[*yaml.Node]bool{},
		anchorRenames: map[string]string{},
		usedAnchors:   map[string]bool{},
	}
	err := walker.walk(doc, "")
	if err == nil {
		// Deferred exit-2 errors surface only when no exit-3 refusal
		// was encountered (refusal has precedence).
		err = walker.deferredErr
	}
	if errors.Is(err, errUnmaskableTag) && walker.sawSecretBinary {
		// The file would fall back to free text, which cannot decode
		// the exempted Secret-data binary -- escalate to a refusal.
		err = errBinaryRefusal
	}
	if err != nil {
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
		// Exit 3: unexpected error, or a deliberate fail-closed
		// refusal (errBinaryRefusal) -- a file that parses but cannot
		// be redacted must never be claimed sanitized.
		return nil, OutcomeOK, fmt.Errorf("redaction failure: %w", err)
	}
	encoded, err := yaml.Marshal(doc)
	if err != nil {
		return nil, OutcomeOK, fmt.Errorf("redaction failure: re-encode: %w", err)
	}
	return encoded, OutcomeOK, nil
}

// errUnmaskableTag reports a scalar or key whose tag the pattern engine
// cannot reason about (custom tags, non-scalar keys): the document must
// fall back to the free-text rules. The message NEVER includes the
// offending content (CWE-532: failure diagnostics are operator-visible).
var errUnmaskableTag = errors.New("scalar or key carries a tag that cannot be structurally masked")

// errBinaryRefusal reports opaque !!binary content outside Secret
// data/stringData: the free-text rules cannot decode a base64 blob, so
// the run must ABORT fail-closed (exit 3) rather than fall back.
var errBinaryRefusal = errors.New("!!binary content cannot be structurally masked")

// standardScalarTags are the yaml.v3-resolved tags whose content the
// pattern engine can treat as text or safely ignore (dates, numbers,
// booleans, nulls carry no free-form credential text) -- PROVIDED the
// value actually validates against the tag; yaml.v3's Node API does not
// check that itself (CodeRabbit PR #2893: `x: !!int sk-proj-...` parses
// and would ship).
var standardScalarTags = map[string]bool{
	"!!str":       true,
	"!!bool":      true,
	"!!int":       true,
	"!!float":     true,
	"!!null":      true,
	"!!timestamp": true,
}

// checkScalarTag enforces the tag policy for scalars in VALUE position.
// Content is never included in the returned error.
func checkScalarTag(node *yaml.Node) error {
	if !standardScalarTags[node.Tag] {
		// Custom tags (!mytag ...) and !!binary: PyYAML's safe_load
		// raised ConstructorError on unknown tags, sending the file to
		// the free-text fallback; silently passing the content through
		// would be a leak regression.
		return fmt.Errorf("%w: %s", errUnmaskableTag, node.Tag)
	}
	return nil
}

// checkKeyTag enforces the tag policy for scalars in KEY position.
// !!binary keys ABORT (exit 3): a base64 blob as a key can hide anything
// and the free-text fallback cannot decode it. Custom tags fall back
// (exit 2) like custom-tagged values.
func checkKeyTag(node *yaml.Node) error {
	if node.Tag == binaryTag {
		return errBinaryRefusal
	}
	if !standardScalarTags[node.Tag] {
		return fmt.Errorf("%w: mapping key with tag %s", errUnmaskableTag, node.Tag)
	}
	return nil
}

// scalarValueMatchesTag validates an explicitly tagged scalar's value
// against its tag (the Node API accepts `!!int not-a-number` without
// error; masking would skip it and ship the content). Integers are
// validated by SYNTAX (yaml 1.1 integers are unbounded and PyYAML
// accepted them; yaml.v3's typed decoders reject values above int64,
// which would falsely route legitimate huge ints to the fallback --
// CodeRabbit PR #2893 round 2).
var yamlIntRe = regexp.MustCompile(`^[-+]?(0[xX][0-9a-fA-F_]+|0[oO][0-7_]+|0[bB][01_]+|[0-9][0-9_]*)$`)

func scalarValueMatchesTag(node *yaml.Node) bool {
	switch node.Tag {
	case "!!int":
		return yamlIntRe.MatchString(node.Value)
	case "!!float":
		var v float64
		return node.Decode(&v) == nil
	case "!!bool":
		var v bool
		return node.Decode(&v) == nil
	case "!!null":
		var v any
		return node.Decode(&v) == nil
	case "!!timestamp":
		var v time.Time
		return node.Decode(&v) == nil
	default:
		return true
	}
}

// validateTaggedScalar rejects a non-string scalar whose value does not
// validate against its declared tag -- it would skip content masking and
// ship the raw value.
func validateTaggedScalar(node *yaml.Node) error {
	if err := checkScalarTag(node); err != nil {
		return err
	}
	if !scalarValueMatchesTag(node) {
		return fmt.Errorf("%w: %s value does not validate", errUnmaskableTag, node.Tag)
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
	// preDone marks nodes whose comments/anchors were already
	// pre-processed: walk() can enter a node multiple times (e.g. an
	// anchored value reached both directly and through its alias), and
	// re-running maskAnchor would treat the already-renamed anchor name
	// as a new original (CodeRabbit PR #2893 round 2).
	preDone map[*yaml.Node]bool
	// deferredErr holds the first exit-2 (unmaskable-tag) error while
	// the walk continues, so an exit-3 binary refusal encountered LATER
	// in the same document still wins (CodeRabbit PR #2893 round 2:
	// otherwise a custom tag before the binary key routed the whole
	// file to the free-text fallback, which cannot inspect decoded
	// binary content).
	deferredErr error
	// sawSecretBinary records that an identity-mode Secret-data binary
	// was exempted by walkScalar. If the file ALSO carries a deferred
	// exit-2 error, the pipeline would fall back to free text and ship
	// that binary, so the deferral escalates to a refusal (round 3).
	sawSecretBinary bool
	// anchorRenames keeps anchor renames collision-free and consistent
	// between the anchor definition and every alias referencing it.
	anchorRenames map[string]string
	usedAnchors   map[string]bool
}

// deferUnmaskable records an exit-2 error for the end of the walk and
// tells the caller to skip the node; binary refusals stay fatal.
func (w *yamlWalker) deferUnmaskable(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errBinaryRefusal) {
		return err
	}
	if w.deferredErr == nil {
		w.deferredErr = err
	}
	return nil
}

// effectiveKind resolves the mapping's effective kind the way PyYAML's
// flattening loader did: a literal scalar kind: member wins; otherwise
// merge sources are followed in order (CodeRabbit PR #2893: a Secret
// whose kind arrives via `<<:` must still mask its data members); else
// the inherited kind applies.
func effectiveKind(node *yaml.Node, inheritedKind string, inProgress map[*yaml.Node]bool) string {
	if node.Kind != yaml.MappingNode {
		return inheritedKind
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		if keyNode.Kind == yaml.ScalarNode && keyNode.Value == kindMember {
			valueNode := resolveAlias(node.Content[i+1])
			if valueNode.Kind == yaml.ScalarNode && valueNode.Tag == strTag {
				return valueNode.Value
			}
		}
	}
	if inProgress[node] {
		return inheritedKind // cyclic merge: no new information
	}
	inProgress[node] = true
	defer delete(inProgress, node)
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Tag != mergeTag {
			continue
		}
		// Merge SEQUENCES are flattened in order (PyYAML parity):
		// earlier sources take precedence, and the kind may arrive
		// through any of them (CodeRabbit PR #2893 round 2).
		for _, target := range mergeTargets(node.Content[i+1]) {
			if kind := effectiveKind(target, "", inProgress); kind != "" {
				return kind
			}
		}
	}
	return inheritedKind
}

// mergeTargets resolves a merge value into its source mappings: a single
// mapping/alias, or each mapping member of a sequence.
func mergeTargets(valueNode *yaml.Node) []*yaml.Node {
	resolved := resolveAlias(valueNode)
	switch resolved.Kind {
	case yaml.MappingNode:
		return []*yaml.Node{resolved}
	case yaml.SequenceNode:
		var targets []*yaml.Node
		for _, item := range resolved.Content {
			target := resolveAlias(item)
			if target.Kind == yaml.MappingNode {
				targets = append(targets, target)
			}
		}
		return targets
	default:
		return nil
	}
}

// resolveAlias follows an alias node to its target (no-op for others).
func resolveAlias(node *yaml.Node) *yaml.Node {
	for node != nil && node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	return node
}

func (w *yamlWalker) visitOnce(node *yaml.Node, kind string) bool {
	key := visitKey{node, kind}
	if w.visited[key] {
		return false
	}
	w.visited[key] = true
	return true
}

// preMask applies the pre-dispatch masking (comments + anchor) to a node
// the merge branches would otherwise bypass: a merge KEY is never walked,
// and the Secret-data merge branch resolves the alias before visiting it,
// so the ORIGINAL alias node's comments/anchor never masked (CodeRabbit
// PR #2893 round 4 follow-up). preDone marks the node so a later walk()
// re-entry cannot re-rename its anchor.
func (w *yamlWalker) preMask(node *yaml.Node) {
	if node == nil || w.preDone[node] {
		return
	}
	w.preDone[node] = true
	w.maskComments(node)
	w.maskAnchor(node)
}

func (w *yamlWalker) walk(node *yaml.Node, inheritedKind string) error {
	if node == nil {
		return nil
	}
	// Every node's attached comments and anchor identifier are masked
	// wherever they hang, exactly once per node (walk() can re-enter a
	// node -- an anchored value reached both directly and through its
	// alias -- and re-running maskAnchor would rename the renamed).
	// Masking is applied to identity==false only -- the identity dump is
	// compared and discarded, never shipped.
	if !w.preDone[node] {
		w.preDone[node] = true
		w.maskComments(node)
		w.maskAnchor(node)
	}
	switch node.Kind {
	case yaml.DocumentNode:
		if !w.visitOnce(node, inheritedKind) || len(node.Content) == 0 {
			return nil
		}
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
		return w.walkScalar(node, inheritedKind)
	default: // zero Kind (empty document content) and anything else
		return nil
	}
}

func (w *yamlWalker) walkSequence(node *yaml.Node, inheritedKind string) error {
	for _, item := range node.Content {
		if err := w.walk(item, inheritedKind); err != nil {
			return err
		}
	}
	return nil
}

// walkScalar enforces the scalar-tag policy and masks string content.
//
// Tag policy: an opaque base64 blob (!!binary) outside a Secret
// data/stringData member cannot be guaranteed masked by any content
// pattern -- it ABORTS fail-closed (exit 3) in BOTH modes, with
// precedence over any deferred exit-2 error, so a custom tag earlier in
// the file cannot route the binary content into the free-text fallback
// (PyYAML's dumper could not represent bytes either -> run aborts).
// Under a Secret kind, identity mode skips the gate so the Secret-data
// !!binary masking stays reachable through sanitize-all.sh's
// identity-first pipeline (the dump is only compared, never shipped);
// redact mode refuses here only for NESTED binaries (direct members are
// masked structurally before this walk). Any other non-standard tag
// (custom !mytag) is DEFERRED as a parse failure in both modes --
// PyYAML's safe_load raised ConstructorError here, sending the file to
// the free-text fallback; passing the content through verbatim would be
// a leak regression. Standard non-string tags (!!int etc.) must VALIDATE
// against their value, or they fall back too.
func (w *yamlWalker) walkScalar(node *yaml.Node, kind string) error {
	if node.Tag == binaryTag {
		if w.identity && kind == secretKind {
			// Clean-file pipeline exemption: identity succeeds so the
			// redact pass can mask this member. If a deferred exit-2
			// error also exists the file falls back instead, and the
			// fallback would ship this binary -- redactYAMLDocument
			// escalates to a refusal when it sees this flag.
			w.sawSecretBinary = true
			return nil
		}
		// Content is intentionally absent from the error (CWE-532).
		return errBinaryRefusal
	}
	if node.Tag != strTag {
		return w.deferUnmaskable(validateTaggedScalar(node)) // dates, numbers, booleans, nulls pass
	}
	if !w.identity {
		node.Value = MaskStringValue(node.Value)
	}
	return nil
}

// checkMemberKey enforces the key-tag policy shared by generic and
// Secret-data mappings: merge keys are handled by the caller; non-scalar
// and custom-tagged keys fall back to the free-text rules; !!binary keys
// abort fail-closed; standard non-string tags must validate against
// their value.
func (w *yamlWalker) checkMemberKey(keyNode *yaml.Node) error {
	if keyNode.Kind != yaml.ScalarNode {
		return fmt.Errorf("%w: non-scalar mapping key", errUnmaskableTag)
	}
	if err := checkKeyTag(keyNode); err != nil {
		return err
	}
	if keyNode.Tag != strTag {
		return validateTaggedScalar(keyNode)
	}
	return nil
}

// walkMapping redacts a mapping node. Sibling-aware rules (Tekton
// name/value params, Secret kind/data) use this mapping's EFFECTIVE kind
// (merge-resolved, PyYAML flattening parity). Decisions use the ORIGINAL
// key; the written key has secret literals masked, disambiguated on
// collision (CodeRabbit r4989011468).
func (w *yamlWalker) walkMapping(node *yaml.Node, inheritedKind string) error {
	kind := effectiveKind(node, inheritedKind, map[*yaml.Node]bool{})
	if err := w.checkDuplicateKeys(node, map[*yaml.Node]bool{}); err != nil {
		return err
	}

	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		valueNode := node.Content[i+1]

		// Merge keys (<<) are walked with the OUTER kind context so a
		// Secret's merged data members mask exactly as flattened
		// members did in redact_struct.py (PyYAML flattened merges, so
		// the outer kind applied to merged values).
		if keyNode.Tag == mergeTag {
			// Merge keys' own comments and the ORIGINAL alias/value
			// node's comments/anchor mask here: the resolved target is
			// walked separately, and neither node passes through the
			// generic member path below (CodeRabbit PR #2893 round-5
			// follow-up).
			w.preMask(keyNode)
			w.preMask(valueNode)
			if err := w.walkMergeMember(valueNode, kind); err != nil {
				return err
			}
			continue
		}

		skip, fatal := w.checkMemberKeyDeferred(keyNode, valueNode, kind)
		if fatal != nil {
			return fatal
		}
		if skip {
			continue
		}

		// Comments attach to key and value nodes too (a leading
		// document comment lands on the first key's HeadComment); mask
		// them wherever they hang.
		w.maskComments(keyNode)
		w.maskComments(valueNode)

		newKey := w.maskedKey(keyNode)
		newKey = uniqueYAMLKey(seen, newKey)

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
		if err := w.walk(valueNode, w.memberWalkKind(kind, keyNode, inheritedKind)); err != nil {
			return err
		}
	}
	return nil
}

// memberWalkKind returns the kind context for a member's generic walk:
// Secret data/stringData members inherit the mapping's effective kind so
// the binary-tag gate in walkScalar sees the Secret context (in identity
// mode redactMember returns early; without this, direct !!binary members
// refused in identity too and the pipeline never reached the redact-mode
// masking -- CodeRabbit PR #2893 round 2).
func (w *yamlWalker) memberWalkKind(kind string, keyNode *yaml.Node, inheritedKind string) string {
	if kind == secretKind && (keyNode.Value == dataMember || keyNode.Value == stringDataMember) {
		return kind
	}
	return inheritedKind
}

// checkMemberKeyDeferred wraps checkMemberKey with the walker's error
// precedence: binary refusals are fatal (exit 3), unmaskable keys defer
// the exit-2 error and skip the member (the whole file falls back). A
// skipped member's VALUE subtree is scanned for binary content first:
// the free-text fallback cannot decode a base64 blob, so a refusal in
// the subtree must outrank the deferred fallback (CodeRabbit PR #2893
// round 3: `!mytag key: !!binary secret` previously shipped).
func (w *yamlWalker) checkMemberKeyDeferred(keyNode, valueNode *yaml.Node, kind string) (skip bool, fatal error) {
	if err := w.checkMemberKey(keyNode); err != nil {
		if errors.Is(err, errBinaryRefusal) {
			return true, err
		}
		if w.subtreeRefusesBinary(valueNode, kind, map[*yaml.Node]bool{}) {
			return true, errBinaryRefusal
		}
		_ = w.deferUnmaskable(err)
		return true, nil
	}
	return false, nil
}

// subtreeRefusesBinary reports whether a value subtree contains an
// opaque !!binary scalar. The scan is STRICT (no Secret exemption): the
// member being scanned is about to be SKIPPED, so its subtree will never
// reach the structural masking path, and the free-text fallback cannot
// decode a base64 blob (CodeRabbit PR #2893 round 3). The scan is
// read-only, kind-aware (Secret data/stringData members inherit the
// mapping's effective kind), and cycle-guarded.
func (w *yamlWalker) subtreeRefusesBinary(node *yaml.Node, kind string, seen map[*yaml.Node]bool) bool {
	node = resolveAlias(node)
	if node == nil || seen[node] {
		return false
	}
	switch node.Kind {
	case yaml.ScalarNode:
		return node.Tag == binaryTag
	case yaml.MappingNode:
		seen[node] = true
		defer delete(seen, node)
		return w.binaryInMappingChildren(node, kind, seen)
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if w.subtreeRefusesBinary(item, kind, seen) {
				return true
			}
		}
		return false
	default: // DocumentNode, AliasNode (resolved above), and others carry no scalars
		return false
	}
}

// binaryInMappingChildren scans a mapping's member KEYS and values for
// opaque binaries; Secret data/stringData members inherit the effective
// kind. Keys are scanned too: a binary-tagged key in a nested mapping
// would otherwise escape both the skip-path scan and the normal
// checkKeyTag gate (CodeRabbit PR #2893 round 4).
func (w *yamlWalker) binaryInMappingChildren(node *yaml.Node, kind string, seen map[*yaml.Node]bool) bool {
	eff := effectiveKind(node, kind, map[*yaml.Node]bool{})
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		valueNode := node.Content[i+1]
		if keyNode.Kind == yaml.ScalarNode && keyNode.Tag == binaryTag {
			return true
		}
		if keyNode.Tag == mergeTag {
			for _, target := range mergeTargets(valueNode) {
				if w.subtreeRefusesBinary(target, eff, seen) {
					return true
				}
			}
			continue
		}
		if w.subtreeRefusesBinary(valueNode, w.memberWalkKind(eff, keyNode, eff), seen) {
			return true
		}
	}
	return false
}

// walkMergeMember masks and walks a merge value under the outer kind.
func (w *yamlWalker) walkMergeMember(valueNode *yaml.Node, kind string) error {
	w.maskComments(valueNode)
	return w.walk(valueNode, kind)
}

// redactMember decides the member's value treatment. It returns the mask
// constant to replace the value with ("" = keep walking), whether the
// member was handled here (no generic walk needed), and any error.
func (w *yamlWalker) redactMember(kind string, keyNode, valueNode, mapping *yaml.Node) (mask string, handled bool, err error) {
	if w.identity {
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
	resolved := resolveAlias(valueNode)
	switch resolved.Kind {
	case yaml.MappingNode:
		if visited[resolved] {
			return nil
		}
		visited[resolved] = true
		// The duplicate check gets its OWN in-progress set: `visited`
		// marks already-masked nodes (legitimately revisitable), and
		// conflating the two turned every Secret-data mapping into a
		// false "cyclic merge" (CodeRabbit PR #2893).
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
	if err := w.checkDuplicateKeys(resolved, map[*yaml.Node]bool{}); err != nil {
		return err
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(resolved.Content); i += 2 {
		keyNode := resolved.Content[i]
		member := resolveAlias(resolved.Content[i+1])
		if keyNode.Tag == mergeTag {
			// merged members are Secret data too; the merge key's and
			// the ORIGINAL alias/value node's comments/anchor mask
			// here -- walkSecretMembers operates on the RESOLVED
			// target and never sees this node (CodeRabbit PR #2893
			// round-5 follow-up).
			w.preMask(keyNode)
			w.preMask(resolved.Content[i+1])
			if err := w.walkSecretMembers(member, kind, secretDataKey, visited); err != nil {
				return err
			}
			continue
		}
		skip, fatal := w.checkMemberKeyDeferred(keyNode, resolved.Content[i+1], kind)
		if fatal != nil {
			return fatal
		}
		if skip {
			continue
		}
		w.maskComments(keyNode)
		w.maskComments(resolved.Content[i+1])
		newKey := uniqueYAMLKey(seen, w.maskedKey(keyNode))
		w.applyKey(keyNode, newKey)
		if member.Kind == yaml.ScalarNode && (member.Tag == strTag || member.Tag == binaryTag) {
			w.replaceScalar(resolved.Content[i+1], mask)
			// The replaced value's attached comments described the
			// secret; they cannot be pattern-masked reliably, so they
			// are dropped -- parity with redact_struct.py, whose
			// rewrite dropped them (CodeRabbit PR #2893 round 2).
			clearNodeComments(resolved.Content[i+1])
			continue
		}
		if err := w.walk(resolved.Content[i+1], kind); err != nil {
			return err
		}
	}
	return nil
}

// sensitiveNameMember reports whether a Tekton-style name: member carries
// a sensitive-looking scalar value.
func sensitiveNameMember(keyNode, valueNode *yaml.Node) bool {
	return keyNode.Kind == yaml.ScalarNode && keyNode.Value == nameMember &&
		valueNode.Kind == yaml.ScalarNode && valueNode.Tag == strTag &&
		paramNameKeys.MatchString(valueNode.Value) &&
		!excludedKeys.MatchString(valueNode.Value)
}

// sensitiveParamContext reports whether a mapping's value: member sits
// next to a sensitive parameter reference: either a sibling KEY whose
// name looks sensitive (password_hint: ..., value: ...) or a Tekton-style
// name: member whose VALUE looks sensitive
// (- name: REDIS_PASSWORD / value: ...). Aliases are resolved, and merge
// sources are consulted with full YAML merge PRECEDENCE (PyYAML
// flattening parity): explicit members shadow same-named merged members
// at every level, and EARLIER sources in a merge sequence shadow later
// ones -- so an effective name from the first source decides, and a
// later source's same-named member never contributes.
func (w *yamlWalker) sensitiveParamContext(node *yaml.Node) bool {
	sensitive, _ := w.sensitiveCtxKeys(node, map[*yaml.Node]bool{}, map[string]bool{})
	return sensitive
}

// sensitiveCtxKeys walks a mapping's effective members under merge
// precedence and returns whether any sibling is sensitive, plus the
// mapping's EFFECTIVE member keys (explicit non-shadowed members plus
// merged ones) so callers can shadow later merge sources correctly.
func (w *yamlWalker) sensitiveCtxKeys(node *yaml.Node, inProgress map[*yaml.Node]bool, shadowed map[string]bool) (bool, map[string]bool) {
	if node.Kind != yaml.MappingNode || inProgress[node] {
		return false, nil
	}
	inProgress[node] = true
	defer delete(inProgress, node)

	keys := map[string]bool{}
	for k := range shadowed {
		keys[k] = true
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		if keyNode.Kind == yaml.ScalarNode && keyNode.Tag != mergeTag {
			keys[keyNode.Value] = true
		}
	}

	if sensitive, effectiveKeys := w.checkExplicitSiblings(node, shadowed, keys); sensitive {
		return true, effectiveKeys
	}
	return w.checkMergeSources(node, keys, inProgress)
}

// checkExplicitSiblings evaluates a mapping's non-merge members against
// the sensitivity rules, skipping members shadowed by outer explicit
// keys (they are overridden merged members from this perspective).
func (w *yamlWalker) checkExplicitSiblings(node *yaml.Node, shadowed, keys map[string]bool) (bool, map[string]bool) {
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		if keyNode.Tag == mergeTag || keyNode.Kind != yaml.ScalarNode {
			continue
		}
		if shadowed[keyNode.Value] {
			continue // an outer explicit member overrides this merged one
		}
		valueNode := resolveAlias(node.Content[i+1])
		if sensitiveSiblingKey(keyNode, valueNode) {
			return true, keys
		}
	}
	return false, keys
}

// checkMergeSources evaluates the mapping's merge sources IN ORDER with
// a cumulative shadow set: keys contributed by earlier sources shadow
// same-named members of later sources (yaml merge precedence).
func (w *yamlWalker) checkMergeSources(node *yaml.Node, keys map[string]bool, inProgress map[*yaml.Node]bool) (bool, map[string]bool) {
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Tag != mergeTag {
			continue
		}
		for _, target := range mergeTargets(node.Content[i+1]) {
			sensitive, targetKeys := w.sensitiveCtxKeys(target, inProgress, keys)
			if sensitive {
				return true, keys
			}
			for k := range targetKeys {
				keys[k] = true // later sources see earlier sources' keys as shadows
			}
		}
	}
	return false, keys
}

// sensitiveSiblingKey reports whether a non-value sibling member of a
// Tekton-style mapping makes its value: sensitive: a key whose own name
// looks sensitive, or a name: member whose value does.
func sensitiveSiblingKey(keyNode, valueNode *yaml.Node) bool {
	if keyNode.Kind != yaml.ScalarNode || keyNode.Value == valueMember {
		return false
	}
	if excludedKeys.MatchString(keyNode.Value) {
		return false
	}
	if paramNameKeys.MatchString(keyNode.Value) {
		return true
	}
	return sensitiveNameMember(keyNode, valueNode)
}

// checkDuplicateKeys enforces per-mapping-node uniqueness of explicit
// keys. Merge keys (<<) are skipped in the pre-check of the OUTER mapping
// and their sources are checked recursively -- per-mapping uniqueness, so
// a legal explicit override of a merged key at the outer level still
// passes (CodeRabbit r4987802099/r4989011472: an INLINE merge source and
// each member of a merge SEQUENCE are checked for duplicates among their
// OWN explicit keys). A merge that points back to its own mapping (a
// cyclic node graph) returns ErrDuplicateMembers instead of recursing
// without exit (CodeRabbit PR #2893: the runtime's fatal stack-limit
// error is not a panic and cannot be recovered).
func (w *yamlWalker) checkDuplicateKeys(node *yaml.Node, inProgress map[*yaml.Node]bool) error {
	if node.Kind != yaml.MappingNode {
		return nil
	}
	if inProgress[node] {
		return fmt.Errorf("%w: cyclic merge", ErrDuplicateMembers)
	}
	inProgress[node] = true
	defer delete(inProgress, node)

	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		valueNode := node.Content[i+1]
		if keyNode.Tag == mergeTag {
			if err := w.checkMergeSourceDupes(valueNode, inProgress); err != nil {
				return err
			}
			continue
		}
		identity := nodeIdentity(keyNode)
		if seen[identity] {
			// The key's text is intentionally absent (CWE-532).
			return fmt.Errorf("%w: duplicate mapping key", ErrDuplicateMembers)
		}
		seen[identity] = true
	}
	return nil
}

// checkMergeSourceDupes checks a merge value (alias, mapping, or sequence
// of mappings) for duplicates among its OWN explicit keys.
func (w *yamlWalker) checkMergeSourceDupes(valueNode *yaml.Node, inProgress map[*yaml.Node]bool) error {
	resolved := resolveAlias(valueNode)
	switch resolved.Kind {
	case yaml.MappingNode:
		return w.checkDuplicateKeys(resolved, inProgress)
	case yaml.SequenceNode:
		for _, item := range resolved.Content {
			target := resolveAlias(item)
			if target.Kind == yaml.MappingNode {
				if err := w.checkDuplicateKeys(target, inProgress); err != nil {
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

// clearNodeComments drops a node's attached comments (following aliases
// to the overwritten target). Used when a Secret-data value is replaced
// wholesale: its comments described the secret and cannot be
// pattern-masked reliably.
func clearNodeComments(node *yaml.Node) {
	for node != nil {
		node.HeadComment = ""
		node.LineComment = ""
		node.FootComment = ""
		if node.Kind != yaml.AliasNode {
			return
		}
		node = node.Alias
	}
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

// maskAnchor masks credentials in a node's anchor identifier (and an
// alias node's reference name). Renaming is consistent (the same map
// entry is used for the anchor definition and every alias referencing
// it -- alias resolution is by node pointer, so the emitted names stay
// coherent) and collision-free: two distinct anchors that mask to the
// same string get deterministic distinct suffixes, so the re-serialized
// document remains unambiguous when re-parsed. Masked names are
// sanitized to yaml's anchor identifier charset -- MaskStringValue can
// emit "[REDACTED]", and marshal rejects brackets in anchor names.
func (w *yamlWalker) maskAnchor(node *yaml.Node) {
	if w.identity {
		return
	}
	if node.Anchor != "" {
		node.Anchor = w.renamedAnchor(node.Anchor)
	}
	if node.Kind == yaml.AliasNode && node.Value != "" {
		node.Value = w.renamedAnchor(node.Value)
	}
}

func (w *yamlWalker) renamedAnchor(original string) string {
	if renamed, ok := w.anchorRenames[original]; ok {
		return renamed
	}
	candidate := sanitizeAnchorName(MaskStringValue(original))
	for n := 1; w.usedAnchors[candidate]; n++ {
		candidate = fmt.Sprintf("%s_%d", sanitizeAnchorName(MaskStringValue(original)), n)
	}
	w.anchorRenames[original] = candidate
	w.usedAnchors[candidate] = true
	return candidate
}

// sanitizeAnchorName replaces every character outside yaml's anchor
// identifier set with an underscore.
func sanitizeAnchorName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "redacted"
	}
	return b.String()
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
