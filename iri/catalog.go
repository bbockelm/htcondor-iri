package iri

import (
	"time"
)

// Catalog is the static description of the deployment: the facility, its
// sites and its resources. It comes from configuration and does not
// change while the server runs.
type Catalog struct {
	Facility  FacilityInfo
	Sites     []SiteInfo
	Resources []ResourceInfo
}

// FacilityInfo describes the facility.
type FacilityInfo struct {
	ID               string
	Name             string
	ShortName        string
	Description      string
	OrganizationName string
	// SupportURI is an absolute http(s) URL, or empty.
	SupportURI   string
	LastModified time.Time
}

// SiteInfo describes one site.
type SiteInfo struct {
	ID                    string
	Name                  string
	ShortName             string
	Description           string
	OperatingOrganization string
	LocalityName          string
	StateOrProvinceName   string
	CountryName           string
	LastModified          time.Time
}

// ResourceKind says which operation family a resource is the context of.
type ResourceKind string

// Resource kinds.
const (
	// KindCompute is a compute system that runs jobs: the compute
	// operations bind to it.
	KindCompute ResourceKind = "compute"
	// KindFilesystem is a filesystem root: the filesystem and storage
	// operations bind to it.
	KindFilesystem ResourceKind = "filesystem"
	// KindOther has no operations (for example a service:dtn resource).
	KindOther ResourceKind = "other"
)

// Registered resource type URNs used by htcondor-iri.
const (
	TypeComputeSystem     = "urn:doe-iri:resource:compute:system"
	TypeStorageFilesystem = "urn:doe-iri:resource:storage:filesystem"
	TypeServiceDTN        = "urn:doe-iri:resource:service:dtn"
)

// ResourceInfo describes one resource.
type ResourceInfo struct {
	ID          string
	Name        string
	Description string
	Group       string
	// Type is the registered resource_type URN.
	Type string
	Kind ResourceKind
	// SiteID is the id of the site the resource is located at.
	SiteID string
	// Attributes are the type-specific attributes of the resource's
	// definition profile; nil for none.
	Attributes   map[string]any
	LastModified time.Time
}

func (c *Catalog) resource(id string) (ResourceInfo, bool) {
	for _, r := range c.Resources {
		if r.ID == id {
			return r, true
		}
	}
	return ResourceInfo{}, false
}

func (c *Catalog) site(id string) (SiteInfo, bool) {
	for _, s := range c.Sites {
		if s.ID == id {
			return s, true
		}
	}
	return SiteInfo{}, false
}
