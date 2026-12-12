# Filesystem tasks

Filesystem operations act on the files under a filesystem resource's root on the schedd's host, as your account, with your account's permissions. Each request returns a task at once; the operation runs as a short HTCondor job and its result is read from the task.

The examples use the variables from [Client tools](clients.md#curl) and a filesystem resource's id:

```sh
FS=$(curl -s $API/filesystem/resources | jq -r '.[] | select(.name == "home") | .id')
```

## Paths

Every path is absolute and must lie under the resource's root: with a root of `/home`, `/home/alice/data.txt` works and `data.txt` or `/tmp/data.txt` does not. A path with a `..` component, or a symbolic link that leads out of the root, is refused. `GET /storage/locations/{resource_id}` gives your own directory on the resource.

## Run an operation

```sh
curl -s -X POST -H "$AUTH" -H 'Content-Type: application/json' \
    "$API/filesystem/ls/$FS" -d '{"path": "/home/alice/iri"}'
```

```json
{"task_id": "1301.0-6f1c0a…", "task_uri": "https://iri.example.org/api/v2/task/1301.0-6f1c0a…"}
```

## Read the result

Poll the task until its `status` is `completed`, `failed` or `canceled`. It is `pending` until the job starts and `active` while it runs; most operations finish in one to two seconds.

```sh
curl -s -H "$AUTH" "$API/task/1301.0-6f1c0a…" | jq '{status, result}'
```

`result` holds the operation's answer, in the same form as the IRI reference implementation's. A failed operation has `status` `failed` and a `result.output` that starts with `Error:` and says why, for example a missing file or a permission the account lacks.

`GET /task` lists your tasks from the last day (`IRI_TASK_RETENTION`). `DELETE /task/{task_id}` removes a task and its result.

How long a result stays readable:

- A result up to 16 KiB is kept with the task's record and can be read again for as long as the task is listed.
- A larger result (`download`, long `ls`, `view`, `head` or `tail` output) can be read for 5 minutes after it is first read (`IRI_TASK_LINGER`), or for a day if it is never read. After that the task answers `Error: the task's result is no longer available`.

## Operations

All operations are `POST /filesystem/<operation>/{resource_id}` with a JSON body, except `upload`.

| Operation | Body | Result |
|---|---|---|
| `ls` | `path`, `showHidden`, `numericUid`, `recursive`, `dereference` | The entries |
| `stat` | `path`, `dereference` | The file's metadata |
| `file` | `path` | The file's type |
| `head` | `path`, `bytes` or `lines`, `skipTrailing` | The first bytes or lines |
| `tail` | `path`, `bytes` or `lines`, `skipHeading` | The last bytes or lines |
| `view` | `path`, `size`, `offset` | `size` bytes from `offset` |
| `checksum` | `path` | The file's SHA-256 |
| `download` | `path` | The file's content, base64 |
| `upload` | multipart `file`; `path` in the query | The written file |
| `mkdir` | `path`, `parent` | The new directory |
| `rm` | `path` | |
| `mv` | `path`, `target_path` | |
| `cp` | `path`, `target_path`, `dereference` | |
| `symlink` | `path`, `link_path` | |
| `chmod` | `path`, `mode` | The file's new metadata |
| `compress` | `path`, `target_path`, `match_pattern`, `dereference` | A `tar.gz` archive at `target_path` |
| `extract` | `path`, `target_path` | The archive's content under `target_path` |
| `chown` | | `501`: an operation running as you cannot give a file to someone else |

`compress` and `extract` support `tar.gz` (`urn:doe-iri:compression:gzip`) only. `extract` refuses an archive member that would land outside `target_path`.

### Download

```sh
TASK=$(curl -s -X POST -H "$AUTH" -H 'Content-Type: application/json' \
    "$API/filesystem/download/$FS" -d '{"path": "/home/alice/iri/hello.out"}' | jq -r .task_id)
# once the task has completed:
curl -s -H "$AUTH" "$API/task/$TASK" | jq -r .result.output | base64 -d > hello.out
```

### Upload

```sh
curl -s -X POST -H "$AUTH" -F file=@input.dat \
    "$API/filesystem/upload/$FS?path=/home/alice/iri/input.dat"
```

## Size limits

`view`, `head`, `tail`, `download` and `upload` handle at most 5 MiB (5242880 bytes) unless the facility sets other limits. A larger upload is refused with `422` before a task starts; a larger file for the others fails its task with an `Error:` naming the limit. `ls` returns at most 100000 entries. Move larger data with the facility's data transfer service, if it lists one among its resources.
