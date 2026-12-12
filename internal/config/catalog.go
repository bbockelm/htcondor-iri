package config

import (
	"time"

	"github.com/bbockelm/htcondor-iri/iri"
)

// profileSchemaVersion is the Resource Definition Profile version the
// attributes below follow.
const profileSchemaVersion = "1.0.0"

// storageTiers maps logical names to registered storage tier URNs.
var storageTiers = map[string]string{
	"home":     "urn:doe-iri:storage:tier:home",
	"project":  "urn:doe-iri:storage:tier:project",
	"scratch":  "urn:doe-iri:storage:tier:scratch",
	"campaign": "urn:doe-iri:storage:tier:campaign",
	"archive":  "urn:doe-iri:storage:tier:archive",
}

// Catalog describes the configured facility, site and resources for the
// iri handler. lastModified stamps every object: configuration only
// changes across restarts.
func (c *Config) Catalog(lastModified time.Time) iri.Catalog {
	lm := lastModified.UTC()
	cat := iri.Catalog{
		Facility: iri.FacilityInfo{
			ID:               c.Facility.ID,
			Name:             c.Facility.Name,
			ShortName:        c.Facility.ShortName,
			OrganizationName: c.Facility.Name,
			SupportURI:       c.Facility.URL,
			LastModified:     lm,
		},
		Sites: []iri.SiteInfo{{
			ID:                    c.Site.ID,
			Name:                  c.Site.Name,
			OperatingOrganization: c.Facility.Name,
			LocalityName:          c.Site.Locality,
			StateOrProvinceName:   c.Site.StateOrProvince,
			CountryName:           c.Site.Country,
			LastModified:          lm,
		}},
	}
	for _, cr := range c.Compute {
		desc := cr.Description
		if desc == "" {
			desc = "HTCondor " + string(c.Backend) + " compute resource " + cr.Name
		}
		cat.Resources = append(cat.Resources, iri.ResourceInfo{
			ID:          cr.ID,
			Name:        cr.Name,
			Description: desc,
			Group:       "compute",
			Type:        iri.TypeComputeSystem,
			Kind:        iri.KindCompute,
			SiteID:      c.Site.ID,
			Attributes: map[string]any{
				"schema_version":      profileSchemaVersion,
				"system_capabilities": []any{"urn:doe-iri:compute:system-capability:batch-scheduling"},
			},
			LastModified: lm,
		})
	}
	for _, fs := range c.Filesystems {
		desc := fs.Description
		if desc == "" {
			desc = "Filesystem " + fs.Root
		}
		attrs := map[string]any{"schema_version": profileSchemaVersion}
		if tier, ok := storageTiers[fs.LogicalName]; ok {
			attrs["tier"] = tier
		}
		cat.Resources = append(cat.Resources, iri.ResourceInfo{
			ID:           fs.ID,
			Name:         fs.Name,
			Description:  desc,
			Group:        "storage",
			Type:         iri.TypeStorageFilesystem,
			Kind:         iri.KindFilesystem,
			SiteID:       c.Site.ID,
			Attributes:   attrs,
			LastModified: lm,
		})
	}
	if c.PelicanFederation != "" {
		cat.Resources = append(cat.Resources, iri.ResourceInfo{
			ID:          c.PelicanResourceID(),
			Name:        PelicanResourceName,
			Description: "Pelican data federation " + c.PelicanFederation,
			Group:       "storage",
			Type:        iri.TypeServiceDTN,
			Kind:        iri.KindOther,
			SiteID:      c.Site.ID,
			Attributes: map[string]any{
				"schema_version":     profileSchemaVersion,
				"transfer_protocols": []any{"urn:doe-iri:service:transfer-protocol:https"},
				"transfer_endpoints": []any{c.PelicanFederation},
			},
			LastModified: lm,
		})
	}
	return cat
}

// PelicanResourceID is the id of the Pelican service:dtn resource.
func (c *Config) PelicanResourceID() string {
	return ResourceID(c.Facility.ShortName, KindService, PelicanResourceName)
}
