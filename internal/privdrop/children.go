package privdrop

import (
	"fmt"
	"os/exec"
	"sync/atomic"

	"github.com/htcondor/golang-htcondor/droppriv"
)

// children starts helper programs as the service account; nil until
// SetChildAccount, and always nil when the server does not switch.
var children atomic.Pointer[droppriv.Manager]

// SetChildAccount makes Start run children as id: real, effective and
// saved uid and gid id's, no supplementary groups, no capabilities. The
// server calls it once it knows it switches to id.
func SetChildAccount(id Identity) error {
	if id.UID <= 0 || id.GID <= 0 {
		return fmt.Errorf("account %q is uid %d gid %d: refusing to start children as root", id.Name, id.UID, id.GID)
	}
	m, err := droppriv.NewManager(droppriv.Config{CondorIDs: &droppriv.Identity{
		UID:  uint32(id.UID), //nolint:gosec // G115: checked positive above; uids are 32-bit
		GID:  uint32(id.GID), //nolint:gosec // G115: checked positive above; gids are 32-bit
		Name: id.Name,
	}})
	if err != nil {
		return fmt.Errorf("starting children as %s: %w", id.Name, err)
	}
	children.Store(m)
	return nil
}

// Start starts cmd as the service account once SetChildAccount has run,
// else as the process. Every helper the server runs goes through it: a
// child started with cmd.Start in a switched server would keep root as
// its real uid.
func Start(cmd *exec.Cmd) error {
	if m := children.Load(); m != nil {
		return m.StartAsCondor(cmd)
	}
	return cmd.Start()
}

// Run is Start, then cmd.Wait.
func Run(cmd *exec.Cmd) error {
	if err := Start(cmd); err != nil {
		return err
	}
	return cmd.Wait()
}
