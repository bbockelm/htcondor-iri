"""Call all 48 IRI v2 operations through the generated amsc-iri-v2 client.

  generated_client_all_ops.py --base-url URL --token TOKEN --out RESULTS.json
      [--fs-resource ID] [--compute-resource ID] [--storage-resource ID]
      [--fs-dir DIR] [--job-dir DIR] [--account A] [--queue Q]
      [--expect-ops 48] [--unimplemented FILE|OP,OP,...] [--allow-not-ok OP[,OP...]]
      [--task-timeout SECONDS]

The client's generated methods run unmodified. A subclass of its ApiClient
only observes each response (status, headers) before the generated code
deserializes it, so a response that the strict models reject is recorded as
"parse_error" together with its HTTP status.

Ids the script needs (site, resource, incident, event, capability, project,
allocations, job, task) are discovered from the server. When a list is empty
the single-item operation is still called, with a nonexistent id, and is
expected to answer 404 with a Problem body.

Per operation the result records: HTTP status, outcome (ok, parse_error,
http_error, not_called), the parsed model type or the error, the
Problem-parsed flag for errors, Idempotency-Key-Reply where relevant, and for
filesystem operations the task's final status and result shape.

--unimplemented names the operations the server answers 501 for by design
(a file with one operationId per line, # comments allowed, or a comma-separated
list): each must answer 501 with a Problem body.

Exit codes: 2 INVALID (fewer than --expect-ops operations reached the
server), 1 FAILED (an operation not listed in --unimplemented or
--allow-not-ok is not "ok", a declared-unimplemented operation did not answer
501, or a filesystem task did not complete), 0 PASSED.
"""
import argparse
import base64
import json
import sys
import time
import uuid
from pathlib import Path

import amsc_iri_v2 as iri
from amsc_iri_v2.api_client import ApiClient
from amsc_iri_v2.exceptions import ApiException
from amsc_iri_v2.models.problem import Problem

OFFICIAL_OPS = [
    "getCapabilities", "getCapability", "getProjects", "getProject", "getProjectAllocationsByProject",
    "getProjectAllocationByProject", "getUserAllocationsByProjectAllocation", "getUserAllocationByProjectAllocation",
    "whoami", "getComputeResources", "launchJob", "updateJob", "getJob", "getJobs", "cancelJob", "getFacility",
    "getSites", "getSite", "getFilesystemResources", "chmod", "chown", "file", "stat", "mkdir", "symlink", "ls",
    "head", "view", "tail", "checksum", "rm", "compress", "extract", "mv", "cp", "download", "upload",
    "getResources", "getResource", "getIncidents", "getIncident", "getEventsByIncident", "getEventByIncident",
    "getStorageLocations", "getStorageAccessEndpoints", "getTask", "deleteTask", "getTasks",
]
NONEXISTENT = "iri-harness-nonexistent-0000"
TERMINAL_TASK = {"completed", "failed", "canceled"}


class RecordingApiClient(ApiClient):
    """Remembers the last response's status and headers; changes nothing."""

    last = None

    def call_api(self, method, url, *a, **kw):
        self.last = {"method": method, "url": url}
        return super().call_api(method, url, *a, **kw)

    def response_deserialize(self, response_data, response_types_map=None):
        self.last.update(status=response_data.status, headers={k.lower(): v for k, v in response_data.headers.items()})
        return super().response_deserialize(response_data, response_types_map)


ap = argparse.ArgumentParser()
ap.add_argument("--base-url", required=True, help="server root, without /api/v2")
ap.add_argument("--token", required=True)
ap.add_argument("--out", required=True)
ap.add_argument("--fs-resource")
ap.add_argument("--compute-resource")
ap.add_argument("--storage-resource")
ap.add_argument("--fs-dir", default="", help="existing directory on the filesystem resource to work under (default: relative paths)")
ap.add_argument("--job-dir", default="/tmp")
ap.add_argument("--account", default="interactive")
ap.add_argument("--queue", default="default")
ap.add_argument("--expect-ops", type=int, default=len(OFFICIAL_OPS))
ap.add_argument("--unimplemented", default="", help="operationIds that must answer 501: a file (one per line) or a,b,c")
ap.add_argument("--allow-not-ok", default="", help="comma-separated operationIds allowed to be other than ok")
ap.add_argument("--task-timeout", type=float, default=120.0)
args = ap.parse_args()

cfg = iri.Configuration(host=args.base_url.rstrip("/"), access_token=args.token)
client = RecordingApiClient(cfg)
apis = {name: getattr(iri, f"{name}Api")(client) for name in ("Account", "Compute", "Facility", "Filesystem", "Status", "Storage", "Task")}
results: dict[str, dict] = {}
extra_calls: list[dict] = []
seen_task_ids: dict[str, str] = {}


def model_summary(data):
    if data is None:
        return None
    if isinstance(data, list):
        return {"type": f"list[{type(data[0]).__name__ if data else ''}]", "len": len(data)}
    return {"type": type(data).__name__}


def call(op_id: str, fn, *fargs, record=True, step=None, **fkw):
    """Call one generated method (its *_with_http_info form); return the parsed data or None."""
    client.last = None
    rec = {"operationId": op_id}
    data = None
    try:
        resp = fn(*fargs, _headers={"X-Harness-Step": step or op_id}, **fkw)
        data = resp.data
        rec.update(outcome="ok", status=resp.status_code, model=model_summary(data))
    except ApiException as exc:
        rec.update(outcome="http_error", status=exc.status, problem_parsed=isinstance(exc.data, Problem),
                   error=(exc.body or "")[:400])
    except Exception as exc:  # noqa: BLE001 - strict parsing and request validation errors land here
        if client.last and "status" in client.last:
            rec.update(outcome="parse_error", status=client.last["status"], error=f"{type(exc).__name__}: {exc}"[:1500])
        else:
            rec.update(outcome="not_called", status=None, error=f"{type(exc).__name__}: {exc}"[:600])
    if client.last and "headers" in client.last:
        reply = client.last["headers"].get("idempotency-key-reply")
        if reply is not None:
            rec["idempotency_key_reply"] = reply
    print(f"  {op_id:40} {str(rec.get('status')):4} {rec['outcome']}" + (f"  {rec.get('error', '')[:140]}" if rec["outcome"] != "ok" else ""), flush=True)
    if record:
        if op_id in results:
            extra_calls.append(rec)
        else:
            results[op_id] = rec
    else:
        extra_calls.append(rec)
    return data


def first_id(items, pred=lambda _: True):
    for it in items or []:
        if pred(it):
            return it.id
    return None


def shape(v):
    if isinstance(v, dict):
        return {k: shape(x) for k, x in sorted(v.items())}
    if isinstance(v, list):
        return [shape(v[0])] if v else []
    return type(v).__name__


def wait_task(op_id: str, submit):
    """Poll getTask (deadline-bounded) until the task is terminal; attach the outcome to op_id's record."""
    rec = results.get(op_id)
    if submit is None or rec is None or rec["outcome"] != "ok":
        return None
    task_id = submit.task_id
    rec["task_id"] = task_id
    if task_id in seen_task_ids:
        # Two submissions answered with one task id: the second operation's result is unreadable.
        rec["task"] = {"status": "task_id_reused", "reused_from": seen_task_ids[task_id]}
        return None
    seen_task_ids[task_id] = op_id
    deadline = time.monotonic() + args.task_timeout
    task, interval = None, 0.2
    while time.monotonic() < deadline:
        task = call("getTask", apis["Task"].get_task_with_http_info, task_id, step=f"getTask:{op_id}")
        if task is None:
            break
        status = task.status.value if hasattr(task.status, "value") else task.status
        if status in TERMINAL_TASK:
            rec["task"] = {"status": status, "result_shape": shape(task.result)}
            return task
        time.sleep(interval)
        interval = min(interval * 2, 2.0)
    rec["task"] = {"status": "timeout" if task is not None else "unreadable"}
    return task


A, C, F, FS, S, ST, T = (apis[k] for k in ("Account", "Compute", "Facility", "Filesystem", "Status", "Storage", "Task"))
print(f"generated client amsc-iri-v2 against {args.base_url}", flush=True)

# facility
call("getFacility", F.get_facility_with_http_info)
sites = call("getSites", F.get_sites_with_http_info)
call("getSite", F.get_site_with_http_info, first_id(sites) or NONEXISTENT)

# status
resources = call("getResources", S.get_resources_with_http_info) or []
call("getResource", S.get_resource_with_http_info, first_id(resources) or NONEXISTENT)
incidents = call("getIncidents", S.get_incidents_with_http_info)
incident_id = first_id(incidents)
call("getIncident", S.get_incident_with_http_info, incident_id or NONEXISTENT)
events = call("getEventsByIncident", S.get_events_by_incident_with_http_info, incident_id=incident_id)
call("getEventByIncident", S.get_event_by_incident_with_http_info, first_id(events) or NONEXISTENT)

# account
caps = call("getCapabilities", A.get_capabilities_with_http_info)
call("getCapability", A.get_capability_with_http_info, first_id(caps) or NONEXISTENT)
who = call("whoami", A.whoami_with_http_info)
projects = call("getProjects", A.get_projects_with_http_info)
project_id = first_id(projects) or NONEXISTENT
call("getProject", A.get_project_with_http_info, project_id)
pallocs = call("getProjectAllocationsByProject", A.get_project_allocations_by_project_with_http_info, project_id)
palloc_id = first_id(pallocs) or NONEXISTENT
call("getProjectAllocationByProject", A.get_project_allocation_by_project_with_http_info, project_id, palloc_id)
uallocs = call("getUserAllocationsByProjectAllocation", A.get_user_allocations_by_project_allocation_with_http_info, project_id, palloc_id)
call("getUserAllocationByProjectAllocation", A.get_user_allocation_by_project_allocation_with_http_info,
     project_id, palloc_id, first_id(uallocs) or NONEXISTENT)

# compute
compute_resources = call("getComputeResources", C.get_compute_resources_with_http_info) or []
compute_id = args.compute_resource or first_id(compute_resources) or NONEXISTENT
spec = iri.JobSpec.from_dict({
    "executable": "/bin/sh",
    "arguments": ["-c", "echo hello from the iri harness"],
    "name": "iri-harness-all-ops",
    "directory": args.job_dir,
    "stdout_path": f"{args.job_dir.rstrip('/')}/iri-harness-all-ops.out",
    "stderr_path": f"{args.job_dir.rstrip('/')}/iri-harness-all-ops.err",
    "resources": {"node_count": 1, "process_count": 1, "cpu_cores_per_process": 1, "memory": 268435456, "exclusive_node_use": False},
    "attributes": {"duration": 300, "queue_name": args.queue, "account": args.account},
})
key = str(uuid.uuid4())
job = call("launchJob", C.launch_job_with_http_info, compute_id, spec, idempotency_key=key)
job_id = job.id if job else NONEXISTENT
# Replay with the same key and body: the reference answers Idempotency-Key-Reply: hit.
replay = call("launchJob", C.launch_job_with_http_info, compute_id, spec, idempotency_key=key)
results["launchJob"]["replay"] = {"status": extra_calls[-1].get("status"), "idempotency_key_reply": extra_calls[-1].get("idempotency_key_reply"),
                                  "same_job_id": bool(replay and job and replay.id == job.id)}
call("getJob", C.get_job_with_http_info, compute_id, job_id)
call("getJobs", C.get_jobs_with_http_info, compute_id)
spec_update = iri.JobSpec.from_dict(spec.to_dict() | {"attributes": {"duration": 600, "queue_name": args.queue, "account": args.account}})
call("updateJob", C.update_job_with_http_info, compute_id, job_id, spec_update, idempotency_key=str(uuid.uuid4()))
call("cancelJob", C.cancel_job_with_http_info, compute_id, job_id)

# filesystem
fs_resources = call("getFilesystemResources", FS.get_filesystem_resources_with_http_info) or []
fs_id = args.fs_resource or first_id(fs_resources) or NONEXISTENT
base = f"{args.fs_dir.rstrip('/')}/" if args.fs_dir else ""
d = f"{base}iri-harness-{uuid.uuid4().hex[:8]}"
content = b"hello from the iri harness\nsecond line\n"
wait_task("mkdir", call("mkdir", FS.mkdir_with_http_info, fs_id, iri.PostMakeDirRequest(path=d, parent=True)))
wait_task("upload", call("upload", FS.upload_with_http_info, fs_id, f"{d}/hello.txt", ("hello.txt", content)))
wait_task("ls", call("ls", FS.ls_with_http_info, fs_id, iri.PostLsRequest(path=d)))
wait_task("stat", call("stat", FS.stat_with_http_info, fs_id, iri.PostStatRequest(path=f"{d}/hello.txt")))
wait_task("file", call("file", FS.file_with_http_info, fs_id, iri.PostFileRequest(path=f"{d}/hello.txt")))
wait_task("head", call("head", FS.head_with_http_info, fs_id, iri.PostHeadRequest(path=f"{d}/hello.txt", lines=1)))
wait_task("tail", call("tail", FS.tail_with_http_info, fs_id, iri.PostTailRequest(path=f"{d}/hello.txt", lines=1)))
wait_task("view", call("view", FS.view_with_http_info, fs_id, iri.PostViewRequest(path=f"{d}/hello.txt", size=5, offset=0)))
wait_task("checksum", call("checksum", FS.checksum_with_http_info, fs_id, iri.PostChecksumRequest(path=f"{d}/hello.txt")))
dl = wait_task("download", call("download", FS.download_with_http_info, fs_id, iri.PostDownloadRequest(path=f"{d}/hello.txt")))
if dl is not None and isinstance(dl.result, dict) and isinstance(dl.result.get("output"), str):
    try:
        results["download"]["content_roundtrip"] = base64.b64decode(dl.result["output"], validate=True) == content
    except ValueError:
        results["download"]["content_roundtrip"] = "output is not base64"
wait_task("chmod", call("chmod", FS.chmod_with_http_info, fs_id, iri.PutFileChmodRequest(path=f"{d}/hello.txt", mode="644")))
owner = who.username if who is not None else "nobody"
wait_task("chown", call("chown", FS.chown_with_http_info, fs_id, iri.PutFileChownRequest(path=f"{d}/hello.txt", owner=owner)))
wait_task("cp", call("cp", FS.cp_with_http_info, fs_id, iri.PostCopyRequest(path=f"{d}/hello.txt", target_path=f"{d}/copy.txt")))
wait_task("mv", call("mv", FS.mv_with_http_info, fs_id, iri.PostMoveRequest(path=f"{d}/copy.txt", target_path=f"{d}/moved.txt")))
wait_task("symlink", call("symlink", FS.symlink_with_http_info, fs_id, iri.PostFileSymlinkRequest(path=f"{d}/hello.txt", link_path=f"{d}/link.txt")))
wait_task("compress", call("compress", FS.compress_with_http_info, fs_id, iri.PostCompressRequest(path=f"{d}/hello.txt", target_path=f"{d}/archive.tar.gz")))
wait_task("extract", call("extract", FS.extract_with_http_info, fs_id, iri.PostExtractRequest(path=f"{d}/archive.tar.gz", target_path=f"{d}/extracted")))
wait_task("rm", call("rm", FS.rm_with_http_info, fs_id, iri.PostRmRequest(path=f"{d}/moved.txt")))

# task
call("getTasks", T.get_tasks_with_http_info)
if "getTask" not in results:
    call("getTask", T.get_task_with_http_info, NONEXISTENT)
call("deleteTask", T.delete_task_with_http_info, results.get("rm", {}).get("task_id") or NONEXISTENT)

# storage
storage_id = args.storage_resource or fs_id
call("getStorageLocations", ST.get_storage_locations_with_http_info, storage_id)
call("getStorageAccessEndpoints", ST.get_storage_access_endpoints_with_http_info, storage_id)

# Verdict
missing = [op for op in OFFICIAL_OPS if op not in results]
called = [op for op, r in results.items() if r.get("status") is not None]


def op_list(spec: str) -> set[str]:
    if not spec:
        return set()
    f = Path(spec)
    if f.is_file():
        return {ln.split("#", 1)[0].strip() for ln in f.read_text().splitlines()} - {""}
    return {x.strip() for x in spec.split(",") if x.strip()}


unimplemented = op_list(args.unimplemented)
allowed = {x for x in args.allow_not_ok.split(",") if x}
not_ok = sorted(op for op, r in results.items() if r["outcome"] != "ok" and op not in allowed | unimplemented)
not_501 = sorted(op for op in unimplemented
                 if not (results.get(op, {}).get("status") == 501 and results[op].get("problem_parsed")))
bad_tasks = sorted(op for op, r in results.items()
                   if "task" in r and r["task"]["status"] != "completed" and op not in allowed | unimplemented)
counts = {}
for r in results.values():
    counts[r["outcome"]] = counts.get(r["outcome"], 0) + 1
task_counts = {}
for r in results.values():
    if "task" in r:
        task_counts[r["task"]["status"]] = task_counts.get(r["task"]["status"], 0) + 1

if len(called) < args.expect_ops or missing:
    verdict, code = "INVALID", 2
elif not_ok or not_501 or bad_tasks:
    verdict, code = "FAILED", 1
else:
    verdict, code = "PASSED", 0
summary = {
    "verdict": verdict, "base_url": args.base_url, "client": "amsc-iri-v2",
    "operations_expected": args.expect_ops, "operations_called": len(called), "missing": missing,
    "outcome_counts": counts, "task_counts": task_counts, "not_ok": not_ok, "tasks_not_completed": bad_tasks,
    "unimplemented": sorted(unimplemented), "unimplemented_not_501": not_501, "allowed_not_ok": sorted(allowed), "results": results, "extra_calls": extra_calls,
}
Path(args.out).write_text(json.dumps(summary, indent=2, default=str) + "\n")
print(f"[generated-client] called {len(called)}/{args.expect_ops} operations; outcomes {counts}; tasks {task_counts}")
if missing:
    print(f"[generated-client] never called: {missing}")
if not_ok:
    print(f"[generated-client] not ok: {not_ok}")
if not_501:
    print(f"[generated-client] declared unimplemented, but no 501 with a Problem body: {not_501}")
if bad_tasks:
    print(f"[generated-client] tasks not completed: {bad_tasks}")
print(f"[generated-client] {verdict}")
sys.exit(code)
