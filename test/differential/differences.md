# Triaged response-shape differences: htcondor-iri vs. the reference implementation

`diff.py` compares the shapes (status, key set, value types, selected headers)
of each recorded operation between our server and the IRI reference
implementation with the demo adapter, for the same client run. Every
difference must match a row below or the run fails.

Format: one table row per entry. The first cell is a glob (`fnmatch`,
case-sensitive) over the difference id printed by `diff.py`, in backticks; the
second is the triage; the third is free text.

- `ours`: our bug, to be fixed (allowed for now; `--fail-on-triage ours` makes it fail).
- `upstream`: a reference/demo-adapter bug, reported to doe-iri.
- `intentional`: a deliberate difference, with the reason.

Difference ids:

    <group> only-in-ours | only-in-reference
    <group> status <ours> != <reference>
    <group> <status> key-missing <path>          the reference has the key, we do not
    <group> <status> key-extra <path>            we have the key, the reference does not
    <group> <status> type <path> <ours> != <reference>
    <group> <status> header <name> <ours> != <reference>

`<group>` is the operationId, or the runner's step label (the generated
client labels each call with its operationId). Example row (indented here so
it is not an entry):

    | `getJob 200 type $.status.exit_code integer|null != integer` | intentional | exit_code is null until the job ends |

| Difference (glob) | Triage | Note |
|---|---|---|
