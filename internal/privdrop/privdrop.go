// Package privdrop is the glue between the server and golang-htcondor's
// privilege handling. A server started as root runs as HTCondor's daemons
// do: the daemon package (droppriv) makes its effective ids those of
// IRI_SERVICE_USER (condor) and keeps root as the saved id, and droppriv
// raises one locked thread back to root only to open a root-only file
// (OpenAsRoot), never the whole process. This package resolves the
// account (Lookup), says whether the switch applies (Applies), checks it
// happened (Check), and, for a server started without root
// (htcondor-iri.service off-host), sheds the one capability its unit
// grants once its sockets are bound (ReleaseBindCapability). Helper
// programs the server runs go through Start and Run, which start them
// wholly as the service account once SetChildAccount has named it.
//
// The server's request handlers do no file work on paths a request names:
// filesystem tasks run as jobs owned by the user.
package privdrop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"

	"github.com/htcondor/golang-htcondor/droppriv"
)

// Identity is a local account.
type Identity struct {
	Name string
	UID  int
	GID  int
}

// Applies reports whether the process switches to its service account:
// enabled, on Linux, and root in any of its real, effective or saved
// user ids.
func Applies(enabled bool) bool {
	if !enabled || runtime.GOOS != "linux" {
		return false
	}
	r, e, s, err := resUID()
	return err != nil || r == 0 || e == 0 || s == 0
}

// Lookup resolves the local account name; root is refused.
func Lookup(ctx context.Context, name string) (Identity, error) {
	if name == "" {
		return Identity{}, errors.New("no account to run as")
	}
	u, err := droppriv.LookupUser(ctx, name)
	if err != nil {
		return Identity{}, fmt.Errorf("looking up %q: %w", name, err)
	}
	id := Identity{Name: name, UID: int(u.UID), GID: int(u.GID)}
	if id.UID == 0 || id.GID == 0 {
		return Identity{}, fmt.Errorf("account %q is uid %d gid %d: refusing to run as root", name, id.UID, id.GID)
	}
	return id, nil
}

// Check verifies the process runs as id with root kept only as its saved
// user id: effective uid and gid id's, saved uid root.
func Check(id Identity) error {
	_, euid, suid, err := resUID()
	if err != nil {
		return err
	}
	egid := os.Getegid()
	if euid != id.UID || egid != id.GID || suid != 0 {
		return fmt.Errorf("the process runs as euid %d egid %d with saved uid %d, not as %s (%d:%d) with root saved",
			euid, egid, suid, id.Name, id.UID, id.GID)
	}
	return nil
}
