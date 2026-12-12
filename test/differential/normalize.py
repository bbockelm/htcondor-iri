"""Reduce recorded HTTP exchanges to their shape.

  normalize.py EXCHANGES.jsonl [--official-schema SPEC] > SHAPES.json

Each exchange becomes:
  group     its X-Harness-Step label if the runner set one, else
            "<operationId>" (matched by method + templated path against the
            official schema), else "<METHOD> <path>"
  status    the HTTP status code
  headers   selected response headers: Idempotency-Key-Reply, Retry-After
            (present/absent), and the media type of Content-Type
  body      the body's shape: objects map key -> shape, arrays become the
            merged shape of their elements, scalars become their JSON type
            (string, integer, number, boolean, null)

Shapes are collected per group as a set, so repeated calls (polls) with the
same shape count once. Output: {group: [{"status", "headers", "body"}, ...]}.
"""
import argparse
import json
import re
import sys
from pathlib import Path

SELECTED_HEADERS = ("idempotency-key-reply",)
PRESENCE_HEADERS = ("retry-after",)


def json_type(v):
    if v is None:
        return "null"
    if isinstance(v, bool):
        return "boolean"
    if isinstance(v, int):
        return "integer"
    if isinstance(v, float):
        return "number"
    if isinstance(v, str):
        return "string"
    return type(v).__name__


def merge(a, b):
    """Merge two shapes.

    Objects merge key-wise (the key set is the union). An object or array that
    is sometimes null stays an object/array ("null" is dropped next to it).
    Differing scalar types become a sorted "|" union, e.g. "integer|null".
    """
    if a is None:
        return b
    if b is None:
        return a
    if isinstance(a, dict) and isinstance(b, dict):
        if ("[]" in a) != ("[]" in b):
            return "array|object"
        if "[]" in a:
            return {"[]": merge(a["[]"], b["[]"]) if "empty" not in (a["[]"], b["[]"]) else (b["[]"] if a["[]"] == "empty" else a["[]"])}
        return {k: merge(a[k], b[k]) if k in a and k in b else (a[k] if k in a else b[k]) for k in sorted(set(a) | set(b))}
    if isinstance(a, dict) or isinstance(b, dict):
        d, other = (a, b) if isinstance(a, dict) else (b, a)
        if other == "null":
            return d
        kind = "array" if "[]" in d else "object"
        return "|".join(sorted({kind, *other.split("|")}))
    if a == b:
        return a
    return "|".join(sorted({*a.split("|"), *b.split("|")}))


def shape(v):
    if isinstance(v, dict):
        if set(v) <= {"_text", "_truncated"} and "_text" in v:
            return "text"
        return {k: shape(x) for k, x in sorted(v.items())}
    if isinstance(v, list):
        el = None
        for x in v:
            el = merge(el, shape(x))
        return {"[]": el if el is not None else "empty"}
    return json_type(v)


def operation_matcher(spec_path: str | None):
    if not spec_path:
        return lambda m, p: None
    import yaml  # only needed with --official-schema

    ops = []
    for path, methods in yaml.safe_load(Path(spec_path).read_text())["paths"].items():
        rx = re.compile("^" + re.sub(r"\\\{[^}]+\\\}", "[^/]+", re.escape(path)) + "$")
        for m, op in methods.items():
            if isinstance(op, dict) and op.get("operationId"):
                ops.append((m.upper(), rx, op["operationId"], path.count("{")))
    ops.sort(key=lambda o: o[3])  # prefer the most literal template

    def match(method, path):
        return next((o[2] for o in ops if o[0] == method and o[1].match(path)), None)

    return match


def normalize(exchanges_path: str, spec_path: str | None) -> dict:
    match = operation_matcher(spec_path)
    groups: dict[str, dict[str, dict]] = {}
    for line in Path(exchanges_path).open():
        r = json.loads(line)
        group = r.get("step") or match(r["method"], r["path"]) or f"{r['method']} {r['path']}"
        rh = r.get("resp_headers") or {}
        headers = {h: rh[h] for h in SELECTED_HEADERS if h in rh}
        headers |= {h: "present" for h in PRESENCE_HEADERS if h in rh}
        ctype = rh.get("content-type")
        headers["content-type"] = ctype.split(";")[0].strip() if ctype else None
        item = {"status": r["status"], "headers": headers, "body": shape(r.get("resp_body"))}
        groups.setdefault(group, {})[json.dumps(item, sort_keys=True)] = item
    return {g: [v[k] for k in sorted(v)] for g, v in sorted(groups.items())}


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("exchanges")
    ap.add_argument("--official-schema")
    a = ap.parse_args()
    json.dump(normalize(a.exchanges, a.official_schema), sys.stdout, indent=1, sort_keys=True)
    sys.stdout.write("\n")
