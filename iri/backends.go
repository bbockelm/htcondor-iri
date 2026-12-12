package iri

import (
	"context"
	"io"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/principal"
)

// The interfaces in this file are what the handler needs from the rest of
// htcondor-iri. Each one serves one or two operation groups; a nil value in
// Deps makes its groups answer 501 and drops their operations from the
// served OpenAPI document.
//
// Conventions shared by every method:
//
//   - The handler has already authenticated the caller, checked that each
//     resource id names a configured resource of the right kind, and
//     validated parameters and bodies against the pinned schema.
//   - Errors of type *Error reach the client as that status and detail
//     (use NotFound, Unprocessable, NotImplemented, Conflict, ...). Any
//     other error is logged and answered 500 with no detail.
//   - A job, task, project or allocation that exists but is not the
//     caller's is reported as not found, never as forbidden.
//   - Returned values carry content only. The handler fills every
//     URL-valued field (self_uri, *_uri, task_uri) and every _links member;
//     values a backend puts there are replaced.

// Compute runs jobs on compute resources (operation group "compute",
// except getComputeResources, which the handler answers from the Catalog).
type Compute interface {
	// Submit creates a job from spec on the compute resource resourceID,
	// as p. key is the Idempotency-Key header, "" when absent.
	//
	// A JobSpec field the deployment cannot honor at all is refused with
	// NotImplemented naming the field; a field whose value is wrong, with
	// Unprocessable. A replay of key with a different body is
	// Unprocessable; a concurrent duplicate of key is Conflict with a
	// retry delay.
	Submit(ctx context.Context, p principal.Principal, resourceID string, spec api.JobSpec, key string) (JobResult, error)

	// Update changes a job that is still queued. Fields that cannot be
	// changed are NotImplemented; a job no longer queued is Conflict.
	// key is handled as in Submit.
	Update(ctx context.Context, p principal.Principal, resourceID, jobID string, spec api.JobSpec, key string) (JobResult, error)

	// Get returns one of p's jobs.
	Get(ctx context.Context, p principal.Principal, resourceID, jobID string, q JobQuery) (api.Job, error)

	// List returns p's jobs on the resource, after page.Offset and at most
	// page.Limit of them. filters is the optional getJobs request body
	// (nil when absent); keys the backend does not understand are
	// Unprocessable.
	List(ctx context.Context, p principal.Principal, resourceID string, q JobQuery, page Page, filters map[string]any) ([]api.Job, error)

	// Cancel cancels one of p's jobs.
	Cancel(ctx context.Context, p principal.Principal, resourceID, jobID string) error
}

// JobResult is the outcome of a submit or update.
type JobResult struct {
	Job api.Job
	// IdempotencyReply is sent as the Idempotency-Key-Reply header:
	// "miss" for a first use of the key, "hit" for a replay answered with
	// the job it created. Empty when the request carried no key.
	IdempotencyReply string
}

// JobQuery holds the read options of getJob and getJobs.
type JobQuery struct {
	// Historical includes jobs that have left the queue. getJob defaults
	// it to true, getJobs to false.
	Historical bool
	// IncludeSpec asks for job_spec in each returned job.
	IncludeSpec bool
}

// Page is an offset and limit, already range-checked.
type Page struct {
	Offset int
	Limit  int
}

// FilesystemOp names a filesystem operation by its operationId.
type FilesystemOp string

// Filesystem operations. The comment on each names the Go type of the
// request value Tasks.Submit receives for it.
const (
	OpChmod    FilesystemOp = "chmod"    // api.PutFileChmodRequest
	OpChown    FilesystemOp = "chown"    // api.PutFileChownRequest
	OpFile     FilesystemOp = "file"     // api.PostFileRequest
	OpStat     FilesystemOp = "stat"     // api.PostStatRequest
	OpMkdir    FilesystemOp = "mkdir"    // api.PostMakeDirRequest
	OpSymlink  FilesystemOp = "symlink"  // api.PostFileSymlinkRequest
	OpLs       FilesystemOp = "ls"       // api.PostLsRequest
	OpHead     FilesystemOp = "head"     // api.PostHeadRequest
	OpView     FilesystemOp = "view"     // api.PostViewRequest
	OpTail     FilesystemOp = "tail"     // api.PostTailRequest
	OpChecksum FilesystemOp = "checksum" // api.PostChecksumRequest
	OpRm       FilesystemOp = "rm"       // api.PostRmRequest
	OpCompress FilesystemOp = "compress" // api.PostCompressRequest
	OpExtract  FilesystemOp = "extract"  // api.PostExtractRequest
	OpMv       FilesystemOp = "mv"       // api.PostMoveRequest
	OpCp       FilesystemOp = "cp"       // api.PostCopyRequest
	OpDownload FilesystemOp = "download" // api.PostDownloadRequest
	OpUpload   FilesystemOp = "upload"   // UploadRequest
)

// FilesystemOps lists every filesystem operation in specification order.
var FilesystemOps = []FilesystemOp{
	OpChmod, OpChown, OpFile, OpStat, OpMkdir, OpSymlink, OpLs, OpHead, OpView,
	OpTail, OpChecksum, OpRm, OpCompress, OpExtract, OpMv, OpCp, OpDownload, OpUpload,
}

// UploadRequest is the request value of OpUpload.
type UploadRequest struct {
	// Path is the required path query parameter.
	Path string
	// Filename is the file part's file name, as the client sent it.
	Filename string
	// Content is the file part. It is valid only until Submit returns.
	Content io.Reader
}

// Tasks runs filesystem operations as tasks and reports on them
// (operation groups "filesystem" and "task", except
// getFilesystemResources, which the handler answers from the Catalog).
type Tasks interface {
	// Supports reports whether op is implemented. An unsupported operation
	// answers 501, is dropped from the served OpenAPI document, and is
	// never advertised in a resource's links. It must not change while
	// the server runs.
	Supports(op FilesystemOp) bool

	// Submit starts op on the filesystem resource resourceID, as p, and
	// returns the new task's id. request is the decoded request body, of
	// the type named beside op's constant.
	Submit(ctx context.Context, p principal.Principal, resourceID string, op FilesystemOp, request any) (taskID string, err error)

	// Get returns one of p's tasks.
	Get(ctx context.Context, p principal.Principal, taskID string) (api.Task, error)

	// List returns p's tasks.
	List(ctx context.Context, p principal.Principal) ([]api.Task, error)

	// Delete removes one of p's tasks and returns the message the client
	// receives (the response body is a JSON string).
	Delete(ctx context.Context, p principal.Principal, taskID string) (string, error)
}

// Account reports the caller's capabilities, projects and allocations
// (operation group "account", except whoami, which the handler answers
// from the Principal whenever the caller authenticates).
//
// The handler answers the single-object operations by listing and
// selecting by id, and applies the name, modified_since, offset and limit
// filters of getCapabilities itself.
type Account interface {
	// Capabilities lists the facility's capabilities. getCapabilities and
	// getCapability are public in the specification, so there is no caller.
	Capabilities(ctx context.Context) ([]api.Capability, error)

	// Projects lists p's projects.
	Projects(ctx context.Context, p principal.Principal) ([]api.Project, error)

	// ProjectAllocations lists the allocations of one of p's projects.
	// An unknown project, or one that is not p's, is NotFound.
	ProjectAllocations(ctx context.Context, p principal.Principal, projectID string) ([]ProjectAllocation, error)

	// UserAllocations lists the user allocations within one project
	// allocation. Unknown or foreign ids are NotFound.
	UserAllocations(ctx context.Context, p principal.Principal, projectID, projectAllocationID string) ([]api.UserAllocation, error)
}

// ProjectAllocation is an allocation together with the capability it
// draws on, from which the handler builds capability_uri.
type ProjectAllocation struct {
	Allocation   api.ProjectAllocation
	CapabilityID string
}

// Status reports live resource status, incidents and events (operation
// group "status"; the resources themselves come from the Catalog).
// Everything here is public: it must never name users, projects or jobs.
type Status interface {
	// ResourceStatus returns the current status of the given resources.
	// A resource missing from the result is reported as unknown.
	ResourceStatus(ctx context.Context, resourceIDs []string) (map[string]api.Status, error)

	// Incidents lists incidents matching params, including its offset and
	// limit (FilterIncidents applies them to a slice).
	Incidents(ctx context.Context, params api.GetIncidentsParams) ([]Incident, error)

	// Incident returns one incident, or NotFound.
	Incident(ctx context.Context, id string) (Incident, error)

	// Events lists events matching params, including its offset and limit
	// (FilterEvents applies them to a slice).
	Events(ctx context.Context, params api.GetEventsByIncidentParams) ([]Event, error)

	// Event returns one event, or NotFound.
	Event(ctx context.Context, id string) (Event, error)
}

// Incident is an incident and the ids it refers to, from which the handler
// builds resource_uris, event_uris and the HAL links.
type Incident struct {
	Incident    api.Incident
	ResourceIDs []string
	EventIDs    []string
}

// Event is an event and the ids it refers to.
type Event struct {
	Event      api.Event
	ResourceID string
	IncidentID string // "" for an event outside any incident
}

// Storage reports storage locations and access endpoints of filesystem
// resources (operation group "storage").
type Storage interface {
	// Locations lists the storage locations of resourceID visible to p.
	Locations(ctx context.Context, p principal.Principal, resourceID string, params api.GetStorageLocationsParams) ([]api.StorageInstance, error)

	// AccessEndpoints lists the access endpoints of resourceID.
	AccessEndpoints(ctx context.Context, p principal.Principal, resourceID string, params api.GetStorageAccessEndpointsParams) ([]api.AccessEndpoint, error)
}
