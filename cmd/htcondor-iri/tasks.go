package main

import (
	"log/slog"

	"github.com/bbockelm/htcondor-iri/backend/tasks"
	"github.com/bbockelm/htcondor-iri/fsop"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/iri"
)

// buildTasks returns the filesystem task backend on the schedd connection,
// or nil (the task group answers 501) when no filesystem resource is
// configured or there is no schedd connection.
func buildTasks(cfg *config.Config, conn *conditionalConn, log *slog.Logger) (iri.Tasks, error) {
	if len(cfg.Filesystems) == 0 {
		return nil, nil
	}
	if conn.err != nil {
		log.Warn("no schedd connection; filesystem tasks are off", "error", conn.err)
		return nil, nil
	}
	fss := make([]tasks.Filesystem, 0, len(cfg.Filesystems))
	for _, f := range cfg.Filesystems {
		fss = append(fss, tasks.Filesystem{ID: f.ID, Root: f.Root})
	}
	tc := cfg.Tasks
	t, err := tasks.New(tasks.Options{
		Queue:       tasks.NewCondorQueue(conn.c, log),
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
