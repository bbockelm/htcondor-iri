package amsc

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// ProjectEntry is one project's mapping. A nil AllowedSub admits any sub
// carrying the project; a non-nil empty AllowedSub admits nobody.
type ProjectEntry struct {
	LocalUser  string
	AllowedSub []string
}

// ProjectMap maps amsc_project_context values to local users.
type ProjectMap map[string]ProjectEntry

// Errors from Resolve.
var (
	ErrUnmappedProject = errors.New("no local mapping for the AmSC project")
	ErrSubNotAllowed   = errors.New("AmSC subject is not allowed for the project")
)

// Resolve maps a project and sub to a local user.
func (m ProjectMap) Resolve(project, sub string) (string, error) {
	e, ok := m[project]
	if !ok {
		return "", fmt.Errorf("%w %q", ErrUnmappedProject, project)
	}
	if e.AllowedSub != nil && !slices.Contains(e.AllowedSub, sub) {
		return "", fmt.Errorf("%w %q", ErrSubNotAllowed, project)
	}
	return e.LocalUser, nil
}

// LoadProjectMap reads a project mapping file in the format the IRI
// reference implementation reads (AMSC_PROJECT_MAPPING_FILE):
//
//	{"project_mapping": {
//	    "<amsc_project_context>": {"local_user": "<user>", "allowed_sub": ["<sub>", ...]},
//	    ...}}
//
// The file may also be written as YAML with the same structure. Each entry
// must be an object with a non-empty local_user; allowed_sub is optional
// and, when present, must be a list of non-empty strings. Unknown keys in
// an entry are an error, so a misspelled allowed_sub cannot silently open
// a project to every sub. A bare username in place of an entry is
// rejected, as the reference implementation rejects it. A missing or null
// project_mapping is an empty map, which admits nobody.
func LoadProjectMap(path string) (ProjectMap, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseProjectMap(b, path)
}

// ParseProjectMap parses the contents of a project mapping file; name is
// used in error messages.
func ParseProjectMap(b []byte, name string) (ProjectMap, error) {
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	out := ProjectMap{}
	raw, ok := doc["project_mapping"]
	if !ok || raw == nil {
		return out, nil
	}
	mapping, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: project_mapping must be a mapping", name)
	}
	for project, v := range mapping {
		e, err := parseEntry(project, v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out[project] = e
	}
	return out, nil
}

func parseEntry(project string, v any) (ProjectEntry, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return ProjectEntry{}, fmt.Errorf("project %q: entry must be an object with local_user", project)
	}
	var unknown []string
	for k := range m {
		if k != "local_user" && k != "allowed_sub" {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return ProjectEntry{}, fmt.Errorf("project %q: unknown key(s): %s", project, strings.Join(unknown, ", "))
	}
	user, ok := m["local_user"].(string)
	if !ok || user == "" {
		return ProjectEntry{}, fmt.Errorf("project %q: local_user must be a non-empty string", project)
	}
	e := ProjectEntry{LocalUser: user}
	rawSubs, present := m["allowed_sub"]
	if !present {
		return e, nil
	}
	list, ok := rawSubs.([]any)
	if !ok {
		return ProjectEntry{}, fmt.Errorf("project %q: allowed_sub must be a list of non-empty strings", project)
	}
	e.AllowedSub = make([]string, 0, len(list))
	for _, s := range list {
		str, ok := s.(string)
		if !ok || str == "" {
			return ProjectEntry{}, fmt.Errorf("project %q: allowed_sub must be a list of non-empty strings", project)
		}
		e.AllowedSub = append(e.AllowedSub, str)
	}
	return e, nil
}
