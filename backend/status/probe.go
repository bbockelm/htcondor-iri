package status

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/condor"
)

// ProbeTimeout bounds one compute or filesystem probe.
const ProbeTimeout = 10 * time.Second

// ScheddProbe is the compute probe over conn, as the server's own account:
//
//   - down when the schedd cannot be located or does not answer a ping;
//   - with needSlots (AP mode, where the pool is behind the same
//     collector), degraded when the collector cannot be asked or lists no
//     execute slot;
//   - up otherwise.
//
// A CE's collector lists no slots of the batch system behind it, so CE
// mode passes needSlots false.
func ScheddProbe(conn *condor.Conn, needSlots bool) ComputeProbe {
	return func(ctx context.Context) Probe {
		ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
		defer cancel()
		sctx, err := conn.AsService(ctx)
		if err != nil {
			return Probe{api.Unknown, fmt.Sprintf("no service credential: %v", err)}
		}
		if err := pingSchedd(sctx, conn); err != nil {
			return Probe{api.Down, err.Error()}
		}
		if !needSlots {
			return Probe{Status: api.Up}
		}
		return probeSlots(ctx, conn)
	}
}

// probeSlots asks the collector for one execute slot, at the collector's
// authentication level: a pool's collector may answer queries without
// authenticating anybody.
func probeSlots(ctx context.Context, conn *condor.Conn) Probe {
	coll := conn.Collector()
	if coll == nil {
		return Probe{Status: api.Up}
	}
	cctx, err := conn.AsServiceToCollector(ctx)
	if err != nil {
		return Probe{api.Unknown, fmt.Sprintf("no service credential: %v", err)}
	}
	ads, _, err := coll.QueryAdsWithOptions(cctx, "StartdAd", "true", &htcondor.QueryOptions{Limit: 1, Projection: []string{"Name"}})
	switch {
	case err != nil:
		return Probe{api.Degraded, "the collector does not answer"}
	case len(ads) == 0:
		return Probe{api.Degraded, "the pool has no execute slots"}
	}
	return Probe{Status: api.Up}
}

// readPing pings at READ, the level the server's own reads use. A plain
// DC_NOP is at ALLOW, which takes SEC_DEFAULT_AUTHENTICATION_METHODS: an
// HTCondor-CE leaves that at FS, so a token there finds no method.
func readPing() *htcondor.PingOptions {
	return &htcondor.PingOptions{Command: int(htcondor.DCNopRead)}
}

// pingSchedd pings the schedd conn names. If the address conn located
// earlier no longer answers, the schedd is located again through the
// collector (it may have restarted on a new port) and pinged there.
func pingSchedd(ctx context.Context, conn *condor.Conn) error {
	sd, err := conn.Schedd(ctx)
	if err != nil {
		return errors.New("the schedd is not in the collector")
	}
	if _, err := sd.PingWithOptions(ctx, readPing()); err == nil {
		return nil
	}
	coll := conn.Collector()
	if coll == nil {
		return errors.New("the schedd does not answer")
	}
	cctx, err := conn.AsServiceToCollector(ctx)
	if err != nil {
		return errors.New("the schedd does not answer")
	}
	loc, lerr := coll.LocateDaemon(cctx, htcondor.DaemonSchedd, sd.Name())
	if lerr != nil {
		return errors.New("the schedd does not answer and is no longer in the collector")
	}
	if loc.Address == sd.Address() {
		return errors.New("the schedd does not answer")
	}
	if _, err := htcondor.NewSchedd(loc.Name, loc.Address).PingWithOptions(ctx, readPing()); err != nil {
		return errors.New("the schedd does not answer")
	}
	return nil
}

// RootProbe is the co-located filesystem probe: a root is up when it is a
// directory, down when it is missing, not a directory, or its stat does not
// return within ProbeTimeout (a hung network mount), and unknown when the
// server may not look (a permission error).
//
// A stat that hangs keeps its goroutine until the kernel returns; while it
// is outstanding, later probes of the same root report down without
// starting another.
func RootProbe() FilesystemProbe {
	var mu sync.Mutex
	pending := map[string]bool{}
	return func(ctx context.Context, root string) Probe {
		mu.Lock()
		if pending[root] {
			mu.Unlock()
			return Probe{api.Down, "the filesystem root does not respond"}
		}
		pending[root] = true
		mu.Unlock()
		done := make(chan Probe, 1)
		go func() {
			done <- statRoot(root)
			mu.Lock()
			delete(pending, root)
			mu.Unlock()
		}()
		t := time.NewTimer(ProbeTimeout)
		defer t.Stop()
		select {
		case p := <-done:
			return p
		case <-t.C:
		case <-ctx.Done():
		}
		return Probe{api.Down, "the filesystem root does not respond"}
	}
}

func statRoot(root string) Probe {
	fi, err := os.Stat(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Probe{api.Down, "the filesystem root is missing"}
	case errors.Is(err, fs.ErrPermission):
		return Probe{api.Unknown, "the filesystem root cannot be examined"}
	case err != nil:
		return Probe{api.Down, "the filesystem root cannot be examined"}
	case !fi.IsDir():
		return Probe{api.Down, "the filesystem root is not a directory"}
	}
	return Probe{Status: api.Up}
}
