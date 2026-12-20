#!/usr/bin/env python3
"""Kubernaut Must-Gather structural redaction for JSON and YAML documents.

Issue #2839 / BR-PLATFORM-001.9 (FedRAMP AU-9 -- the bundle carries
DataStorage audit-event data): replace regex-based secret masking for
structured documents with a real parser. Key-based redaction and
content-pattern masking run inside parsed string values, so document
structure, adjacent members and parseability are preserved by
construction and value boundaries are exact (a comma inside a secret is
never confused with a YAML flow-member separator, and vice versa).

sanitize-all.sh calls this script twice per structured file:
  --identity : parse and re-dump WITHOUT redaction (the semantic
               baseline; clean files keep their original bytes because
               the file is only rewritten when identity != redacted)
  (default)  : parse, redact, dump

Exit codes (the caller branches on these):
  0  success -- (possibly unchanged) document on stdout
  2  parse failure -- the file is not valid JSON/YAML; the caller falls
     back to the free-text regex rules (e.g. the clusterroles.yaml
     collector fallback pipes kubectl output through grep and can emit
     unparseable fragments)
  4  duplicate mapping members -- the caller FAILS CLOSED: the
     free-text rules cannot guarantee complete masking of what the
     parser decodes (escaped keys, block scalars)
  3  unexpected error after successful parse -- the caller fails closed:
     a file that parses but cannot be redacted must never be claimed
     sanitized (gather.sh's fail-closed gate then prevents packaging)

Masks match the free-text regex rules' masks so already-masked output is
idempotent: password-family -> "********", token-family -> "[REDACTED]",
Secret data: values -> "[REDACTED-BASE64]", private keys ->
"[REDACTED-PRIVATE-KEY]".

Boundary guarantee, scoped: key-based redaction is exact by
construction (the parser supplies key/value boundaries). Content
patterns INSIDE string values are still regex-bounded; their boundary
policy matches the free-text rules (quoted values mask through their
own closing quote, escape-aware for JSON \" and YAML ''; unquoted
values mask the complete non-space run).

Residual, accepted: PyYAML's dumper cannot preserve YAML comments, so a
YAML file that NEEDED redaction is re-dumped without comments
(clean files keep their original bytes). Files that lose comments
contained secrets; the SOC2 CC7.2 reconstruction evidence of record is
the DataStorage audit trail, not must-gather YAML comments.

Requires Python >= 3.11 (atomic groups in AUTH_NONBEARER_RE); the
must-gather image ships Python 3.12. On an older interpreter the
module fails at import and the run aborts fail-closed (no silent
under-redaction).
"""

import json
import re
import sys

import yaml

MASK_PASSWORD = "********"
MASK_TOKEN = "[REDACTED]"
MASK_BASE64 = "[REDACTED-BASE64]"
MASK_PRIVATE_KEY = "[REDACTED-PRIVATE-KEY]"

# Non-secret field names that would otherwise match a sensitive-key
# pattern. Kubernetes ServiceAccount boolean automountServiceAccountToken
# and the DataStorage metric keys password_validation_failures /
# token_expiration_time must survive verbatim (regression-tested), both
# as mapping keys and as literals inside string values.
EXCLUDED_KEYS = re.compile(
    r"(?i)^(automountServiceAccountToken|password_validation_failures"
    r"|token_expiration_time)$"
)
PROTECTED_LITERALS = [
    "automountServiceAccountToken",
    "password_validation_failures",
    "token_expiration_time",
]
PASSWORD_KEYS = re.compile(r"(?i)passwd|password|pwd|secret")
# api-key anchored at the key's end so metric names like
# api_key_rotations survive (password/token use substring matching with
# explicit exclusions; "api key" substrings are mostly metric-style
# prefixes, so the anchor is the precise form).
TOKEN_KEYS = re.compile(r"(?i)token|authorization|api[_-]?key$|^apikey$")

# Tekton/param-style siblings: a mapping with name: <sensitive> and a
# value: member (the structural equivalent of the old 9b regex rule).
PARAM_NAME_KEYS = re.compile(r"(?i)password|passwd|pwd|secret|key|token")

# Content patterns applied INSIDE every string value regardless of key.
# Boundary policy for embedded free-form text matches the log rules:
# quoted values mask through their own closing quote (escape-aware for
# JSON \" and YAML ''), unquoted values mask the complete non-space
# run, and compound credential names (service_token=, accessToken=,
# aws_secret_key=) match without a word boundary. Non-secret literals
# are protected by masking only the text between them (split-join), so
# a sentinel can never be swallowed by a mask.
PRIVATE_KEY_RE = re.compile(
    # Complete block first; a header with NO closing delimiter masks
    # through the end of the value -- parity with the free-text rule 8
    # (the architecture review caught an incomplete key block surviving
    # the structural path because it never saw an END delimiter).
    r"-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----"
    r"|-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*"
)
CONNECTION_STRING_RE = re.compile(
    r"(?i)\b(postgresql|postgres|mysql|mongodb|redis|amqp)://"
    r"([^:/@\s]+):([^@\s]+(?:@[^@\s]+)*)@"
)
KEY_LITERAL_RE = re.compile(r"\b(sk-proj-|aws-key-|user-key-)[A-Za-z0-9_-]+")
# Authorization credentials without a bearer prefix (Basic, raw tokens,
# embedded-JSON forms). The value class is bounded by QUOTES and line
# ends only: quoted embedded-JSON members after the credential survive
# (their delimiters are quotes), while commas and braces are masked
# THROUGH for exact parity with the free-text rule (never truncate a
# secret on a comma that might belong to it). Because brackets are
# part of the class, the rule re-matches its own [REDACTED] output
# stably -- masked output is idempotent. Bearer forms are excluded via
# a lookahead guarded by atomic groups -- the engine cannot backtrack
# the separator whitespace to dodge it -- so the header rule below
# owns them and keeps the `Bearer` keyword visible. NOTE: the atomic
# groups require Python >= 3.11 (the image ships 3.12); on older
# interpreters the module fails at import and the run aborts
# fail-closed.
AUTH_NONBEARER_RE = re.compile(
    r"(?i)(authorization[\"'\\]*(?>[ \t]*[=:])(?>[ \t]*[\"'\\]*))(?!bearer\b)"
    r"[^\r\n\"']+"
)
# Authorization headers mask any length; a standalone `bearer <value>`
# follows the long-token threshold (20+) like the free-text rule 2.
# Quoted bearer values mask through their closing quote -- plain,
# backslash-escaped (serialized JSON inside a string value), or
# unterminated.
BEARER_HEADER_RE = re.compile(
    r"(?i)(authorization[\"'\\]*\s*[:=]\s*[\"'\\]*bearer\s+)[A-Za-z0-9._+/=-]+"
)
BEARER_STANDALONE_RE = re.compile(
    r"(?i)(\bbearer\s+)"
    r"(\\\"(?:[^\"\\]|\\.){20,}\\?\"?"
    r"|\"(?:[^\"\\]|\\.){20,}\"?"
    r"|[A-Za-z0-9._+'/=-]{20,})"
)
# Key-side [\"'\\]* absorbs the quote characters of embedded JSON/YAML
# keys (password": ... / password\": ...) so a credential inside a
# serialized string does not escape. Longest-first alternation so
# aws_secret_access_key wins over its secret substring (which is not
# adjacent to the separator in aws_secret_key=...).
_KV_VALUE = (
    r"\"(?:[^\"\\]|\\.)*\""
    r"|\"(?:[^\"\\]|\\.)*"
    r"|'(?:''|[^'])*'?"
    r"|[^\s]+"
)
KV_PASSWORD_RE = re.compile(
    r"(?i)(aws_secret_access_key|aws_secret_key|password|passwd|pwd|secret)"
    r"([\"'\\]*[ \t]*[=:][ \t]*)(" + _KV_VALUE + r")"
)
KV_TOKEN_RE = re.compile(
    r"(?i)(api[_-]?key|apikey|token)"
    r"([\"'\\]*[ \t]*[=:][ \t]*)(" + _KV_VALUE + r")"
)
EMAIL_RE = re.compile(r"[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}")


def _kv_mask(mask):
    """Quote-preserving KV replacement: a quoted value keeps its quotes,
    so masked output re-masks to itself (idempotent) and an embedded
    JSON/YAML string keeps its value quoting."""

    def repl(m):
        value = m.group(3)
        if value.startswith('"'):
            return m.group(1) + m.group(2) + '"' + mask + '"'
        if value.startswith("'"):
            return m.group(1) + m.group(2) + "'" + mask + "'"
        return m.group(1) + m.group(2) + mask

    return repl


def _apply_rules(text):
    """The content-pattern chain for one unprotected text segment."""
    out = PRIVATE_KEY_RE.sub(MASK_PRIVATE_KEY, text)
    out = CONNECTION_STRING_RE.sub(
        lambda m: "%s://%s:%s@" % (m.group(1), MASK_TOKEN, MASK_TOKEN), out
    )
    out = KEY_LITERAL_RE.sub(lambda m: m.group(1) + MASK_TOKEN, out)
    out = AUTH_NONBEARER_RE.sub(lambda m: m.group(1) + MASK_TOKEN, out)
    out = BEARER_HEADER_RE.sub(lambda m: m.group(1) + MASK_TOKEN, out)
    out = BEARER_STANDALONE_RE.sub(lambda m: m.group(1) + MASK_TOKEN, out)
    out = KV_PASSWORD_RE.sub(_kv_mask(MASK_PASSWORD), out)
    out = KV_TOKEN_RE.sub(_kv_mask(MASK_TOKEN), out)
    # CodeRabbit r4989011466: the unanchored email pattern retries the
    # same character run from every offset -- quadratic on long
    # base64-like values. '@' is a hard prerequisite for any match, so
    # skip the substitution entirely when the segment has none.
    if "@" in out:
        out = EMAIL_RE.sub("@[REDACTED]", out)
    return out


def _protected_pattern():
    # A protected literal is shielded only when it stands alone as a
    # token (bounded by non-word characters): that is the non-secret
    # FIELD-NAME shape (automountServiceAccountToken: false,
    # token_expiration_time=3600). When the literal is GLUED to other
    # word characters -- service_token=automountServiceAccountTokenCred
    # -- it is the start of a credential value and must NOT be split
    # out, or the assignment would lose its value and ship (CodeRabbit
    # r4985726122). Glued literals are masked with their value
    # (over-mask direction).
    alts = "|".join(re.escape(l) for l in PROTECTED_LITERALS)
    return re.compile(r"(?<![A-Za-z0-9_])(" + alts + r")(?![A-Za-z0-9_])")


_PROTECTED_SPLIT_RE = _protected_pattern()


# A protected literal is shielded only in FIELD-NAME position. It is
# treated as part of a credential VALUE -- and masked with it -- when
# either the preceding text ends with a credential assignment
# (service_token=..., "password":...) or the literal is immediately
# followed by value-continuation characters ([-+/.]) that cannot follow
# a field name in these documents (CodeRabbit r4985740529: a split-out
# literal left service_token=automountServiceAccountToken-Cred... with
# no value to mask and the credential shipped). Word characters on
# either side already prevent the split (see _protected_pattern).
# Credential-assignment opener: keyword + separator. The value's own
# opening quote is NOT absorbed, so _value_open can see it. A protected
# literal that follows is in VALUE position when the value is still
# OPEN at the literal -- an unclosed quote (either type, YAML ''
# escapes and backslash-escaped openers included) or an unquoted run
# not yet ended by whitespace/quote (CodeRabbit r4985857294: a quoted
# value containing a SPACE leaked the credential suffix after a
# shielded literal).
_CRED_KEY_RE = re.compile(
    r"(?i)(password|passwd|pwd|secret|api[_-]?key|apikey|token|authorization)"
    r"[\"'\\]*[ \t]*[=:]"
)
_VALUE_CONT_RE = re.compile(r"^[-+/.]")


def _value_open(rest):
    """True when the credential value is still open at the end of
    `rest` (the text between the credential key's separator and the
    protected literal)."""
    rest = rest.lstrip(" \t")
    # Double-quoted (plain or backslash-escaped opener), no unescaped
    # closing quote: open. Treating a trailing \" as in-value rather
    # than as a closer errs toward masking (safe direction).
    if re.fullmatch(r"\\?\"(?:\\.|[^\"\\])*", rest):
        return True
    # Single-quoted, no closing quote ('' is an escape): open.
    if rest.startswith("'") and re.fullmatch(r"'(?:''|[^'])*", rest):
        return True
    # Unquoted: open until whitespace or a quote ends the value token.
    return not re.search(r"[\s\"']", rest)


def _literal_open_states(value):
    """Single forward walk: for each protected-literal span, decide
    whether it sits inside a credential value that is still open at the
    literal's position. O(len(value)) total -- the reverse rescan
    (r4987802091 -> r4988189195) was quadratic on inputs where every
    literal is preceded by a key-like match, because
    automountServiceAccountToken contains `Token:` and each literal
    re-walked all future matches. Semantics preserved: a credential key
    inside an already-open quoted value is TEXT; an unquoted value ends
    at whitespace/quote; double quotes honor backslash escapes; single
    quotes honor the YAML `''` escape; an opener landing exactly on the
    literal counts as open."""
    parts = _PROTECTED_SPLIT_RE.split(value)
    spans = []
    pos = 0
    for idx, part in enumerate(parts):
        if idx % 2 == 1:
            spans.append((pos, pos + len(part)))
        pos += len(part)
    if not spans:
        return []

    key_iter = _CRED_KEY_RE.finditer(value)
    cur_key = next(key_iter, None)
    states = []
    state = None  # None | "double" | "single" | "unquoted"
    i = 0
    n = len(value)
    for ls, _le in spans:
        while i < ls:
            # drop matches that ended before the cursor (consumed as
            # text inside an open value, or straddling this region)
            if cur_key is not None and cur_key.end() <= i:
                cur_key = next(key_iter, None)
                continue
            if state is None:
                if cur_key is not None and cur_key.end() <= ls:
                    # activate this key: locate its value opener
                    j = cur_key.end()
                    while j < ls and value[j] in " \t":
                        j += 1
                    if j >= ls:
                        # opener at/after the literal: value starts here
                        state = "unquoted"
                        i = ls
                    elif value[j] == '"':
                        state = "double"
                        i = j + 1
                    elif value[j] == "'" and not (
                        j + 1 < ls and value[j + 1] == "'"
                    ):
                        # a lone opener (a '' pair right after the
                        # separator is an escaped quote inside a
                        # single-quoted value per the '' escape rule)
                        state = "single"
                        i = j + 1
                    elif value[j] == "\\" and j + 1 < ls and value[j + 1] == '"':
                        state = "double"  # escaped opener \"
                        i = j + 2
                    else:
                        state = "unquoted"
                        i = j
                    cur_key = next(key_iter, None)
                else:
                    i = ls
            else:
                start_i = i
                if state == "double":
                    while i < ls:
                        if value[i] == "\\":
                            i += 2
                            continue
                        if value[i] == '"':
                            state = None
                            i += 1
                            break
                        i += 1
                elif state == "single":
                    while i < ls:
                        if value[i] == "'":
                            if i + 1 < ls and value[i + 1] == "'":
                                i += 2  # '' escape
                                continue
                            state = None
                            i += 1
                            break
                        i += 1
                else:  # unquoted: ends at ANY whitespace or quote
                    while i < ls:
                        if value[i] in " \t\r\n\"'":
                            state = None
                            i += 1
                            break
                        i += 1
                if i < start_i:  # escape overshot the span boundary
                    i = ls
                if state is not None:
                    i = ls  # value still open across the whole region
        states.append(state is not None)
    return states


def mask_string(value):
    """Apply content patterns inside a single string value.

    Protected literals (non-secret field names) in field-name position
    are reinserted untouched; in value position they are masked with
    their value (over-mask direction, never a split-out leak). Value
    position is decided by ONE forward walk of the string
    (_literal_open_states): key matches are consumed in order, a
    key-like match inside an earlier open quoted value is TEXT, and a
    literal inside a still-open value stays in value position
    (CodeRabbit r4987802095/r4987810314/r4988189195).
    """
    parts = _PROTECTED_SPLIT_RE.split(value)
    open_states = _literal_open_states(value)
    out = []
    segment = []

    def flush():
        if segment:
            out.append(_apply_rules("".join(segment)))
            del segment[:]

    literal_index = 0
    for index, part in enumerate(parts):
        if index % 2 == 0:
            segment.append(part)
        else:
            after = parts[index + 1] if index + 1 < len(parts) else ""
            if open_states[literal_index] or _VALUE_CONT_RE.match(after):
                segment.append(part)
            else:
                flush()
                out.append(part)
            literal_index += 1
    flush()
    return "".join(out)


def _sensitive_param_context(node):
    """True when a mapping's `value:` member sits next to a sensitive
    parameter reference: either a sibling KEY whose name looks sensitive
    (password_hint: ..., value: ...) or a Tekton-style name: member whose
    VALUE looks sensitive (- name: REDIS_PASSWORD / value: ...)."""
    for k, v in node.items():
        if not isinstance(k, str) or k == "value":
            continue
        if EXCLUDED_KEYS.match(k):
            continue
        if PARAM_NAME_KEYS.search(k):
            return True
        if (
            k == "name"
            and isinstance(v, str)
            and PARAM_NAME_KEYS.search(v)
            and not EXCLUDED_KEYS.match(v)
        ):
            return True
    return False


def _unique_key(out, key):
    """CodeRabbit r4989011468: distinct input keys can redact to the
    SAME placeholder (two email-named ConfigMap members -> both
    '@[REDACTED]'; two token-named keys -> both '[REDACTED]'), and the
    second insertion would silently drop the first value. Append a
    deterministic counter on collision. The suffix cannot rematch a
    content pattern, so masked output stays idempotent."""
    if key in out:
        n = 1
        while "%s__%d" % (key, n) in out:
            n += 1
        key = "%s__%d" % (key, n)
    return key


def redact(node):
    """Recursively redact a parsed document.

    Sibling-aware rules (Tekton name/value params, Secret kind/data) use
    the mapping being iterated, which is `node` in this frame. Content
    patterns also apply to mapping KEYS (architecture review
    6423493779): a ConfigMap data member NAMED sk-proj-... carries the
    credential in the key, invisible to value-only masking. Masked keys
    are idempotent (mask literals do not rematch).
    """
    if isinstance(node, dict):
        kind = node.get("kind")
        out = {}
        for key, value in node.items():
            key_str = str(key)
            # Decisions use the ORIGINAL key; the written key has secret
            # literals masked, disambiguated on collision (r4989011468).
            new_key = mask_string(key_str) if isinstance(key, str) else key
            new_key = _unique_key(out, new_key)
            if isinstance(key_str, str) and EXCLUDED_KEYS.match(key_str):
                out[new_key] = redact(value)
            elif (
                kind == "Secret"
                and key_str in ("data", "stringData")
                and isinstance(value, dict)
            ):
                mask = MASK_BASE64 if key_str == "data" else MASK_PASSWORD
                sub = {}
                for k, v in value.items():
                    sub_key = mask_string(k) if isinstance(k, str) else k
                    sub[_unique_key(sub, sub_key)] = (
                        mask if isinstance(v, str) else redact(v)
                    )
                out[new_key] = sub
            elif isinstance(key_str, str) and PASSWORD_KEYS.search(key_str):
                out[new_key] = MASK_PASSWORD
            elif isinstance(key_str, str) and TOKEN_KEYS.search(key_str):
                out[new_key] = MASK_TOKEN
            elif key_str == "value" and _sensitive_param_context(node):
                out[new_key] = MASK_PASSWORD
            else:
                out[new_key] = redact(value)
        return out
    if isinstance(node, list):
        return [redact(item) for item in node]
    if isinstance(node, str):
        return mask_string(node)
    return node


class _DuplicateMembers(ValueError):
    """Duplicate mapping members: the parser would collapse them
    last-wins, and the free-text fallback cannot guarantee complete
    masking of what the parser decodes (escaped keys like
    pass\\u0077ord, block scalars). Routed to a distinct exit code so
    the caller fails closed instead of falling back (CodeRabbit
    r4987802096/r4987814291)."""




def _reject_json_dupes(pairs):
    """JSON objects must not silently collapse duplicate members: the
    parser keeps only the last, the original bytes keep the first, and
    byte-preservation would ship the dropped plaintext member
    (CodeRabbit r4985857295)."""
    keys = [k for k, _ in pairs]
    if len(keys) != len(set(keys)):
        raise _DuplicateMembers("duplicate object member: %r" % keys)
    return dict(pairs)


class _DupeRejectLoader(yaml.SafeLoader):
    """PyYAML has the same last-wins collapse as the JSON decoder; the
    same rejection applies (sibling sweep of r4985857295). Merge keys
    (<<) are skipped in the duplicate pre-check of the OUTER mapping
    and flattened by the superclass, which is where the walker sees the
    merged values (CodeRabbit r4987802099). An explicit key overriding
    a merged key is valid YAML and must not raise.

    CodeRabbit r4989011472: the superclass flattens an INLINE merge
    source (<<: {a: 1, a: 2}) without invoking this override on it, so
    its duplicate explicit keys collapsed silently. Each merge source
    mapping (and each member of a merge SEQUENCE) is therefore checked
    recursively for duplicates among its OWN explicit keys --
    per-mapping-node uniqueness, so a legal explicit override of a
    merged key at the outer level still passes (pinned in
    UT-MG-2839-011)."""

    _MERGE_TAG = "tag:yaml.org,2002:merge"

    def construct_mapping(self, node, deep=False):
        self._check_dupes(node, deep)
        return super().construct_mapping(node, deep=deep)

    def _check_dupes(self, node, deep):
        keys = []
        for k_node, v_node in node.value:
            if k_node.tag == self._MERGE_TAG:
                if isinstance(v_node, yaml.MappingNode):
                    self._check_dupes(v_node, deep)
                elif isinstance(v_node, yaml.SequenceNode):
                    for item in v_node.value:
                        if isinstance(item, yaml.MappingNode):
                            self._check_dupes(item, deep)
                continue
            keys.append(str(self.construct_object(k_node, deep=deep)))
        if len(keys) != len(set(keys)):
            raise _DuplicateMembers("duplicate mapping key")


def load_documents(text, fmt):
    """Parse the input; raise ValueError/yaml.YAMLError on a parse
    failure or a duplicate member.

    JSON inputs are parsed as a stream of whitespace-separated documents
    (matching jq's streaming behavior, so multi-object files -- one JSON
    value per line -- parse instead of failing).
    """
    if fmt == "json":
        docs = []
        decoder = json.JSONDecoder(object_pairs_hook=_reject_json_dupes)
        idx = 0
        n = len(text)
        while True:
            while idx < n and text[idx] in " \t\r\n":
                idx += 1
            if idx >= n:
                break
            doc, idx = decoder.raw_decode(text, idx)
            docs.append(doc)
        return docs
    return list(
        yaml.load_all(text, Loader=_DupeRejectLoader)
    )


def dump_documents(docs, fmt):
    if fmt == "json":
        # Compact form, matching the jq -c output shape the tests pin.
        return "\n".join(json.dumps(d, separators=(",", ":")) for d in docs)
    return yaml.dump_all(
        docs, sort_keys=False, default_flow_style=False, allow_unicode=True
    )


def main(argv):
    fmt = "yaml"
    identity = False
    for arg in argv[1:]:
        if arg == "--identity":
            identity = True
        elif arg in ("json", "yaml"):
            fmt = arg
        else:
            print("unknown argument: %s" % arg, file=sys.stderr)
            return 3
    text = sys.stdin.read()
    try:
        docs = load_documents(text, fmt)
    except _DuplicateMembers as exc:
        # Duplicate members: the free-text fallback cannot guarantee
        # complete masking of what the parser decodes (escaped keys,
        # block scalars) -- fail closed rather than downgrade (CodeRabbit
        # r4987802096). Distinct exit code; the caller aborts the run.
        print("duplicate mapping members: %s" % exc, file=sys.stderr)
        return 4
    except (ValueError, yaml.YAMLError) as exc:
        # Not parseable: caller falls back to the free-text regex rules.
        print("parse failure: %s" % exc, file=sys.stderr)
        return 2
    try:
        result = docs if identity else [redact(d) for d in docs]
        sys.stdout.write(dump_documents(result, fmt))
        sys.stdout.write("\n")
    except Exception as exc:  # noqa: BLE001 -- fail closed on anything
        print("redaction failure: %s" % exc, file=sys.stderr)
        return 3
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
