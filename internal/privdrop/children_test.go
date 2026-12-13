package privdrop

import (
	"bytes"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestSetChildAccountRefusesRoot(t *testing.T) {
	for _, id := range []Identity{{Name: "root"}, {Name: "x", UID: 0, GID: 5}, {Name: "y", UID: 5, GID: 0}} {
		if err := SetChildAccount(id); err == nil {
			t.Errorf("SetChildAccount(%+v) succeeded", id)
		}
	}
	if children.Load() != nil {
		t.Error("a refused account was kept")
	}
}

// Without SetChildAccount, as in a server that does not switch, a child
// runs as the process.
func TestRunWithoutAccountRunsAsSelf(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "id", "-u")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := Run(cmd); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := string(bytes.TrimSpace(out.Bytes())); got != strconv.Itoa(os.Getuid()) {
		t.Errorf("child uid %s, want %d", got, os.Getuid())
	}
}

// After SetChildAccount, a child runs wholly as the account when the
// process may switch users (root, on Linux: real and effective uid and
// gid the account's, no other groups), and as the process otherwise.
func TestRunAsChildAccount(t *testing.T) {
	id := Identity{Name: "nobody", UID: 65534, GID: 65534}
	if err := SetChildAccount(id); err != nil {
		t.Fatalf("SetChildAccount: %v", err)
	}
	t.Cleanup(func() { children.Store(nil) })
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "id -ru; id -u; id -rg; id -g; id -G")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := Run(cmd); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := strings.Fields(out.String())
	want := []string{"65534", "65534", "65534", "65534", "65534"}
	if os.Geteuid() != 0 || runtime.GOOS != "linux" {
		uid, gid := strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid())
		want = []string{uid, strconv.Itoa(os.Geteuid()), gid, strconv.Itoa(os.Getegid())}
		got = got[:min(len(got), 4)]
	}
	if !slices.Equal(got, want) {
		t.Errorf("child ids (real uid, uid, real gid, gid, groups) %v, want %v", got, want)
	}
}
