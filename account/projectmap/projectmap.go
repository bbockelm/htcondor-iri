// Package projectmap reads the projects each local user may charge
// (IRI_ACCOUNT_PROJECT_MAP) from a file in the format of HTCondor's
// CLASSAD_USER_MAPFILE_<name>, the file userMap() reads:
//
//	# /etc/condor/projects.map
//	* alice  Physics,Chemistry
//	* bob    Physics
//	* /^lab_.*$/  Shared
//
// The method field is *, the principal is the local user (a literal, or a
// /regular expression/), and the canonicalization is a comma-separated
// list of projects. The first matching line wins. The same file can be
// the schedd's CLASSAD_USER_MAPFILE_<name>, so that a submit transform or
// requirement holds condor_submit jobs to the projects listed here.
package projectmap

import (
	"strings"

	"github.com/htcondor/golang-htcondor/mapfile"

	"github.com/bbockelm/htcondor-iri/internal/reload"
)

// Method is the method field userMap() looks lines up under.
const Method = "*"

// Map is a loaded project map, reread when the file changes. It is safe
// for concurrent use.
type Map struct {
	f *reload.File[*mapfile.MapFile]
}

// Load reads path; an unreadable file is an error now, not at the first
// lookup.
func Load(path string) (*Map, error) {
	f, err := reload.New(path, mapfile.Load)
	if err != nil {
		return nil, err
	}
	return &Map{f: f}, nil
}

// Path is the file's path.
func (m *Map) Path() string { return m.f.Path() }

// Projects returns user's projects in the order the file lists them,
// without duplicates (compared without regard to case, as userMap()
// compares them). A user with no line has none. If the file has changed
// and can no longer be read, Projects returns the error rather than the
// old contents.
func (m *Map) Projects(user string) ([]string, error) {
	mf, err := m.f.Get()
	if err != nil {
		return nil, err
	}
	canon, ok := mf.Map(Method, user)
	if !ok {
		return nil, nil
	}
	var out []string
	for _, p := range strings.Split(canon, ",") {
		p = strings.TrimSpace(p)
		if p == "" || containsFold(out, p) {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}
