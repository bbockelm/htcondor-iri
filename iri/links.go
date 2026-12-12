package iri

import (
	"github.com/bbockelm/htcondor-iri/api"
)

// Representation profiles advertised on self and target links.
const (
	profileBase       = "https://iri.science/profiles/"
	ProfileFacility   = profileBase + "facility"
	ProfileSite       = profileBase + "facility/site"
	ProfileResource   = profileBase + "status/resource"
	ProfileIncident   = profileBase + "status/incident"
	ProfileEvent      = profileBase + "status/event"
	ProfileCapability = profileBase + "account/capability"
	ProfileJob        = profileBase + "compute/job"
	ProfileTask       = profileBase + "task"
)

const (
	halMediaType = "application/hal+json"
	// serviceDescType is the media type of the service-desc link.
	serviceDescType = "application/vnd.oai.openapi+json;version=3.1"
)

// links builds a HAL _links object.
type links struct {
	m api.HalLinks
}

func newLinks(self, profile string) *links {
	l := &links{m: api.HalLinks{}}
	l.one("self", self, profile, halMediaType, false)
	var curies api.HalLinkValue
	_ = curies.FromHalLinkValue1([]api.HalLink{{Href: relBase + "{rel}", Name: ptr("iri"), Templated: ptr(true)}})
	l.m["curies"] = curies
	return l
}

// one adds a single link. Empty profile and media type are left out.
func (l *links) one(rel, href, profile, mediaType string, templated bool) {
	var v api.HalLinkValue
	_ = v.FromHalLink(halLink(href, profile, mediaType, templated))
	l.m[rel] = v
}

// many adds an array of links with a common profile; nothing for none.
func (l *links) many(rel string, hrefs []string, profile string) {
	if len(hrefs) == 0 {
		return
	}
	arr := make([]api.HalLink, 0, len(hrefs))
	for _, h := range hrefs {
		arr = append(arr, halLink(h, profile, halMediaType, false))
	}
	var v api.HalLinkValue
	_ = v.FromHalLinkValue1(arr)
	l.m[rel] = v
}

// operation adds an operation-affordance link: no media type, no profile.
func (l *links) operation(relation, href string, templated bool) {
	l.one("iri:"+relation, href, "", "", templated)
}

func halLink(href, profile, mediaType string, templated bool) api.HalLink {
	link := api.HalLink{Href: href}
	if profile != "" {
		link.Profile = ptr(profile)
	}
	if mediaType != "" {
		link.Type = ptr(mediaType)
	}
	if templated {
		link.Templated = ptr(true)
	}
	return link
}

func ptr[T any](v T) *T { return &v }

// strPtr is ptr for strings, nil for "".
func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
