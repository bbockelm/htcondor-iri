# Web interface layout and components

The pages follow the visual language of the golang-htcondor web interface: a dark sidebar, white content panels with light borders, small uppercase section labels, compact inputs, and pill-shaped status badges. The styles are plain CSS in `web/app/globals.css`; the components are in `web/components`.

## Shell

- A sidebar (`components/Nav.tsx`) holds the facility's name, the navigation and the logged-in user with **Log out**. Below 900 px wide it collapses into a top bar with a menu button that opens it as a drawer.
- Each page starts with a title and one line saying what the page is for. Content sits in panels (`.panel`) with a small uppercase heading.
- The service mode's banner (read-only or maintenance) sits above the page content on every page.

## Components

| Component | Use |
|---|---|
| `Field` | A labelled input: label, the control, one line of help, and the validation message in place of the help when the value is wrong. Every form input on the submit page is a `Field`. |
| `KeyValueEditor` | Environment variables: one row per variable with name and value inputs, **Add** and remove buttons, and checks for empty, duplicate and invalid names. |
| `ListEditor` | Arguments: one input per argument, in order, with add, remove and reorder. |
| `DropZone` | A dashed area that takes files by drag and drop or a file chooser, lists them with size and a remove button, and marks files over the upload limit. |
| `DirectoryPicker` | A dialog that browses a filesystem resource through the API's `ls` and returns a directory. It offers only directories the user can list. |
| `DataTable` | Sortable columns, a filter box matching any cell's text, rows keyed by id, fixed column widths, and an empty state. The activity, admin and file tables use it. |
| `Disclosure` | A `<details>` panel for secondary content: the raw JSON of a JobSpec, the API's answer, advanced inputs. |
| `JobSpecView` | A JobSpec as labelled fields, with arguments and environment as lists. |
| `StateBadge` | The IRI state as a coloured pill. |

## Pages

### Home

For a visitor who is not logged in: the facility's name, one sentence on what the site is, **Log in**, and the resource status.

For a logged-in user, an at-a-glance dashboard:

1. At a glance: the dashboard of `/web/api/dashboard` (what is running for the user now, and what finished, the core-hours used and the data moved in the last 24 hours or 7 days, with charts).
2. Your jobs: the jobs in the queue and the most recent completions, live from the activity list.
3. Facility and resource status: the service mode, each resource's current status, and open incidents.
4. Your allocations: per project, the allocation, usage, remaining and reserved node-hours, from the API's account endpoints.

The introduction is one short paragraph below these.

### Submit

1. **Start from an example**: the presets as cards across the top. Selecting one fills the form and marks the job a test job.
2. **What to run**: resource, executable, arguments (`ListEditor`), working directory (`DirectoryPicker`), input files (`DropZone`), job name.
3. **Resources**: queue (a choice of the resource's queues), duration, project (a choice of the user's projects, with the allocation remaining), memory and cores.
4. **Advanced** (closed by default): nodes, processes, environment (`KeyValueEditor`), standard output and error paths.
5. **Submit**, with the test job checkbox beside it. The JobSpec JSON is in a closed `Disclosure` below.

Basic inputs: resource, executable, arguments, directory, input files, name, queue, duration, project, memory, cores. Advanced inputs: nodes, processes, environment, standard output, standard error.

Each input has help text and a default; numbers are checked against their bounds before the form can be sent.

After **Submit** the page shows the upload and submit progress, then goes to the job's page, which shows "Submitted, waiting for the job to appear" until the activity list has the job.

### Files

Two panels side by side (stacked on a narrow screen):

- **Directory**: breadcrumbs, the listing (`DataTable`), and the actions (new directory, upload by `DropZone`).
- **File**: the selected file's details and actions (view, download, rename, delete), and its content when viewed.

Only listable directories are links: directories inside the filesystem's root whose permissions let the user read and enter them, and the ancestors of the current directory the user has been able to list. A directory whose permissions are unknown to the page (group access) is listed before the page moves into it, and marked when that fails. Symbolic links that lead out of the root are shown but not opened.

### Activity

Four tables (jobs and tasks, in the queue and in history) in `DataTable`s, all sortable and filtered by one search box. Live events update rows in place. A job that leaves the queue moves to history at once, with its last known state, until its history record arrives.

### Job and task detail

The row's fields as a definition list, the JobSpec as a `JobSpecView`, and the raw JSON and the API's answer in closed `Disclosure`s.
