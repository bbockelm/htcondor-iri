"""Gate a pytest run on its own JUnit XML.

  junit_gate.py JUNIT.xml [--expect-passed N | --min-tests N] [--max-failures N]
                [--pytest-rc RC] [--summary OUT.json] [--label NAME]

A run is INVALID (exit 2) when the XML is missing or when it executed no test
(every case skipped counts as none executed). It FAILS (exit 1) when the
passed count differs from --expect-passed, or failures+errors exceed
--max-failures (default 0). Otherwise it PASSES (exit 0). Per-case outcomes
are written to --summary.
"""
import argparse
import json
import sys
import xml.etree.ElementTree as ET
from pathlib import Path

ap = argparse.ArgumentParser()
ap.add_argument("junit")
ap.add_argument("--expect-passed", type=int)
ap.add_argument("--min-tests", type=int, default=1)
ap.add_argument("--max-failures", type=int, default=0)
ap.add_argument("--pytest-rc", type=int)
ap.add_argument("--summary")
ap.add_argument("--label", default="pytest")
args = ap.parse_args()


def verdict(code: int, msg: str, summary: dict):
    summary["verdict"] = {0: "PASSED", 1: "FAILED", 2: "INVALID"}[code]
    summary["reason"] = msg
    if args.summary:
        Path(args.summary).write_text(json.dumps(summary, indent=2) + "\n")
    print(f"[{args.label}] {summary['verdict']}: {msg}")
    sys.exit(code)


summary = {"label": args.label, "junit": args.junit, "pytest_rc": args.pytest_rc, "cases": []}
path = Path(args.junit)
if not path.is_file():
    verdict(2, f"no JUnit XML at {path} (pytest rc={args.pytest_rc})", summary)

root = ET.parse(path).getroot()
counts = {"passed": 0, "failed": 0, "error": 0, "skipped": 0}
for tc in root.iter("testcase"):
    outcome, detail = "passed", ""
    for tag in ("failure", "error", "skipped"):
        el = tc.find(tag)
        if el is not None:
            outcome = {"failure": "failed", "error": "error", "skipped": "skipped"}[tag]
            detail = (el.get("message") or "")[:500]
            break
    counts[outcome] += 1
    summary["cases"].append({"name": f"{tc.get('classname', '')}::{tc.get('name')}", "outcome": outcome, "detail": detail})
# Collection errors appear as <testsuite errors="N"> without a testcase.
suite_errors = sum(int(s.get("errors", 0)) for s in root.iter("testsuite"))
counts["error"] = max(counts["error"], suite_errors)
executed = counts["passed"] + counts["failed"] + counts["error"]
summary["counts"] = counts | {"executed": executed}
print(f"[{args.label}] executed={executed} passed={counts['passed']} failed={counts['failed']} "
      f"error={counts['error']} skipped={counts['skipped']}")
for c in summary["cases"]:
    print(f"[{args.label}]   {c['outcome']:7} {c['name']}" + (f"  -- {c['detail'][:160]}" if c["detail"] else ""))

if executed == 0:
    verdict(2, "no test executed (zero collected, or all skipped)", summary)
if executed < args.min_tests:
    verdict(2, f"executed {executed} tests, fewer than the {args.min_tests} required", summary)
if args.expect_passed is not None and counts["passed"] != args.expect_passed:
    verdict(1, f"passed {counts['passed']}, expected {args.expect_passed}", summary)
if counts["failed"] + counts["error"] > args.max_failures:
    verdict(1, f"{counts['failed'] + counts['error']} failures/errors (allowed {args.max_failures})", summary)
verdict(0, f"passed {counts['passed']} of {executed} executed", summary)
