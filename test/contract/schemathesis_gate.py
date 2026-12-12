"""Gate a schemathesis run: zero 5xx, every official operation exercised.

  schemathesis_gate.py --junit JUNIT.xml --official-schema SPEC --exchanges EXCHANGES.jsonl
                       [--unimplemented FILE|OP,OP,...] [--schemathesis-rc RC] [--summary GATE.json]

The 5xx count comes from the recording proxy's exchanges, independent of
schemathesis's own reporting; schemathesis's not_a_server_error failures are
reported alongside. Operations exercised = official operations (method +
templated path) matched by at least one recorded request. Two kinds of 501
are by design and counted apart, not as a 5xx: any 501 from a
declared-unimplemented operation, and a 501 whose Problem body names the
refused field in invalid_params (a request field this deployment does not
support, such as a job's launcher).

Exit 2 INVALID (nothing recorded, or an official operation never exercised),
1 FAILED (any 5xx), 0 PASSED.
"""
import argparse
import json
import re
import sys
import xml.etree.ElementTree as ET
from pathlib import Path

import yaml

ap = argparse.ArgumentParser()
ap.add_argument("--junit", action="append", required=True)
ap.add_argument("--official-schema", required=True)
ap.add_argument("--exchanges", required=True)
ap.add_argument("--unimplemented", default="")
ap.add_argument("--schemathesis-rc", type=int)
ap.add_argument("--summary")
args = ap.parse_args()



def declared_unimplemented(spec: str) -> set[str]:
    if not spec:
        return set()
    f = Path(spec)
    if f.is_file():
        return {ln.split("#", 1)[0].strip() for ln in f.read_text().splitlines()} - {""}
    return {x.strip() for x in spec.split(",") if x.strip()}


def field_refusal(r: dict) -> list[str]:
    """The fields a 501 Problem names in invalid_params; empty for anything else."""
    b = r.get("resp_body")
    if r["status"] != 501 or not isinstance(b, dict):
        return []
    return [p.get("name", "") for p in b.get("invalid_params") or [] if isinstance(p, dict)]


declared = declared_unimplemented(args.unimplemented)
excused: dict[str, int] = {}
refused_fields: dict[str, int] = {}
ops = []
for path, methods in yaml.safe_load(Path(args.official_schema).read_text())["paths"].items():
    rx = re.compile("^" + re.sub(r"\\\{[^}]+\\\}", "[^/]+", re.escape(path)) + "$")
    for m, op in methods.items():
        if isinstance(op, dict) and op.get("operationId"):
            ops.append((m.upper(), rx, op["operationId"], path))

exercised: dict[str, int] = {}
statuses: dict[str, int] = {}
fivexx: dict[str, list] = {}
n = 0
p = Path(args.exchanges)
for line in p.open() if p.is_file() else []:
    r = json.loads(line)
    n += 1
    statuses[str(r["status"])] = statuses.get(str(r["status"]), 0) + 1
    match = next((o for o in ops if o[0] == r["method"] and o[1].match(r["path"])), None)
    if match:
        exercised[match[2]] = exercised.get(match[2], 0) + 1
    if r["status"] == 501 and match and match[2] in declared:
        excused[match[2]] = excused.get(match[2], 0) + 1
    elif fields := field_refusal(r):
        key = f"{match[2] if match else r['method'] + ' ' + r['path']} {','.join(fields)}"
        refused_fields[key] = refused_fields.get(key, 0) + 1
    elif r["status"] >= 500:
        key = match[2] if match else f"{r['method']} {r['path']}"
        fivexx.setdefault(key, []).append({"status": r["status"], "method": r["method"], "path": r["path"], "query": r["query"],
                                           "req_body": r["req_body"], "resp_body": r["resp_body"]})

st_failures = []
for junit in args.junit:
    if not Path(junit).is_file():
        continue
    for tc in ET.parse(junit).getroot().iter("testcase"):
        for el in list(tc):
            if el.tag in ("failure", "error"):
                st_failures.append({"case": tc.get("name"), "kind": el.tag, "message": (el.get("message") or el.text or "")[:300]})

never = sorted(o[2] for o in ops if o[2] not in exercised)
summary = {"requests": n, "statuses": statuses, "operations": len(ops), "operations_exercised": len(exercised),
           "never_exercised": never, "declared_unimplemented": sorted(declared),
           "excused_501_by_operation": excused, "refused_field_501": refused_fields, "fivexx_by_operation": {k: len(v) for k, v in fivexx.items()},
           "fivexx_examples": {k: v[:3] for k, v in fivexx.items()}, "schemathesis_rc": args.schemathesis_rc,
           "schemathesis_failures": st_failures[:100]}
print(f"[schemathesis] requests={n} statuses={statuses}")
print(f"[schemathesis] operations exercised {len(exercised)}/{len(ops)}" + (f"; never: {never}" if never else ""))
for k, v in excused.items():
    print(f"[schemathesis]   501 {k}: {v} (declared unimplemented)")
for k, v in refused_fields.items():
    print(f"[schemathesis]   501 {k}: {v} (field refused)")
for k, v in fivexx.items():
    print(f"[schemathesis]   5xx {k}: {len(v)} (e.g. {v[0]['status']} {v[0]['method']} {v[0]['path']})")
for f in st_failures[:20]:
    print(f"[schemathesis]   reported {f['kind']}: {f['case']}: {f['message'][:160]}")
if n == 0 or never:
    verdict, code = "INVALID", 2
elif fivexx:
    verdict, code = "FAILED", 1
else:
    verdict, code = "PASSED", 0
summary["verdict"] = verdict
if args.summary:
    Path(args.summary).write_text(json.dumps(summary, indent=2, default=str) + "\n")
print(f"[schemathesis] {verdict}")
sys.exit(code)
