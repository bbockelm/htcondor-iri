package iri

import (
	"context"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
)

// server implements api.StrictServerInterface. The handler has already
// refused unimplemented operations, so the backend each method uses is
// non-nil.
type server struct {
	h *handler
}

var _ api.StrictServerInterface = (*server)(nil)

// defaultLimit is the specification's default page size.
const defaultLimit = 100

func pageOf(offset, limit *int) Page {
	p := Page{Limit: defaultLimit}
	if offset != nil {
		p.Offset = *offset
	}
	if limit != nil {
		p.Limit = *limit
	}
	return p
}

// paginate applies p to items, never returning nil.
func paginate[T any](items []T, p Page) []T {
	if p.Offset >= len(items) {
		return []T{}
	}
	items = items[p.Offset:]
	if p.Limit < len(items) {
		items = items[:p.Limit]
	}
	return append([]T{}, items...)
}

// notModified reports whether an object last modified at lm should be
// answered 304 for the given modified_since.
func notModified(lm time.Time, since *time.Time) bool {
	return since != nil && lm.Before(*since)
}

// modifiedSince reports whether lm passes a modified_since filter.
func modifiedSince(lm time.Time, since *time.Time) bool {
	return since == nil || !lm.Before(*since)
}

// urnMatches reports whether typ is filter or a descendant of it, matching
// whole colon-separated segments.
func urnMatches(filter, typ string) bool {
	return typ == filter || strings.HasPrefix(typ, filter+":")
}

// withLinks returns props plus _links, without changing props.
func withLinks(props map[string]any, l *links) map[string]any {
	out := maps.Clone(props)
	if out == nil {
		out = map[string]any{}
	}
	out["_links"] = l.m
	return out
}

// ---- facility ----

func (s *server) facility(base string) api.Facility {
	c := &s.h.deps.Catalog
	f := c.Facility
	siteURIs := make([]string, 0, len(c.Sites))
	for _, site := range c.Sites {
		siteURIs = append(siteURIs, base+"/facility/sites/"+site.ID)
	}
	self := base + "/facility"
	l := newLinks(self, ProfileFacility)
	l.many("iri:has-site", siteURIs, ProfileSite)
	if f.SupportURI != "" {
		l.one("help", f.SupportURI, "", "", false)
	}
	return api.Facility{
		Id:                   f.ID,
		Name:                 strPtr(f.Name),
		Description:          strPtr(f.Description),
		ShortName:            strPtr(f.ShortName),
		OrganizationName:     strPtr(f.OrganizationName),
		SupportUri:           strPtr(f.SupportURI),
		LastModified:         f.LastModified.UTC(),
		SelfUri:              &self,
		SiteUris:             &siteURIs,
		AdditionalProperties: withLinks(nil, l),
	}
}

func (s *server) GetFacility(ctx context.Context, req api.GetFacilityRequestObject) (api.GetFacilityResponseObject, error) {
	if notModified(s.h.deps.Catalog.Facility.LastModified, req.Params.ModifiedSince) {
		return api.GetFacility304Response{}, nil
	}
	return api.GetFacility200JSONResponse(s.facility(s.h.apiBase(ctx))), nil
}

func (s *server) site(base string, si SiteInfo) api.Site {
	var resURIs []string
	for _, r := range s.h.deps.Catalog.Resources {
		if r.SiteID == si.ID {
			resURIs = append(resURIs, base+"/status/resources/"+r.ID)
		}
	}
	if resURIs == nil {
		resURIs = []string{}
	}
	self := base + "/facility/sites/" + si.ID
	l := newLinks(self, ProfileSite)
	l.many("iri:has-resource", resURIs, ProfileResource)
	org := si.OperatingOrganization
	return api.Site{
		Id:                    si.ID,
		Name:                  strPtr(si.Name),
		ShortName:             strPtr(si.ShortName),
		Description:           strPtr(si.Description),
		OperatingOrganization: strPtr(org),
		LocalityName:          strPtr(si.LocalityName),
		StateOrProvinceName:   strPtr(si.StateOrProvinceName),
		CountryName:           strPtr(si.CountryName),
		LastModified:          si.LastModified.UTC(),
		SelfUri:               &self,
		ResourceUris:          &resURIs,
		AdditionalProperties:  withLinks(nil, l),
	}
}

func (s *server) GetSites(ctx context.Context, req api.GetSitesRequestObject) (api.GetSitesResponseObject, error) {
	base := s.h.apiBase(ctx)
	p := req.Params
	var out []api.Site
	for _, si := range s.h.deps.Catalog.Sites {
		if p.Name != nil && si.Name != *p.Name {
			continue
		}
		if p.ShortName != nil && si.ShortName != *p.ShortName {
			continue
		}
		if !modifiedSince(si.LastModified, p.ModifiedSince) {
			continue
		}
		out = append(out, s.site(base, si))
	}
	return api.GetSites200JSONResponse(paginate(out, pageOf(p.Offset, p.Limit))), nil
}

func (s *server) GetSite(ctx context.Context, req api.GetSiteRequestObject) (api.GetSiteResponseObject, error) {
	si, ok := s.h.deps.Catalog.site(req.SiteId)
	if !ok {
		return nil, NotFound("No site %q.", req.SiteId)
	}
	if notModified(si.LastModified, req.Params.ModifiedSince) {
		return api.GetSite304Response{}, nil
	}
	return api.GetSite200JSONResponse(s.site(s.h.apiBase(ctx), si)), nil
}

// ---- resources ----

// resourceStatuses asks Status for the current status of resources. A
// failure is logged and leaves every status unknown: the public status
// page keeps answering.
func (s *server) resourceStatuses(ctx context.Context, rs []ResourceInfo) map[string]api.Status {
	if s.h.deps.Status == nil {
		return nil
	}
	ids := make([]string, 0, len(rs))
	for _, r := range rs {
		ids = append(ids, r.ID)
	}
	st, err := s.h.deps.Status.ResourceStatus(ctx, ids)
	if err != nil {
		s.h.log.WarnContext(ctx, "resource status unavailable", "error", err)
		return map[string]api.Status{}
	}
	if st == nil {
		st = map[string]api.Status{}
	}
	return st
}

// capabilityKinds maps an allocation unit's prefix to the kind of resource
// whose time or space a capability in that unit is.
var capabilityKinds = map[string]ResourceKind{
	"urn:doe-iri:allocation:compute:": KindCompute,
	"urn:doe-iri:allocation:storage:": KindFilesystem,
}

// resourceCapabilities returns the ids of the account capabilities each
// kind of resource provides, judged by the capabilities' units. Without
// an account backend, or when it fails, no resource has a capability.
func (s *server) resourceCapabilities(ctx context.Context) map[ResourceKind][]string {
	if s.h.deps.Account == nil {
		return nil
	}
	caps, err := s.h.deps.Account.Capabilities(ctx)
	if err != nil {
		s.h.log.WarnContext(ctx, "capabilities unavailable for resource links", "error", err)
		return nil
	}
	out := map[ResourceKind][]string{}
	for _, c := range caps {
		seen := map[ResourceKind]bool{}
		for _, u := range c.Units {
			for prefix, kind := range capabilityKinds {
				if strings.HasPrefix(u, prefix) && !seen[kind] {
					seen[kind] = true
					out[kind] = append(out[kind], c.Id)
				}
			}
		}
	}
	return out
}

// resource renders r. statuses nil means no status source: current_status
// is left out. caps are the capability ids per resource kind.
func (s *server) resource(base string, r ResourceInfo, statuses map[string]api.Status, caps map[ResourceKind][]string) api.Resource {
	self := base + "/status/resources/" + r.ID
	siteURI := base + "/facility/sites/" + r.SiteID
	l := newLinks(self, ProfileResource)
	l.one("iri:located-at", siteURI, ProfileSite, halMediaType, false)

	var endpoints []api.Endpoint
	opLink := func(opID, href string, templated bool) bool {
		rel, ok := operationRelations[opID]
		if !ok || !s.h.enabled[opID] {
			return false
		}
		l.operation(rel, href, templated)
		return true
	}
	advertised := false
	switch r.Kind {
	case KindCompute:
		found := false
		found = opLink("launchJob", base+"/compute/job/"+r.ID, false) || found
		found = opLink("updateJob", base+"/compute/job/"+r.ID+"/{job_id}", true) || found
		found = opLink("getJob", base+"/compute/status/"+r.ID+"/{job_id}", true) || found
		found = opLink("getJobs", base+"/compute/status/"+r.ID, false) || found
		found = opLink("cancelJob", base+"/compute/cancel/"+r.ID+"/{job_id}", true) || found
		if found {
			endpoints = append(endpoints, api.Compute)
			advertised = true
		}
	case KindFilesystem:
		found := false
		for _, op := range FilesystemOps {
			href := base + "/filesystem/" + string(op) + "/" + r.ID
			templated := false
			if op == OpUpload {
				href += "{?path}"
				templated = true
			}
			found = opLink(string(op), href, templated) || found
		}
		if found {
			endpoints = append(endpoints, api.Filesystem)
			advertised = true
		}
		if opLink("getStorageLocations", base+"/storage/locations/"+r.ID, false) {
			advertised = true
		}
		if opLink("getStorageAccessEndpoints", base+"/storage/access-endpoints/"+r.ID, false) {
			advertised = true
		}
	}
	capURIs := []string{}
	for _, id := range caps[r.Kind] {
		capURIs = append(capURIs, base+"/account/capabilities/"+url.PathEscape(id))
	}
	l.many("iri:has-capability", capURIs, ProfileCapability)
	if advertised {
		l.one("service-desc", base+"/openapi.json", "", serviceDescType, false)
	}

	res := api.Resource{
		Id:              r.ID,
		Name:            strPtr(r.Name),
		Description:     strPtr(r.Description),
		Group:           strPtr(r.Group),
		LastModified:    r.LastModified.UTC(),
		ResourceType:    r.Type,
		SelfUri:         &self,
		SiteUri:         &siteURI,
		CapabilityUris:  &capURIs,
		UnderscoreLinks: &l.m,
	}
	if len(r.Attributes) > 0 {
		attrs := maps.Clone(r.Attributes)
		res.Attributes = &attrs
	}
	if endpoints != nil {
		res.SupportedEndpoints = &endpoints
	}
	if statuses != nil {
		st, ok := statuses[r.ID]
		if !ok {
			st = api.Unknown
		}
		res.CurrentStatus = &st
	}
	return res
}

func (s *server) GetResources(ctx context.Context, req api.GetResourcesRequestObject) (api.GetResourcesResponseObject, error) {
	base := s.h.apiBase(ctx)
	p := req.Params
	all := s.h.deps.Catalog.Resources
	statuses := s.resourceStatuses(ctx, all)
	caps := s.resourceCapabilities(ctx)
	var out []api.Resource
	for _, r := range all {
		if p.Name != nil && r.Name != *p.Name {
			continue
		}
		if p.Description != nil && !strings.Contains(r.Description, *p.Description) {
			continue
		}
		if p.Group != nil && r.Group != *p.Group {
			continue
		}
		if p.ResourceType != nil && !urnMatches(*p.ResourceType, r.Type) {
			continue
		}
		if p.Capability != nil && len(*p.Capability) > 0 && !slices.ContainsFunc(*p.Capability, func(id string) bool {
			return slices.Contains(caps[r.Kind], id)
		}) {
			continue
		}
		if !modifiedSince(r.LastModified, p.ModifiedSince) {
			continue
		}
		res := s.resource(base, r, statuses, caps)
		if p.CurrentStatus != nil && (res.CurrentStatus == nil || *res.CurrentStatus != *p.CurrentStatus) {
			continue
		}
		out = append(out, res)
	}
	return api.GetResources200JSONResponse(paginate(out, pageOf(p.Offset, p.Limit))), nil
}

func (s *server) GetResource(ctx context.Context, req api.GetResourceRequestObject) (api.GetResourceResponseObject, error) {
	r, ok := s.h.deps.Catalog.resource(req.ResourceId)
	if !ok {
		return nil, NotFound("No resource %q.", req.ResourceId)
	}
	statuses := s.resourceStatuses(ctx, []ResourceInfo{r})
	return api.GetResource200JSONResponse(s.resource(s.h.apiBase(ctx), r, statuses, s.resourceCapabilities(ctx))), nil
}

// resourcesOfKind renders the catalog's resources of one kind.
func (s *server) resourcesOfKind(ctx context.Context, kind ResourceKind) []api.Resource {
	base := s.h.apiBase(ctx)
	var rs []ResourceInfo
	for _, r := range s.h.deps.Catalog.Resources {
		if r.Kind == kind {
			rs = append(rs, r)
		}
	}
	statuses := s.resourceStatuses(ctx, rs)
	caps := s.resourceCapabilities(ctx)
	out := make([]api.Resource, 0, len(rs))
	for _, r := range rs {
		out = append(out, s.resource(base, r, statuses, caps))
	}
	return out
}

// requireResource checks that id names a resource of the given kind.
func (s *server) requireResource(id string, kind ResourceKind) error {
	r, ok := s.h.deps.Catalog.resource(id)
	if !ok || r.Kind != kind {
		return NotFound("No %s resource %q.", kind, id)
	}
	return nil
}

// ---- incidents and events ----

func (s *server) incident(base string, in Incident) api.Incident {
	out := in.Incident
	self := base + "/status/incidents/" + out.Id
	eventURIs := make([]string, 0, len(in.EventIDs))
	for _, id := range in.EventIDs {
		eventURIs = append(eventURIs, base+"/status/events/"+id)
	}
	resURIs := make([]string, 0, len(in.ResourceIDs))
	for _, id := range in.ResourceIDs {
		resURIs = append(resURIs, base+"/status/resources/"+id)
	}
	l := newLinks(self, ProfileIncident)
	l.many("iri:has-event", eventURIs, ProfileEvent)
	l.many("iri:may-impact", resURIs, ProfileResource)
	out.SelfUri = &self
	out.EventUris = &eventURIs
	out.ResourceUris = &resURIs
	out.LastModified = out.LastModified.UTC()
	out.Start = out.Start.UTC()
	out.AdditionalProperties = withLinks(out.AdditionalProperties, l)
	return out
}

func (s *server) event(base string, ev Event) api.Event {
	out := ev.Event
	self := base + "/status/events/" + out.Id
	resURI := base + "/status/resources/" + ev.ResourceID
	l := newLinks(self, ProfileEvent)
	l.one("iri:impacts", resURI, ProfileResource, halMediaType, false)
	out.SelfUri = &self
	out.ResourceUri = &resURI
	out.IncidentUri = nil
	if ev.IncidentID != "" {
		u := base + "/status/incidents/" + ev.IncidentID
		out.IncidentUri = &u
		l.one("iri:generated-by", u, ProfileIncident, halMediaType, false)
	}
	out.LastModified = out.LastModified.UTC()
	out.OccurredAt = out.OccurredAt.UTC()
	out.AdditionalProperties = withLinks(out.AdditionalProperties, l)
	return out
}

func (s *server) GetIncidents(ctx context.Context, req api.GetIncidentsRequestObject) (api.GetIncidentsResponseObject, error) {
	list, err := s.h.deps.Status.Incidents(ctx, req.Params)
	if err != nil {
		return nil, err
	}
	base := s.h.apiBase(ctx)
	out := make([]api.Incident, 0, len(list))
	for _, in := range list {
		out = append(out, s.incident(base, in))
	}
	return api.GetIncidents200JSONResponse(out), nil
}

func (s *server) GetIncident(ctx context.Context, req api.GetIncidentRequestObject) (api.GetIncidentResponseObject, error) {
	in, err := s.h.deps.Status.Incident(ctx, req.IncidentId)
	if err != nil {
		return nil, err
	}
	return api.GetIncident200JSONResponse(s.incident(s.h.apiBase(ctx), in)), nil
}

func (s *server) GetEventsByIncident(ctx context.Context, req api.GetEventsByIncidentRequestObject) (api.GetEventsByIncidentResponseObject, error) {
	list, err := s.h.deps.Status.Events(ctx, req.Params)
	if err != nil {
		return nil, err
	}
	base := s.h.apiBase(ctx)
	out := make([]api.Event, 0, len(list))
	for _, ev := range list {
		out = append(out, s.event(base, ev))
	}
	return api.GetEventsByIncident200JSONResponse(out), nil
}

func (s *server) GetEventByIncident(ctx context.Context, req api.GetEventByIncidentRequestObject) (api.GetEventByIncidentResponseObject, error) {
	ev, err := s.h.deps.Status.Event(ctx, req.EventId)
	if err != nil {
		return nil, err
	}
	return api.GetEventByIncident200JSONResponse(s.event(s.h.apiBase(ctx), ev)), nil
}
