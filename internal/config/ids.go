package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
)

// Namespace is the UUIDv5 namespace of every id htcondor-iri derives.
// Changing it changes every id a new deployment is given.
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

// ResourceID is the id derived for the resource of the given kind and
// configured name at the facility with the given short name: a UUIDv5 in
// Namespace of "<short name>/<kind>/<name>", lower-cased. It seeds the
// resource's entry in ids.json.
func ResourceID(facilityShortName, kind, name string) string {
	return derive(facilityShortName, kind, name)
}

// SiteID is the id derived for the named site, like ResourceID.
func SiteID(facilityShortName, siteName string) string {
	return derive(facilityShortName, "site", siteName)
}

// FacilityID is the id derived for the facility itself, like ResourceID.
func FacilityID(facilityShortName string) string {
	return derive(facilityShortName, "facility", "")
}

func derive(parts ...string) string {
	return uuid.NewSHA1(Namespace, []byte(strings.ToLower(strings.Join(parts, "/")))).String()
}

// Keys of the facility's and the site's ids in ids.json. A resource's key
// is IDKey(kind, name).
const (
	KeyFacility = "facility"
	KeySite     = "site"
)

// IDKey is the ids.json key of the resource of the given kind and
// configured name: "<kind>/<name>", the name lower-cased, as knob names
// are compared without case.
func IDKey(kind, name string) string { return kind + "/" + strings.ToLower(name) }

// ParseIDKey reads a resource key as IDKey writes it ("compute/pool"),
// in any case. Only compute and filesystem resources have names an
// operator chooses.
func ParseIDKey(s string) (kind, name string, err error) {
	kind, name, ok := strings.Cut(strings.TrimSpace(s), "/")
	kind = strings.ToLower(kind)
	switch {
	case !ok:
		return "", "", fmt.Errorf("%q is not KIND/NAME (compute/NAME or filesystem/NAME)", s)
	case kind != KindCompute && kind != KindFilesystem:
		return "", "", fmt.Errorf("%q: the kind is compute or filesystem, not %q", s, kind)
	case !nameRE.MatchString(name):
		return "", "", fmt.Errorf("%q: a name may contain only letters, digits and _", s)
	}
	return kind, strings.ToLower(name), nil
}

// OverrideKnob is the knob that sets the id of key: IRI_FACILITY_ID,
// IRI_SITE_ID, IRI_COMPUTE_<name>_ID, IRI_FILESYSTEM_<name>_ID or
// IRI_SERVICE_PELICAN_ID.
func OverrideKnob(key string) string {
	kind, name, ok := strings.Cut(key, "/")
	if !ok {
		return "IRI_" + strings.ToUpper(key) + "_ID"
	}
	if kind == KindService {
		name = strings.ToUpper(name)
	}
	return "IRI_" + strings.ToUpper(kind) + "_" + name + "_ID"
}

// Where an id in effect comes from.
const (
	// IDOverride: an IRI_*_ID knob.
	IDOverride = "override"
	// IDFile: ids.json.
	IDFile = "file"
	// IDSeeded: derived, and saved in ids.json by this process.
	IDSeeded = "seeded"
	// IDUnsaved: not in ids.json, which a read-only resolution does not
	// change. ID is what the next process that saves will store: the
	// derived id, or "" when another key holds that already and a random
	// one will be chosen.
	IDUnsaved = "unsaved"
)

// IDEntry is one id the configuration publishes: the facility's, the
// site's, or a resource's.
type IDEntry struct {
	Key    string // the ids.json key
	ID     string
	Source string // IDOverride, IDFile, IDSeeded or IDUnsaved
	// Derived is the id derived from IRI_FACILITY_SHORT_NAME, what a new
	// entry is seeded with.
	Derived string
}

// Knob is the knob that overrides the entry's id.
func (e IDEntry) Knob() string { return OverrideKnob(e.Key) }

// IDsFileName is the file in IRI_STATE_DIR that keeps the ids.
const IDsFileName = "ids.json"

// IDsPath is the path of ids.json.
func (c *Config) IDsPath() string { return filepath.Join(c.StateDir, IDsFileName) }

// ID returns the entry of key, false when the configuration has none.
func (c *Config) ID(key string) (IDEntry, bool) {
	i := slices.IndexFunc(c.IDs, func(e IDEntry) bool { return e.Key == key })
	if i < 0 {
		return IDEntry{}, false
	}
	return c.IDs[i], true
}

// readIDs lists the configuration's ids, each its override or, until
// ResolveIDs, its derived id; it refuses an override that is not a UUID
// or that gives two entries one id.
func (r *reader) readIDs(c *Config) {
	short := c.Facility.ShortName
	c.IDs = []IDEntry{
		{Key: KeyFacility, Derived: FacilityID(short)},
		{Key: KeySite, Derived: SiteID(short, c.Site.Name)},
	}
	for _, cr := range c.Compute {
		c.IDs = append(c.IDs, IDEntry{Key: IDKey(KindCompute, cr.Name), Derived: ResourceID(short, KindCompute, cr.Name)})
	}
	for _, fs := range c.Filesystems {
		c.IDs = append(c.IDs, IDEntry{Key: IDKey(KindFilesystem, fs.Name), Derived: ResourceID(short, KindFilesystem, fs.Name)})
	}
	pelican := IDKey(KindService, PelicanResourceName)
	if c.PelicanFederation != "" {
		c.IDs = append(c.IDs, IDEntry{Key: pelican, Derived: ResourceID(short, KindService, PelicanResourceName)})
	} else if r.str(OverrideKnob(pelican), "") != "" {
		c.Warnings = append(c.Warnings, OverrideKnob(pelican)+" is set, but IRI_PELICAN_FEDERATION_URL is not: there is no Pelican resource")
	}
	owner := map[string]string{} // override id -> its knob
	for i := range c.IDs {
		e := &c.IDs[i]
		e.ID, e.Source = e.Derived, IDUnsaved
		knob := e.Knob()
		v := r.str(knob, "")
		if v == "" {
			continue
		}
		id, err := parseID(v)
		if err != nil {
			r.errf(knob, "%v", err)
			continue
		}
		if other, dup := owner[id]; dup {
			r.errf(knob, "%s is also %s: two ids cannot be the same", id, other)
			continue
		}
		owner[id] = knob
		e.ID, e.Source = id, IDOverride
	}
	c.applyIDs()
}

// parseID reads an id: a UUID in its 36-character form, in any case.
func parseID(v string) (string, error) {
	u, err := uuid.Parse(v)
	if err != nil || len(v) != 36 {
		return "", fmt.Errorf("%q is not a UUID (8-4-4-4-12 hexadecimal digits)", v)
	}
	if u == uuid.Nil || u == uuid.Max {
		return "", fmt.Errorf("%q is not a usable UUID", v)
	}
	return u.String(), nil
}

// ResolveIDs gives every entry without an override the id ids.json (in
// IRI_STATE_DIR) holds for its key. With save, a key the file does not
// hold is added to it, seeded with its derived id (a random one if
// another key holds that), creating the file and the directory if
// needed; without, the file is only read, and such a key keeps its
// derived id as IDUnsaved. Two ids in effect may not be the same.
func (c *Config) ResolveIDs(save bool) error {
	f := IDStore{Path: c.IDsPath()}
	var (
		stored map[string]string
		added  []string
		err    error
	)
	if save {
		seeds := map[string]string{}
		for _, e := range c.IDs {
			if e.Source != IDOverride {
				seeds[e.Key] = e.Derived
			}
		}
		stored, added, err = f.Ensure(seeds)
	} else {
		stored, err = f.Read()
	}
	if err != nil {
		return err
	}
	taken := map[string]string{} // id -> its key in the file
	for k, id := range stored {
		taken[id] = k
	}
	for i := range c.IDs {
		e := &c.IDs[i]
		if e.Source == IDOverride {
			continue
		}
		switch id, ok := stored[e.Key]; {
		case ok && slices.Contains(added, e.Key):
			e.ID, e.Source = id, IDSeeded
		case ok:
			e.ID, e.Source = id, IDFile
		default:
			e.ID, e.Source = e.Derived, IDUnsaved
			if k, ok := taken[e.Derived]; ok && k != e.Key {
				e.ID = ""
			}
		}
	}
	if err := c.checkIDs(); err != nil {
		return err
	}
	c.applyIDs()
	return nil
}

// checkIDs refuses two entries with one id.
func (c *Config) checkIDs() error {
	seen := map[string]IDEntry{}
	var errs []string
	for _, e := range c.IDs {
		if e.ID == "" {
			continue
		}
		if o, dup := seen[e.ID]; dup {
			errs = append(errs, fmt.Sprintf("%s (%s) and %s (%s) have the same id %s", o.Key, describeSource(o), e.Key, describeSource(e), e.ID))
			continue
		}
		seen[e.ID] = e
	}
	if len(errs) > 0 {
		return errors.New("resource ids: " + strings.Join(errs, "; "))
	}
	return nil
}

func describeSource(e IDEntry) string {
	switch e.Source {
	case IDOverride:
		return e.Knob()
	case IDUnsaved:
		return "derived"
	}
	return IDsFileName
}

// applyIDs copies the entries' ids into the facility, the site and the
// resources.
func (c *Config) applyIDs() {
	for _, e := range c.IDs {
		kind, name, _ := strings.Cut(e.Key, "/")
		switch {
		case e.Key == KeyFacility:
			c.Facility.ID = e.ID
		case e.Key == KeySite:
			c.Site.ID = e.ID
		case kind == KindCompute:
			for i := range c.Compute {
				if strings.EqualFold(c.Compute[i].Name, name) {
					c.Compute[i].ID = e.ID
				}
			}
		case kind == KindFilesystem:
			for i := range c.Filesystems {
				if strings.EqualFold(c.Filesystems[i].Name, name) {
					c.Filesystems[i].ID = e.ID
				}
			}
		case kind == KindService && name == PelicanResourceName:
			c.PelicanID = e.ID
		}
	}
}
