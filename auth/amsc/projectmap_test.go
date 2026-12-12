package amsc

import (
	"errors"
	"reflect"
	"testing"
)

func TestParseProjectMapJSON(t *testing.T) {
	m, err := ParseProjectMap([]byte(`{"project_mapping": {
		"a": {"local_user": "alice"},
		"b": {"local_user": "bob", "allowed_sub": ["s1", "s2"]},
		"c": {"local_user": "carol", "allowed_sub": []}
	}, "other_top_level": 1}`), "t")
	if err != nil {
		t.Fatal(err)
	}
	want := ProjectMap{
		"a": {LocalUser: "alice"},
		"b": {LocalUser: "bob", AllowedSub: []string{"s1", "s2"}},
		"c": {LocalUser: "carol", AllowedSub: []string{}},
	}
	if !reflect.DeepEqual(m, want) {
		t.Fatalf("got %#v, want %#v", m, want)
	}
	if m["a"].AllowedSub != nil || m["c"].AllowedSub == nil {
		t.Fatal("absent and empty allowed_sub must differ")
	}
}

func TestParseProjectMapYAML(t *testing.T) {
	m, err := ParseProjectMap([]byte("project_mapping:\n  a:\n    local_user: alice\n    allowed_sub: [s1]\n"), "t")
	if err != nil {
		t.Fatal(err)
	}
	if u, err := m.Resolve("a", "s1"); err != nil || u != "alice" {
		t.Fatalf("Resolve = %q, %v", u, err)
	}
}

func TestParseProjectMapEmpty(t *testing.T) {
	for _, in := range []string{"", "{}", `{"project_mapping": null}`, "project_mapping:\n"} {
		m, err := ParseProjectMap([]byte(in), "t")
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if _, err := m.Resolve("a", "s"); !errors.Is(err, ErrUnmappedProject) {
			t.Fatalf("%q: empty map resolved: %v", in, err)
		}
	}
}

func TestParseProjectMapRejects(t *testing.T) {
	cases := map[string]string{
		// The demo adapter's old bare-username form; the reference rejects it.
		"bare username":          "project_mapping:\n  justas-test: gtorok\n",
		"misspelled allowed_sub": `{"project_mapping": {"a": {"local_user": "alice", "allowed_subs": ["s"]}}}`,
		"empty local_user":       `{"project_mapping": {"a": {"local_user": ""}}}`,
		"no local_user":          `{"project_mapping": {"a": {"allowed_sub": ["s"]}}}`,
		"local_user not string":  `{"project_mapping": {"a": {"local_user": 7}}}`,
		"allowed_sub string":     `{"project_mapping": {"a": {"local_user": "alice", "allowed_sub": "s"}}}`,
		"allowed_sub empty item": `{"project_mapping": {"a": {"local_user": "alice", "allowed_sub": [""]}}}`,
		"allowed_sub number":     `{"project_mapping": {"a": {"local_user": "alice", "allowed_sub": [5]}}}`,
		"mapping is a list":      `{"project_mapping": ["a"]}`,
		"not a document":         `{"project_mapping": {`,
	}
	for name, in := range cases {
		if _, err := ParseProjectMap([]byte(in), "t"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestResolve(t *testing.T) {
	m := ProjectMap{
		"open":   {LocalUser: "u1"},
		"closed": {LocalUser: "u2", AllowedSub: []string{}},
		"some":   {LocalUser: "u3", AllowedSub: []string{"s1"}},
	}
	cases := []struct {
		project, sub, user string
		err                error
	}{
		{"open", "anyone", "u1", nil},
		{"closed", "s1", "", ErrSubNotAllowed},
		{"some", "s1", "u3", nil},
		{"some", "s2", "", ErrSubNotAllowed},
		{"some", "", "", ErrSubNotAllowed},
		{"missing", "s1", "", ErrUnmappedProject},
	}
	for _, c := range cases {
		u, err := m.Resolve(c.project, c.sub)
		if u != c.user || !errors.Is(err, c.err) || (c.err == nil) != (err == nil) {
			t.Errorf("Resolve(%q, %q) = %q, %v; want %q, %v", c.project, c.sub, u, err, c.user, c.err)
		}
	}
}
