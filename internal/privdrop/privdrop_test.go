package privdrop

import (
	"os"
	"runtime"
	"strings"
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

// TestReleaseBindCapabilityNoop: as root, or without the capability,
// there is nothing to give up. Giving it up is checked end to end by
// test/offhost/ap/run.sh, which starts the server as the systemd unit does.
func TestReleaseBindCapabilityNoop(t *testing.T) {
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		b, err := os.ReadFile("/proc/self/status")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "CapPrm:\t0000000000000000") {
			t.Skip("the test process holds capabilities")
		}
	}
	released, err := ReleaseBindCapability()
	if released || err != nil {
		t.Fatalf("ReleaseBindCapability() = %v, %v", released, err)
	}
}
