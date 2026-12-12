package config

import (
	"strings"
	"testing"
)

func TestDropPrivileges(t *testing.T) {
	c, err := FromParams(minimal())
	if err != nil {
		t.Fatal(err)
	}
	if !c.DropPrivileges {
		t.Error("IRI_DROP_PRIVILEGES defaults to false")
	}
	for v, want := range map[string]bool{"false": false, "FALSE": false, "0": false, "no": false, "True": true, "1": true} {
		c, err := FromParams(with(minimal(), "IRI_DROP_PRIVILEGES", v))
		if err != nil {
			t.Fatalf("%q: %v", v, err)
		}
		if c.DropPrivileges != want {
			t.Errorf("IRI_DROP_PRIVILEGES = %q read as %v", v, c.DropPrivileges)
		}
	}
	if _, err := FromParams(with(minimal(), "IRI_DROP_PRIVILEGES", "maybe")); err == nil || !strings.Contains(err.Error(), "IRI_DROP_PRIVILEGES") {
		t.Errorf("bad value: err = %v", err)
	}
}
