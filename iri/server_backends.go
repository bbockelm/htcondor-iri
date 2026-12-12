package iri

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/bbockelm/htcondor-iri/api"
)

// ---- compute ----

func (s *server) GetComputeResources(ctx context.Context, _ api.GetComputeResourcesRequestObject) (api.GetComputeResourcesResponseObject, error) {
	return api.GetComputeResources200JSONResponse(s.resourcesOfKind(ctx, KindCompute)), nil
}

// job adds the URL-valued parts of a job representation.
func (s *server) job(base, resourceID string, j api.Job) api.Job {
	self := base + "/compute/status/" + url.PathEscape(resourceID) + "/" + url.PathEscape(j.Id)
	l := newLinks(self, ProfileJob)
	state := api.JobState("")
	if j.Status != nil {
		state = j.Status.State
	}
	ops := false
	switch state {
	case api.JobStateCompleted, api.JobStateFailed, api.JobStateCanceled:
	default:
		if s.h.enabled["cancelJob"] {
			l.operation("cancel-job", base+"/compute/cancel/"+url.PathEscape(resourceID)+"/"+url.PathEscape(j.Id), false)
			ops = true
		}
	}
	if (state == api.JobStateNew || state == api.JobStateQueued) && s.h.enabled["updateJob"] {
		l.operation("update-job", base+"/compute/job/"+url.PathEscape(resourceID)+"/"+url.PathEscape(j.Id), false)
		ops = true
	}
	if ops {
		l.one("service-desc", base+"/openapi.json", "", serviceDescType, false)
	}
	j.UnderscoreLinks = &l.m
	return j
}

// jobResponse writes a job with the Idempotency-Key-Reply header.
type jobResponse struct {
	job   api.Job
	reply string
}

func (r jobResponse) write(w http.ResponseWriter) error {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(r.job); err != nil {
		return err
	}
	if r.reply != "" {
		w.Header().Set("Idempotency-Key-Reply", r.reply)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err := buf.WriteTo(w)
	return err
}

type launchJobResponse struct{ jobResponse }

func (r launchJobResponse) VisitLaunchJobResponse(w http.ResponseWriter) error { return r.write(w) }

type updateJobResponse struct{ jobResponse }

func (r updateJobResponse) VisitUpdateJobResponse(w http.ResponseWriter) error { return r.write(w) }

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (s *server) LaunchJob(ctx context.Context, req api.LaunchJobRequestObject) (api.LaunchJobResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.requireResource(req.ResourceId, KindCompute); err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, BadRequest("A JobSpec request body is required.")
	}
	res, err := s.h.deps.Compute.Submit(ctx, p, req.ResourceId, *req.Body, deref(req.Params.IdempotencyKey))
	if err != nil {
		return nil, err
	}
	return launchJobResponse{jobResponse{s.job(s.h.apiBase(ctx), req.ResourceId, res.Job), res.IdempotencyReply}}, nil
}

func (s *server) UpdateJob(ctx context.Context, req api.UpdateJobRequestObject) (api.UpdateJobResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.requireResource(req.ResourceId, KindCompute); err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, BadRequest("A JobSpec request body is required.")
	}
	res, err := s.h.deps.Compute.Update(ctx, p, req.ResourceId, req.JobId, *req.Body, deref(req.Params.IdempotencyKey))
	if err != nil {
		return nil, err
	}
	return updateJobResponse{jobResponse{s.job(s.h.apiBase(ctx), req.ResourceId, res.Job), res.IdempotencyReply}}, nil
}

func (s *server) GetJob(ctx context.Context, req api.GetJobRequestObject) (api.GetJobResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.requireResource(req.ResourceId, KindCompute); err != nil {
		return nil, err
	}
	q := JobQuery{Historical: true}
	if req.Params.Historical != nil {
		q.Historical = *req.Params.Historical
	}
	if req.Params.IncludeSpec != nil {
		q.IncludeSpec = *req.Params.IncludeSpec
	}
	j, err := s.h.deps.Compute.Get(ctx, p, req.ResourceId, req.JobId, q)
	if err != nil {
		return nil, err
	}
	return api.GetJob200JSONResponse(s.job(s.h.apiBase(ctx), req.ResourceId, j)), nil
}

func (s *server) GetJobs(ctx context.Context, req api.GetJobsRequestObject) (api.GetJobsResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.requireResource(req.ResourceId, KindCompute); err != nil {
		return nil, err
	}
	var q JobQuery
	if req.Params.Historical != nil {
		q.Historical = *req.Params.Historical
	}
	if req.Params.IncludeSpec != nil {
		q.IncludeSpec = *req.Params.IncludeSpec
	}
	var filters map[string]any
	if req.Body != nil {
		filters = map[string]any(*req.Body)
	}
	jobs, err := s.h.deps.Compute.List(ctx, p, req.ResourceId, q, pageOf(req.Params.Offset, req.Params.Limit), filters)
	if err != nil {
		return nil, err
	}
	base := s.h.apiBase(ctx)
	out := make([]api.Job, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, s.job(base, req.ResourceId, j))
	}
	return api.GetJobs200JSONResponse(out), nil
}

func (s *server) CancelJob(ctx context.Context, req api.CancelJobRequestObject) (api.CancelJobResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.requireResource(req.ResourceId, KindCompute); err != nil {
		return nil, err
	}
	if err := s.h.deps.Compute.Cancel(ctx, p, req.ResourceId, req.JobId); err != nil {
		return nil, err
	}
	return api.CancelJob204Response{}, nil
}

// ---- filesystem and tasks ----

func (s *server) GetFilesystemResources(ctx context.Context, _ api.GetFilesystemResourcesRequestObject) (api.GetFilesystemResourcesResponseObject, error) {
	return api.GetFilesystemResources200JSONResponse(s.resourcesOfKind(ctx, KindFilesystem)), nil
}

// submitTask starts a filesystem operation and builds its response.
func (s *server) submitTask(ctx context.Context, resourceID string, op FilesystemOp, request any) (api.TaskSubmitResponse, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return api.TaskSubmitResponse{}, err
	}
	if err := s.requireResource(resourceID, KindFilesystem); err != nil {
		return api.TaskSubmitResponse{}, err
	}
	id, err := s.h.deps.Tasks.Submit(ctx, p, resourceID, op, request)
	if err != nil {
		return api.TaskSubmitResponse{}, err
	}
	uri := s.h.apiBase(ctx) + "/task/" + url.PathEscape(id)
	l := &links{m: api.HalLinks{}}
	l.one("monitor", uri, ProfileTask, halMediaType, false)
	return api.TaskSubmitResponse{TaskId: id, TaskUri: &uri, UnderscoreLinks: &l.m}, nil
}

// fsBody dereferences a filesystem request body.
func fsBody[T any](b *T) (T, error) {
	if b == nil {
		var zero T
		return zero, BadRequest("A JSON request body is required.")
	}
	return *b, nil
}

func fsRun[T, R any](s *server, ctx context.Context, resourceID string, op FilesystemOp, body *T, wrap func(api.TaskSubmitResponse) R) (R, error) {
	var zero R
	b, err := fsBody(body)
	if err != nil {
		return zero, err
	}
	resp, err := s.submitTask(ctx, resourceID, op, b)
	if err != nil {
		return zero, err
	}
	return wrap(resp), nil
}

func (s *server) Chmod(ctx context.Context, req api.ChmodRequestObject) (api.ChmodResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpChmod, req.Body, func(r api.TaskSubmitResponse) api.ChmodResponseObject { return api.Chmod200JSONResponse(r) })
}

func (s *server) Chown(ctx context.Context, req api.ChownRequestObject) (api.ChownResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpChown, req.Body, func(r api.TaskSubmitResponse) api.ChownResponseObject { return api.Chown200JSONResponse(r) })
}

func (s *server) File(ctx context.Context, req api.FileRequestObject) (api.FileResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpFile, req.Body, func(r api.TaskSubmitResponse) api.FileResponseObject { return api.File200JSONResponse(r) })
}

func (s *server) Stat(ctx context.Context, req api.StatRequestObject) (api.StatResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpStat, req.Body, func(r api.TaskSubmitResponse) api.StatResponseObject { return api.Stat200JSONResponse(r) })
}

func (s *server) Mkdir(ctx context.Context, req api.MkdirRequestObject) (api.MkdirResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpMkdir, req.Body, func(r api.TaskSubmitResponse) api.MkdirResponseObject { return api.Mkdir201JSONResponse(r) })
}

func (s *server) Symlink(ctx context.Context, req api.SymlinkRequestObject) (api.SymlinkResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpSymlink, req.Body, func(r api.TaskSubmitResponse) api.SymlinkResponseObject { return api.Symlink201JSONResponse(r) })
}

func (s *server) Ls(ctx context.Context, req api.LsRequestObject) (api.LsResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpLs, req.Body, func(r api.TaskSubmitResponse) api.LsResponseObject { return api.Ls200JSONResponse(r) })
}

func (s *server) Head(ctx context.Context, req api.HeadRequestObject) (api.HeadResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpHead, req.Body, func(r api.TaskSubmitResponse) api.HeadResponseObject { return api.Head200JSONResponse(r) })
}

func (s *server) View(ctx context.Context, req api.ViewRequestObject) (api.ViewResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpView, req.Body, func(r api.TaskSubmitResponse) api.ViewResponseObject { return api.View200JSONResponse(r) })
}

func (s *server) Tail(ctx context.Context, req api.TailRequestObject) (api.TailResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpTail, req.Body, func(r api.TaskSubmitResponse) api.TailResponseObject { return api.Tail200JSONResponse(r) })
}

func (s *server) Checksum(ctx context.Context, req api.ChecksumRequestObject) (api.ChecksumResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpChecksum, req.Body, func(r api.TaskSubmitResponse) api.ChecksumResponseObject { return api.Checksum200JSONResponse(r) })
}

func (s *server) Rm(ctx context.Context, req api.RmRequestObject) (api.RmResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpRm, req.Body, func(r api.TaskSubmitResponse) api.RmResponseObject { return api.Rm200JSONResponse(r) })
}

func (s *server) Compress(ctx context.Context, req api.CompressRequestObject) (api.CompressResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpCompress, req.Body, func(r api.TaskSubmitResponse) api.CompressResponseObject { return api.Compress201JSONResponse(r) })
}

func (s *server) Extract(ctx context.Context, req api.ExtractRequestObject) (api.ExtractResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpExtract, req.Body, func(r api.TaskSubmitResponse) api.ExtractResponseObject { return api.Extract201JSONResponse(r) })
}

func (s *server) Mv(ctx context.Context, req api.MvRequestObject) (api.MvResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpMv, req.Body, func(r api.TaskSubmitResponse) api.MvResponseObject { return api.Mv201JSONResponse(r) })
}

func (s *server) Cp(ctx context.Context, req api.CpRequestObject) (api.CpResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpCp, req.Body, func(r api.TaskSubmitResponse) api.CpResponseObject { return api.Cp201JSONResponse(r) })
}

func (s *server) Download(ctx context.Context, req api.DownloadRequestObject) (api.DownloadResponseObject, error) {
	return fsRun(s, ctx, req.ResourceId, OpDownload, req.Body, func(r api.TaskSubmitResponse) api.DownloadResponseObject { return api.Download200JSONResponse(r) })
}

func (s *server) Upload(ctx context.Context, req api.UploadRequestObject) (api.UploadResponseObject, error) {
	// An unknown resource is 404 before the body is read.
	if err := s.requireResource(req.ResourceId, KindFilesystem); err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, BadRequest("A multipart/form-data body with a file part is required.")
	}
	for {
		part, err := req.Body.NextPart()
		if errors.Is(err, io.EOF) {
			return nil, &Error{Status: http.StatusBadRequest, Detail: "The multipart body has no file part.",
				InvalidParams: []InvalidParam{{Name: "file", Reason: "missing"}}}
		}
		if err != nil {
			return nil, BadRequest("Unreadable multipart body: %v", err)
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}
		resp, err := s.submitTask(ctx, req.ResourceId, OpUpload, UploadRequest{
			Path:     req.Params.Path,
			Filename: part.FileName(),
			Content:  part,
		})
		_ = part.Close()
		if err != nil {
			return nil, err
		}
		return api.Upload200JSONResponse(resp), nil
	}
}

// task adds the URL-valued parts of a task representation.
func (s *server) task(base string, t api.Task) api.Task {
	l := newLinks(base+"/task/"+url.PathEscape(t.Id), ProfileTask)
	t.UnderscoreLinks = &l.m
	return t
}

func (s *server) GetTasks(ctx context.Context, _ api.GetTasksRequestObject) (api.GetTasksResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	tasks, err := s.h.deps.Tasks.List(ctx, p)
	if err != nil {
		return nil, err
	}
	base := s.h.apiBase(ctx)
	out := make([]api.Task, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, s.task(base, t))
	}
	return api.GetTasks200JSONResponse(out), nil
}

func (s *server) GetTask(ctx context.Context, req api.GetTaskRequestObject) (api.GetTaskResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	t, err := s.h.deps.Tasks.Get(ctx, p, req.TaskId)
	if err != nil {
		return nil, err
	}
	return api.GetTask200JSONResponse(s.task(s.h.apiBase(ctx), t)), nil
}

func (s *server) DeleteTask(ctx context.Context, req api.DeleteTaskRequestObject) (api.DeleteTaskResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	msg, err := s.h.deps.Tasks.Delete(ctx, p, req.TaskId)
	if err != nil {
		return nil, err
	}
	return api.DeleteTask200JSONResponse(msg), nil
}

// ---- account ----

func (s *server) capability(base string, c api.Capability) api.Capability {
	self := base + "/account/capabilities/" + url.PathEscape(c.Id)
	c.SelfUri = &self
	if c.Units == nil {
		c.Units = []string{}
	}
	// HAL links as on the other catalog objects; amsc-iri-v2's Capability
	// model requires _links.
	c.AdditionalProperties = withLinks(c.AdditionalProperties, newLinks(self, ProfileCapability))
	return c
}

func (s *server) GetCapabilities(ctx context.Context, req api.GetCapabilitiesRequestObject) (api.GetCapabilitiesResponseObject, error) {
	caps, err := s.h.deps.Account.Capabilities(ctx)
	if err != nil {
		return nil, err
	}
	base := s.h.apiBase(ctx)
	var out []api.Capability
	for _, c := range caps {
		if req.Params.Name != nil && deref(c.Name) != *req.Params.Name {
			continue
		}
		if req.Params.ModifiedSince != nil && c.LastModified != nil && c.LastModified.Before(*req.Params.ModifiedSince) {
			continue
		}
		out = append(out, s.capability(base, c))
	}
	return api.GetCapabilities200JSONResponse(paginate(out, pageOf(req.Params.Offset, req.Params.Limit))), nil
}

func (s *server) GetCapability(ctx context.Context, req api.GetCapabilityRequestObject) (api.GetCapabilityResponseObject, error) {
	caps, err := s.h.deps.Account.Capabilities(ctx)
	if err != nil {
		return nil, err
	}
	for _, c := range caps {
		if c.Id != req.CapabilityId {
			continue
		}
		if c.LastModified != nil && notModified(*c.LastModified, req.Params.ModifiedSince) {
			return api.GetCapability304Response{}, nil
		}
		return api.GetCapability200JSONResponse(s.capability(s.h.apiBase(ctx), c)), nil
	}
	return nil, NotFound("No capability %q.", req.CapabilityId)
}

func (s *server) project(base string, pr api.Project) api.Project {
	self := base + "/account/projects/" + url.PathEscape(pr.Id)
	pr.SelfUri = &self
	if pr.UserIds == nil {
		pr.UserIds = []string{}
	}
	return pr
}

func (s *server) GetProjects(ctx context.Context, _ api.GetProjectsRequestObject) (api.GetProjectsResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	projects, err := s.h.deps.Account.Projects(ctx, p)
	if err != nil {
		return nil, err
	}
	base := s.h.apiBase(ctx)
	out := make([]api.Project, 0, len(projects))
	for _, pr := range projects {
		out = append(out, s.project(base, pr))
	}
	return api.GetProjects200JSONResponse(out), nil
}

func (s *server) GetProject(ctx context.Context, req api.GetProjectRequestObject) (api.GetProjectResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	projects, err := s.h.deps.Account.Projects(ctx, p)
	if err != nil {
		return nil, err
	}
	for _, pr := range projects {
		if pr.Id == req.ProjectId {
			return api.GetProject200JSONResponse(s.project(s.h.apiBase(ctx), pr)), nil
		}
	}
	return nil, NotFound("No project %q.", req.ProjectId)
}

func (s *server) projectAllocation(base, projectID string, pa ProjectAllocation) api.ProjectAllocation {
	out := pa.Allocation
	projectURI := base + "/account/projects/" + url.PathEscape(projectID)
	out.ProjectUri = &projectURI
	if pa.CapabilityID != "" {
		u := base + "/account/capabilities/" + url.PathEscape(pa.CapabilityID)
		out.CapabilityUri = &u
	}
	if out.Entries == nil {
		out.Entries = []api.AllocationEntry{}
	}
	return out
}

func (s *server) GetProjectAllocationsByProject(ctx context.Context, req api.GetProjectAllocationsByProjectRequestObject) (api.GetProjectAllocationsByProjectResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	list, err := s.h.deps.Account.ProjectAllocations(ctx, p, req.ProjectId)
	if err != nil {
		return nil, err
	}
	base := s.h.apiBase(ctx)
	out := make([]api.ProjectAllocation, 0, len(list))
	for _, pa := range list {
		out = append(out, s.projectAllocation(base, req.ProjectId, pa))
	}
	return api.GetProjectAllocationsByProject200JSONResponse(out), nil
}

func (s *server) GetProjectAllocationByProject(ctx context.Context, req api.GetProjectAllocationByProjectRequestObject) (api.GetProjectAllocationByProjectResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	list, err := s.h.deps.Account.ProjectAllocations(ctx, p, req.ProjectId)
	if err != nil {
		return nil, err
	}
	for _, pa := range list {
		if pa.Allocation.Id == req.ProjectAllocationId {
			return api.GetProjectAllocationByProject200JSONResponse(s.projectAllocation(s.h.apiBase(ctx), req.ProjectId, pa)), nil
		}
	}
	return nil, NotFound("No project allocation %q.", req.ProjectAllocationId)
}

func (s *server) userAllocation(base, projectID, paID string, ua api.UserAllocation) api.UserAllocation {
	u := base + "/account/projects/" + url.PathEscape(projectID) + "/project_allocations/" + url.PathEscape(paID)
	ua.ProjectAllocationUri = &u
	if ua.Entries == nil {
		ua.Entries = []api.AllocationEntry{}
	}
	return ua
}

func (s *server) GetUserAllocationsByProjectAllocation(ctx context.Context, req api.GetUserAllocationsByProjectAllocationRequestObject) (api.GetUserAllocationsByProjectAllocationResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	list, err := s.h.deps.Account.UserAllocations(ctx, p, req.ProjectId, req.ProjectAllocationId)
	if err != nil {
		return nil, err
	}
	base := s.h.apiBase(ctx)
	out := make([]api.UserAllocation, 0, len(list))
	for _, ua := range list {
		out = append(out, s.userAllocation(base, req.ProjectId, req.ProjectAllocationId, ua))
	}
	return api.GetUserAllocationsByProjectAllocation200JSONResponse(out), nil
}

func (s *server) GetUserAllocationByProjectAllocation(ctx context.Context, req api.GetUserAllocationByProjectAllocationRequestObject) (api.GetUserAllocationByProjectAllocationResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	list, err := s.h.deps.Account.UserAllocations(ctx, p, req.ProjectId, req.ProjectAllocationId)
	if err != nil {
		return nil, err
	}
	for _, ua := range list {
		if ua.Id == req.UserAllocationId {
			return api.GetUserAllocationByProjectAllocation200JSONResponse(s.userAllocation(s.h.apiBase(ctx), req.ProjectId, req.ProjectAllocationId, ua)), nil
		}
	}
	return nil, NotFound("No user allocation %q.", req.UserAllocationId)
}

func (s *server) Whoami(ctx context.Context, _ api.WhoamiRequestObject) (api.WhoamiResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	attrs := map[string]any{}
	for k, v := range map[string]string{"provider": p.Provider, "issuer": p.Issuer, "subject": p.Subject, "project": p.Project} {
		if v != "" {
			attrs[k] = v
		}
	}
	w := api.WhoAmI{Username: p.LocalUser}
	if len(attrs) > 0 {
		w.Attributes = &attrs
	}
	return api.Whoami200JSONResponse(w), nil
}

// ---- storage ----

func (s *server) GetStorageLocations(ctx context.Context, req api.GetStorageLocationsRequestObject) (api.GetStorageLocationsResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.requireResource(req.ResourceId, KindFilesystem); err != nil {
		return nil, err
	}
	list, err := s.h.deps.Storage.Locations(ctx, p, req.ResourceId, req.Params)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []api.StorageInstance{}
	}
	return api.GetStorageLocations200JSONResponse(list), nil
}

func (s *server) GetStorageAccessEndpoints(ctx context.Context, req api.GetStorageAccessEndpointsRequestObject) (api.GetStorageAccessEndpointsResponseObject, error) {
	p, err := callerFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.requireResource(req.ResourceId, KindFilesystem); err != nil {
		return nil, err
	}
	list, err := s.h.deps.Storage.AccessEndpoints(ctx, p, req.ResourceId, req.Params)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []api.AccessEndpoint{}
	}
	return api.GetStorageAccessEndpoints200JSONResponse(list), nil
}
