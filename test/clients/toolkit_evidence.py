"""Read what the toolkit's integration test actually did, from its pytest log.

test_iri_integration.py passes even when the job's stdout could not be
downloaded (it compares job.local_files with the fetch result, and both are
empty), so a passed count alone does not show output retrieval worked.

  toolkit_evidence.py PYTEST_LOG OUT.json [--require-output]

With --require-output, exit 1 unless stdout was fetched and contains the
job's expected text ("Hello AmSC"). Always writes OUT.json.
"""
import ast
import json
import re
import sys
from pathlib import Path

log_path, out_path = sys.argv[1], sys.argv[2]
require_output = "--require-output" in sys.argv[3:]
text = Path(log_path).read_text(errors="replace")


def first(pattern, cast=str):
    m = re.search(pattern, text, re.M)
    return cast(m.group(1)) if m else None


ev = {
    "api_version": first(r"Detected API version (\d+)", int) or first(r"Using cached API version (\d+)", int),
    "discover_total": first(r"^\s*Total items: (\d+)", int),
    "discover_compute": first(r"^\s*Compute:\s+(\d+)", int),
    "discover_storage": first(r"^\s*Storage:\s+(\d+)", int),
    "compute_resource": first(r"Using compute resource: (\S+)"),
    "storage_resource_for_output": first(r"Using (?:home|fallback) storage resource '([^']+)'"),
    "job_id": first(r"Job ID: (\S+?),"),
    "final_state": first(r"Completed\. job\.status: JobState\.(\w+)") or first(r"ended with state JobState\.(\w+)"),
    "ls_failed": first(r"ls failed: (.*)$"),
    "fetch_failures": re.findall(r"Could not fetch (\w+) for '[^']*': (.*)$", text, re.M),
    "destroy_state": first(r"Done\. job\.status: JobState\.(\w+)"),
    "destroy_warning": first(r"^\s*Warning: (.*)$"),
}
fetched_raw = first(r"^\s*Fetched: (\{.*\})$")
try:
    ev["fetched"] = ast.literal_eval(fetched_raw) if fetched_raw else None
except (ValueError, SyntaxError):
    ev["fetched"] = fetched_raw
ev["stdout_content"] = first(r"^\s*stdout: (.*)$")
ev["stdout_ok"] = bool(ev["stdout_content"] and "Hello AmSC" in ev["stdout_content"])

Path(out_path).write_text(json.dumps(ev, indent=2) + "\n")
for k, v in ev.items():
    print(f"[toolkit-evidence] {k}: {v}")
if require_output and not ev["stdout_ok"]:
    print("[toolkit-evidence] FAILED: job stdout was not retrieved through the filesystem API")
    sys.exit(1)
