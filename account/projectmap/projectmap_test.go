package projectmap

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestProjects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "projects.map")
	write := func(text string, mod time.Time) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	t0 := time.Unix(1_800_000_000, 0)
	write("# comment\n* alice  \"Physics, Chemistry,physics,,\"\n* bob Physics\n* /^lab_/ Shared\nFS carol Nope\n", t0)
	m, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for user, want := range map[string][]string{
		"alice":   {"Physics", "Chemistry"},
		"bob":     {"Physics"},
		"lab_one": {"Shared"},
		"carol":   nil, // only under another method
		"dave":    nil,
	} {
		got, err := m.Projects(user)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("Projects(%q) = %q, %v; want %q", user, got, err, want)
		}
	}

	// A changed file is reread; one that is gone is an error, never the
	// old contents.
	write("* alice Biology\n", t0.Add(time.Minute))
	if got, err := m.Projects("alice"); err != nil || !slices.Equal(got, []string{"Biology"}) {
		t.Errorf("after the change: %q, %v", got, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got, err := m.Projects("alice"); err == nil {
		t.Errorf("a removed map answered %q", got)
	}
	if _, err := Load(path); err == nil {
		t.Error("Load of a missing file succeeded")
	}
}
