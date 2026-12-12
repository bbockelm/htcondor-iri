package privdrop

import (
	"os"
	"runtime"
	"testing"
)

func TestAppliesOnlyToRootOnLinux(t *testing.T) {
	if Applies(false) {
		t.Fatal("applies when disabled")
	}
	want := runtime.GOOS == "linux" && os.Geteuid() == 0
	if got := Applies(true); got != want {
		t.Fatalf("Applies(true) = %v, want %v (GOOS %s, euid %d)", got, want, runtime.GOOS, os.Geteuid())
	}
}

func TestRefusesRoot(t *testing.T) {
	for _, id := range []Identity{{Name: "r", UID: 0, GID: 5}, {Name: "g", UID: 5, GID: 0}} {
		if err := To(id); err == nil {
			t.Fatalf("To(%+v) succeeded", id)
		}
	}
	if _, err := Lookup(t.Context(), ""); err == nil {
		t.Fatal("Lookup of no name succeeded")
	}
}
