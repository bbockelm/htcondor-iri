// Package privdrop gives up root for good: a co-located server started by
// condor_master as root reads what only root may read, then becomes its
// service account (IRI_SERVICE_USER) for the rest of its life.
//
// This is not golang-htcondor's droppriv.Manager, which changes only the
// effective ids and keeps root as the saved id so a thread can raise
// itself again to read a credential. Here real, effective and saved ids
// all change, so nothing in the process can become root again.
package privdrop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"

	"github.com/htcondor/golang-htcondor/droppriv"
)

// Identity is the account the process becomes.
type Identity struct {
	Name string
	UID  int
	GID  int
}

// Applies reports whether the process can and should give up root:
// enabled, on Linux, and running as root.
func Applies(enabled bool) bool {
	return enabled && runtime.GOOS == "linux" && os.Geteuid() == 0
}

// Lookup resolves the local account name.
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

// To makes every thread of the process id, with id's primary group as its
// only supplementary group, and checks that root cannot be regained.
func To(id Identity) error {
	if id.UID == 0 || id.GID == 0 {
		return fmt.Errorf("refusing to drop to uid %d gid %d", id.UID, id.GID)
	}
	if err := setIDs(id); err != nil {
		return fmt.Errorf("becoming %s (%d:%d): %w", id.Name, id.UID, id.GID, err)
	}
	if os.Getuid() != id.UID || os.Geteuid() != id.UID || os.Getgid() != id.GID || os.Getegid() != id.GID {
		return fmt.Errorf("after the drop the process is uid %d/%d gid %d/%d, not %d:%d",
			os.Getuid(), os.Geteuid(), os.Getgid(), os.Getegid(), id.UID, id.GID)
	}
	if regained() {
		return errors.New("the process could become root again after the drop")
	}
	return nil
}
