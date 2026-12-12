"""Gate on the output of IRI's site-validation.py.

  validator_gate.py --out-dir OUTPUT/<host> --official-schema SPEC --exchanges EXCHANGES.jsonl
                    [--unimplemented FILE|OP,OP,...] [--summary GATE.json]

Checks:
  compliance  spec.compliance.json exists; its "missing" operationIds equal the
              declared-unimplemented set exactly (extra or absent entries both fail).
  official    official.xml (validation against the official schema) executed at
              least one test, and has zero failures and errors.
  local       local.xml (validation against the server's own schema): reported, not gated.
  no_5xx      no 5xx in the recorded exchanges, and at least one exchange recorded.

A declared-unimplemented operation answers 501 by design. In official, local and
no_5xx, a failure or exchange of such an operation whose every response was 501 is
excused (listed, not counted); anything else it answered still counts. In no_5xx,
a 501 whose Problem body names the refused field in invalid_params (a request
field this deployment does not support) is excused too.

Exit 2 INVALID when an output file is missing or nothing was executed,
1 FAILED when a check fails, 0 PASSED.
"""
import argparse
import json
import re
import sys
import xml.etree.ElementTree as ET
from pathlib import Path

import yaml

ap = argparse.ArgumentParser()
ap.add_argument("--out-dir", required=True)
ap.add_argument("--official-schema", required=True)
ap.add_argument("--exchanges", required=True)
ap.add_argument("--unimplemented", default="")
ap.add_argument("--summary")
args = ap.parse_args()

out = Path(args.out_dir)
summary: dict = {"out_dir": str(out), "checks": {}}
invalid: list[str] = []
failed: list[str] = []


def declared_unimplemented(spec: str) -> set[str]:
    if not spec:
        return set()
    p = Path(spec)
    if p.is_file():
        return {ln.split("#", 1)[0].strip() for ln in p.read_text().splitlines()} - {""}
    return {x.strip() for x in spec.split(",") if x.strip()}


official_paths = yaml.safe_load(Path(args.official_schema).read_text())["paths"]
official_ops = {op.get("operationId") for p in official_paths.values()
                for m, op in p.items() if isinstance(op, dict) and op.get("operationId")}
summary["official_operation_count"] = len(official_ops)
declared = declared_unimplemented(args.unimplemented)
# "METHOD /path/{template}" of each declared-unimplemented operation, and a
# regex matching its concrete paths.
declared_routes = {f"{m.upper()} {path}": re.compile("^" + re.sub(r"\\\{[^/]+?\\\}", "[^/]+", re.escape(path)) + "$")
                   for path, item in official_paths.items() for m, op in item.items()
                   if isinstance(op, dict) and op.get("operationId") in declared}


def only_501(text: str) -> bool:
    """Every response schemathesis quotes in a failure ("[NNN] Reason:") is 501."""
    codes = set(re.findall(r"\[(\d{3})\] ", text))
    return codes == {"501"}


def junit(path: Path) -> dict | None:
    if not path.is_file():
        return None
    root = ET.parse(path).getroot()
    res = {"tests": 0, "failures": 0, "errors": 0, "skipped": 0, "failed_cases": [], "excused_unimplemented": []}
    for tc in root.iter("testcase"):
        res["tests"] += 1
        for tag, key in (("failure", "failures"), ("error", "errors"), ("skipped", "skipped")):
            el = tc.find(tag)
            if el is not None:
                if key != "skipped":
                    m = re.fullmatch(r"test_api\[(.+)\]", tc.get("name") or "")
                    if m and m.group(1) in declared_routes and only_501(el.text or ""):
                        res["excused_unimplemented"].append(tc.get("name"))
                        break
                    res["failed_cases"].append({"name": tc.get("name"), "message": (el.get("message") or "")[:300]})
                res[key] += 1
                break
    res["executed"] = res["tests"] - res["skipped"]
    return res


# compliance
unknown = sorted(declared - official_ops)
comp_file = out / "spec.compliance.json"
if not comp_file.is_file():
    invalid.append(f"compliance: {comp_file} not written")
else:
    comp = json.loads(comp_file.read_text())
    missing = {m["operationId"] for m in comp.get("missing", [])}
    present = {m["operationId"] for m in comp.get("present", [])}
    c = {"present": len(present), "missing": sorted(missing), "declared_unimplemented": sorted(declared),
         "missing_but_not_declared": sorted(missing - declared), "declared_but_present": sorted(declared - missing),
         "declared_not_in_official_schema": unknown, "extra": [e["operationId"] for e in comp.get("extra", [])]}
    c["ok"] = missing == declared and not unknown and len(present) + len(missing) == len(official_ops)
    summary["checks"]["compliance"] = c
    if not c["ok"]:
        failed.append("compliance")

# official-schema run (the one that matters) and the server's own schema run
for name, gate in (("official", True), ("local", False)):
    j = junit(out / f"{name}.xml")
    if j is None:
        if gate:
            invalid.append(f"{name}: {out / f'{name}.xml'} not written")
        summary["checks"][name] = {"ok": False, "missing": True}
        continue
    j["ok"] = j["executed"] > 0 and j["failures"] == 0 and j["errors"] == 0
    j["gated"] = gate
    summary["checks"][name] = j
    if gate and j["executed"] == 0:
        invalid.append(f"{name}: no test executed")
    elif gate and not j["ok"]:
        failed.append(name)

# 5xx from the recording proxy
statuses: dict[str, int] = {}
fivexx = []
excused: dict[str, int] = {}
refused: dict[str, int] = {}
ex = Path(args.exchanges)
n = 0
if ex.is_file():
    for line in ex.open():
        r = json.loads(line)
        n += 1
        statuses[str(r["status"])] = statuses.get(str(r["status"]), 0) + 1
        if r["status"] >= 500:
            where = f"{r['status']} {r['method']} {r['path']}"
            body = r.get("resp_body")
            if r["status"] == 501 and any(k.split(" ", 1)[0] == r["method"] and rx.match(r["path"])
                                          for k, rx in declared_routes.items()):
                excused[where] = excused.get(where, 0) + 1
            elif r["status"] == 501 and isinstance(body, dict) and body.get("invalid_params"):
                refused[where] = refused.get(where, 0) + 1
            else:
                fivexx.append(where)
summary["checks"]["no_5xx"] = {"ok": n > 0 and not fivexx, "requests": n, "statuses": statuses,
                               "excused_unimplemented": sum(excused.values()),
                               "excused_field_refusals": sum(refused.values()),
                               "examples": sorted(set(fivexx))[:30]}
if n == 0:
    invalid.append("no request was recorded")
elif fivexx:
    failed.append("no_5xx")

for name, c in summary["checks"].items():
    detail = {k: v for k, v in c.items() if k not in ("failed_cases", "examples")}
    print(f"[validator] {name:10} {'ok' if c.get('ok') else 'NOT OK'}  {json.dumps(detail)[:400]}")
    for fc in c.get("failed_cases", [])[:60]:
        print(f"[validator]     {fc['name']}: {fc['message'][:160]}")
    for e in c.get("examples", []):
        print(f"[validator]     {e}")
verdict, code = ("INVALID", 2) if invalid else ("FAILED", 1) if failed else ("PASSED", 0)
summary.update(verdict=verdict, invalid=invalid, failed=failed)
if args.summary:
    Path(args.summary).write_text(json.dumps(summary, indent=2) + "\n")
print(f"[validator] {verdict}" + (f": {invalid or failed}" if code else ""))
sys.exit(code)
