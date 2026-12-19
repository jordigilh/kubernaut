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
  3  unexpected error after successful parse -- the caller fails closed:
     a file that parses but cannot be redacted must never be claimed
     sanitized (gather.sh's fail-closed gate then prevents packaging)

Masks match the free-text regex rules' masks so already-masked output is
idempotent: password-family -> "********", token-family -> "[REDACTED]",
Secret data: values -> "[REDACTED-BASE64]", private keys ->
"[REDACTED-PRIVATE-KEY]".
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
# token_expiration_time must survive verbatim (regression-tested).
EXCLUDED_KEYS = re.compile(
    r"(?i)^(automountServiceAccountToken|password_validation_failures"
    r"|token_expiration_time)$"
)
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
PRIVATE_KEY_RE = re.compile(
    r"-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----"
)
CONNECTION_STRING_RE = re.compile(
    r"(?i)\b(postgresql|postgres|mysql|mongodb|redis|amqp)://"
    r"([^:/@\s]+):([^@\s]+(?:@[^@\s]+)*)@"
)
KEY_LITERAL_RE = re.compile(r"\b(sk-proj-|aws-key-|user-key-)[A-Za-z0-9_-]+")
BEARER_RE = re.compile(
    r"(?i)(authorization[\"']?\s*[:=]\s*[\"']?bearer\s+)[A-Za-z0-9._+/=-]+"
)
KV_PASSWORD_RE = re.compile(
    r"(?i)\b(password|passwd|pwd|secret)([ \t]*[=:][ \t]*)"
    r"(\"[^\"]*\"|'[^']*'|[^\s\"',}&]+)"
)
KV_TOKEN_RE = re.compile(
    r"(?i)\b(api[_-]?key|apikey|token)([ \t]*[=:][ \t]*)"
    r"(\"[^\"]*\"|'[^']*'|[^\s\"',}&]+)"
)
EMAIL_RE = re.compile(r"[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}")


def mask_string(value):
    """Apply content patterns inside a single string value."""
    out = PRIVATE_KEY_RE.sub(MASK_PRIVATE_KEY, value)
    out = CONNECTION_STRING_RE.sub(
        lambda m: "%s://%s:%s@" % (m.group(1), MASK_TOKEN, MASK_TOKEN), out
    )
    out = KEY_LITERAL_RE.sub(lambda m: m.group(1) + MASK_TOKEN, out)
    out = BEARER_RE.sub(lambda m: m.group(1) + MASK_TOKEN, out)
    out = KV_PASSWORD_RE.sub(
        lambda m: m.group(1) + m.group(2) + MASK_PASSWORD, out
    )
    out = KV_TOKEN_RE.sub(lambda m: m.group(1) + m.group(2) + MASK_TOKEN, out)
    out = EMAIL_RE.sub("@[REDACTED]", out)
    return out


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


def redact(node):
    """Recursively redact a parsed document.

    Sibling-aware rules (Tekton name/value params, Secret kind/data) use
    the mapping being iterated, which is `node` in this frame.
    """
    if isinstance(node, dict):
        kind = node.get("kind")
        out = {}
        for key, value in node.items():
            key_str = str(key)
            if isinstance(key_str, str) and EXCLUDED_KEYS.match(key_str):
                out[key] = redact(value)
            elif (
                kind == "Secret"
                and key_str in ("data", "stringData")
                and isinstance(value, dict)
            ):
                mask = MASK_BASE64 if key_str == "data" else MASK_PASSWORD
                out[key] = {
                    k: mask if isinstance(v, str) else redact(v)
                    for k, v in value.items()
                }
            elif isinstance(key_str, str) and PASSWORD_KEYS.search(key_str):
                out[key] = MASK_PASSWORD
            elif isinstance(key_str, str) and TOKEN_KEYS.search(key_str):
                out[key] = MASK_TOKEN
            elif key_str == "value" and _sensitive_param_context(node):
                out[key] = MASK_PASSWORD
            else:
                out[key] = redact(value)
        return out
    if isinstance(node, list):
        return [redact(item) for item in node]
    if isinstance(node, str):
        return mask_string(node)
    return node


def load_documents(text, fmt):
    """Parse the input; raise ValueError on a parse failure.

    JSON inputs are parsed as a stream of whitespace-separated documents
    (matching jq's streaming behavior, so multi-object files -- one JSON
    value per line -- parse instead of failing).
    """
    if fmt == "json":
        docs = []
        decoder = json.JSONDecoder()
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
    return list(yaml.safe_load_all(text))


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
        elif arg == "--format":
            pass  # next arg
        elif arg in ("json", "yaml"):
            fmt = arg
        else:
            print("unknown argument: %s" % arg, file=sys.stderr)
            return 3
    text = sys.stdin.read()
    try:
        docs = load_documents(text, fmt)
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
