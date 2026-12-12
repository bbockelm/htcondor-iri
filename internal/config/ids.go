package config

import (
	"strings"

	"github.com/google/uuid"
)

// Namespace is the UUIDv5 namespace of every id htcondor-iri derives.
// Changing it changes every published id.
var Namespace = uuid.MustParse("f7889fd7-4fdc-4fd0-8131-5989ce058e62")

// Resource kinds, part of each resource id's name.
const (
	KindCompute    = "compute"
	KindFilesystem = "filesystem"
	KindService    = "service"
)

// PelicanResourceName is the configured name of the Pelican service:dtn
// resource.
const PelicanResourceName = "pelican"

// ResourceID is the id of the resource of the given kind and configured
// name at the facility with the given short name: a UUIDv5 in Namespace
// of "<short name>/<kind>/<name>", lower-cased, so it survives restarts and
// reinstalls and does not depend on how a knob name is capitalized.
func ResourceID(facilityShortName, kind, name string) string {
	return derive(facilityShortName, kind, name)
}

// SiteID is the id of the named site, derived like ResourceID.
func SiteID(facilityShortName, siteName string) string {
	return derive(facilityShortName, "site", siteName)
}

// FacilityID is the id of the facility itself, derived like ResourceID.
func FacilityID(facilityShortName string) string {
	return derive(facilityShortName, "facility", "")
}

func derive(parts ...string) string {
	return uuid.NewSHA1(Namespace, []byte(strings.ToLower(strings.Join(parts, "/")))).String()
}
