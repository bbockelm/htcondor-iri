package main

import (
	"errors"
	"log/slog"
	"os/user"

	htcconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/backend/tasks"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/fsop"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/iri"
)

// buildTasks returns the filesystem task backend on conn, or nil when no
// filesystem resource is configured.
func buildTasks(cfg *config.Config, conn *condor.Conn, log *slog.Logger) (iri.Tasks, error) {
	if len(cfg.Filesystems) == 0 {
		return nil, nil
	}
	fss := make([]tasks.Filesystem, 0, len(cfg.Filesystems))
	for _, f := range cfg.Filesystems {
		fss = append(fss, tasks.Filesystem{ID: f.ID, Root: f.Root})
	}
	tc := cfg.Tasks
	t, err := tasks.New(tasks.Options{
		Queue:       tasks.NewCondorQueue(conn, log),
		Filesystems: fss,
		Executable:  tc.Executable,
		Limits: fsop.Limits{
			View: tc.ViewLimit, Head: tc.HeadLimit, Tail: tc.TailLimit,
			Download: tc.DownloadLimit, Upload: tc.UploadLimit, LsEntries: tc.LsEntries,
		},
		Retention: tc.Retention,
		Linger:    tc.Linger,
		Logger:    log,
	})
	if err != nil {
		return nil, err
	}
	return t, nil
}

// condorConn connects the backends to the schedd. Co-located, the server
// acts as each user with IDTOKENs signed by the host's key. It returns nil
// (and the backends that need the schedd stay off) where no credentials
// exist yet for the topology.
func condorConn(cfg *config.Config, log *slog.Logger) (*condor.Conn, error) {
	hc, ok := cfg.Params().(*htcconfig.Config)
	if !ok {
		return nil, errors.New("the configuration was not read from HTCondor configuration files")
	}
	if cfg.Topology != config.TopologyColocated {
		log.Warn("no credentials for this topology yet; filesystem tasks are off", "topology", cfg.Topology)
		return nil, nil
	}
	self := "htcondor-iri"
	if u, err := user.Current(); err == nil && u.Username != "" {
		self = u.Username
	}
	creds, err := condor.IDTokensFromConfig(hc, self)
	if err != nil {
		return nil, err
	}
	return condor.New(condor.Options{
		Config:            hc,
		Credentials:       creds,
		ScheddName:        cfg.ScheddName,
		ScheddAddress:     cfg.ScheddAddress,
		HTCondorDBAddress: cfg.HTCondorDBAddress,
	})
}
