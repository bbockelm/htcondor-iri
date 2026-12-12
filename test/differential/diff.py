"""Diff the response shapes of two targets for the same client run.

  diff.py OURS REFERENCE [--official-schema SPEC] [--allow differences.md] [--out REPORT.json]
          [--unimplemented FILE|OP,OP,...] [--fail-on-triage ours]

OURS and REFERENCE are each an exchanges.jsonl written by record_proxy.py (or a
run directory containing one), from the same runner against the two targets.
Both are reduced with normalize.py, then compared group by group (operationId
or runner step):

  <group> only-in-ours | only-in-reference
  <group> status <ours statuses> != <reference statuses>
  <group> <status> key-missing <json.path>       key the reference has and we do not
  <group> <status> key-extra <json.path>         key we have and the reference does not
  <group> <status> type <json.path> <ours> != <reference>
  <group> <status> header <name> <ours> != <reference>

Paths use "$" for the body root and "[]" for array elements.

--unimplemented names the operations we answer 501 for by design (a file with
one operationId per line, # comments allowed, or a comma-separated list). A
difference is triaged "unimplemented" when its group is such an operation or
a runner step for one ("getTask:chown"), or when it is the reference's link
to one ("key-missing ...._links.iri:<rel>", rel from the operation's
x-iri-relation in --official-schema).

Every other difference must match an entry of the allow-list (differences.md,
see its header for the format), which triages it as ours, upstream or
intentional. Exit 1 if any difference is untriaged (or has a triage named by
--fail-on-triage), else 0. Exit 2 if either side has no exchanges.
"""
import argparse
import fnmatch
import json
import re
import sys
from pathlib import Path

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parent))
from normalize import merge, normalize  # noqa: E402

TRIAGES = {"ours", "upstream", "intentional"}


def exchanges_file(p: str) -> str:
    path = Path(p)
    return str(path / "exchanges.jsonl") if path.is_dir() else str(path)


def by_status(items):
    out: dict[int, dict] = {}
    for it in items:
        cur = out.setdefault(it["status"], {"body": None, "headers": {}})
        cur["body"] = merge(cur["body"], it["body"])
        for k, v in it["headers"].items():
            prev = cur["headers"].get(k)
            cur["headers"][k] = v if prev in (None, v) else "|".join(sorted({*str(prev).split("|"), str(v)}))
    return out


def walk(a, b, path, emit):
    if isinstance(a, dict) and isinstance(b, dict):
        if set(a) == {"[]"} or set(b) == {"[]"}:
            if set(a) == {"[]"} and set(b) == {"[]"}:
                if "empty" not in (a["[]"], b["[]"]):
                    walk(a["[]"], b["[]"], f"{path}[]", emit)
                return
        else:
            for k in sorted(set(b) - set(a)):
                emit("key-missing", f"{path}.{k}")
            for k in sorted(set(a) - set(b)):
                emit("key-extra", f"{path}.{k}")
            for k in sorted(set(a) & set(b)):
                walk(a[k], b[k], f"{path}.{k}", emit)
            return
    if a != b:
        def show(x):
            return x if isinstance(x, str) else ("array" if isinstance(x, dict) and "[]" in x else "object" if isinstance(x, dict) else str(x))
        emit("type", f"{path} {show(a)} != {show(b)}")


def differences(ours: dict, ref: dict) -> list[str]:
    diffs = []
    for g in sorted(set(ours) | set(ref)):
        if g not in ref:
            diffs.append(f"{g} only-in-ours")
            continue
        if g not in ours:
            diffs.append(f"{g} only-in-reference")
            continue
        a, b = by_status(ours[g]), by_status(ref[g])
        if set(a) != set(b):
            diffs.append(f"{g} status {','.join(map(str, sorted(a)))} != {','.join(map(str, sorted(b)))}")
        for st in sorted(set(a) & set(b)):
            walk(a[st]["body"], b[st]["body"], "$", lambda kind, rest, g=g, st=st: diffs.append(f"{g} {st} {kind} {rest}"))
            for h in sorted(set(a[st]["headers"]) | set(b[st]["headers"])):
                va, vb = a[st]["headers"].get(h), b[st]["headers"].get(h)
                if va != vb:
                    diffs.append(f"{g} {st} header {h} {va} != {vb}")
    return diffs


def op_list(spec: str) -> set[str]:
    if not spec:
        return set()
    f = Path(spec)
    if f.is_file():
        return {ln.split("#", 1)[0].strip() for ln in f.read_text().splitlines()} - {""}
    return {x.strip() for x in spec.split(",") if x.strip()}


def unimplemented_matcher(ops: set[str], spec_path: str | None):
    """A predicate: is difference id d about one of ops?"""
    rels = set()
    if ops and spec_path:
        import yaml

        for item in yaml.safe_load(Path(spec_path).read_text())["paths"].values():
            for op in item.values():
                if isinstance(op, dict) and op.get("operationId") in ops:
                    rels |= {"iri:" + r.rstrip("/").rsplit("/", 1)[-1] for r in op.get("x-iri-relation") or []}

    def match(d: str) -> bool:
        group, _, rest = d.partition(" ")
        if group in ops or group.rsplit(":", 1)[-1] in ops:
            return True
        m = re.match(r"^\d+ key-missing \S*\._links\.(\S+)$", rest)
        return bool(m and m.group(1) in rels)

    return match


ROW = re.compile(r"^\|\s*`([^`]+)`\s*\|\s*(\w+)\s*\|(.*)\|\s*$")


def load_allow(path: str | None) -> list[dict]:
    """Rows of the allow-list table: | `glob` | triage | note |"""
    if not path:
        return []
    entries = []
    for n, line in enumerate(Path(path).read_text().splitlines(), 1):
        m = ROW.match(line)
        if not m:
            continue
        pattern, triage, note = m.group(1), m.group(2).lower(), m.group(3).strip()
        if triage not in TRIAGES:
            raise SystemExit(f"{path}:{n}: triage must be one of {sorted(TRIAGES)}, not {triage!r}")
        entries.append({"pattern": pattern, "triage": triage, "note": note, "line": n})
    return entries


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("ours")
    ap.add_argument("reference")
    ap.add_argument("--official-schema")
    ap.add_argument("--allow", default=str(Path(__file__).resolve().parent / "differences.md"))
    ap.add_argument("--out")
    ap.add_argument("--unimplemented", default="")
    ap.add_argument("--fail-on-triage", action="append", default=[])
    a = ap.parse_args()

    fa, fb = exchanges_file(a.ours), exchanges_file(a.reference)
    for f in (fa, fb):
        if not Path(f).is_file() or Path(f).stat().st_size == 0:
            print(f"[differential] INVALID: no exchanges in {f}")
            sys.exit(2)
    ours, ref = normalize(fa, a.official_schema), normalize(fb, a.official_schema)
    allow = load_allow(a.allow)
    unimplemented = op_list(a.unimplemented)
    about_unimplemented = unimplemented_matcher(unimplemented, a.official_schema)
    report = {"ours": fa, "reference": fb, "groups": {"ours": len(ours), "reference": len(ref)},
              "unimplemented": sorted(unimplemented), "differences": []}
    used = set()
    for d in differences(ours, ref):
        if about_unimplemented(d):
            report["differences"].append({"id": d, "triage": "unimplemented", "note": "declared unimplemented (501)"})
            continue
        hit = next((e for e in allow if fnmatch.fnmatchcase(d, e["pattern"])), None)
        if hit:
            used.add(hit["line"])
        report["differences"].append({"id": d, "triage": hit["triage"] if hit else None, "note": hit["note"] if hit else None})
    counts: dict[str, int] = {}
    for d in report["differences"]:
        counts[d["triage"] or "untriaged"] = counts.get(d["triage"] or "untriaged", 0) + 1
    report["counts"] = counts
    report["unused_allow_entries"] = [e["pattern"] for e in allow if e["line"] not in used]
    if a.out:
        Path(a.out).write_text(json.dumps(report, indent=2) + "\n")
    for d in report["differences"]:
        print(f"[differential] {d['triage'] or 'UNTRIAGED':13} {d['id']}")
    print(f"[differential] groups ours={len(ours)} reference={len(ref)}; differences {counts or 'none'}")
    bad = counts.get("untriaged", 0) + sum(counts.get(t, 0) for t in a.fail_on_triage)
    print(f"[differential] {'FAILED' if bad else 'PASSED'}")
    sys.exit(1 if bad else 0)
