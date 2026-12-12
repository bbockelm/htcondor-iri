//go:build linux || darwin

package demo

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
)

// seed gives each user some activity through the API: three jobs (one
// that succeeds, one that fails, one that runs for a few minutes) and
// three filesystem tasks. The jobs carry Idempotency-Keys, so seeding
// again within a day submits nothing new.
func seed(ctx context.Context, c *client, info Info, dir string, users []string, out io.Writer) error {
	home, ok := info.Filesystems["home"]
	if !ok {
		return fmt.Errorf("no filesystem resource named home in %v", info.Filesystems)
	}
	jobs := []struct{ name, script string }{
		{"hello", "echo hello from the demo; date; uname -a"},
		{"fails", "echo about to fail >&2; exit 3"},
		{"sleeper", "echo sleeping; sleep 300; echo done"},
	}
	ntasks := 0
	for _, u := range users {
		uhome := filepath.Join(dir, "fs", "home", u)
		for _, j := range jobs {
			spec := map[string]any{
				"name":        "seed-" + j.name,
				"executable":  "/bin/sh",
				"arguments":   []string{"-c", j.script},
				"directory":   uhome,
				"stdout_path": "seed-" + j.name + ".out",
				"stderr_path": "seed-" + j.name + ".err",
				"resources":   map[string]any{"node_count": 1, "process_count": 1, "memory": 64 << 20},
				"attributes":  map[string]any{"duration": 600, "account": u + "-project"},
			}
			code, body, err := c.call(ctx, u, http.MethodPost, "/compute/job/"+info.ComputeID, spec,
				map[string]string{"Idempotency-Key": "demo-seed-" + u + "-" + j.name})
			if err != nil {
				return err
			}
			if code != http.StatusOK {
				return fmt.Errorf("%s's job %s: %d %s", u, j.name, code, body)
			}
		}
		tasks := []struct {
			op   string
			body map[string]any
		}{
			{"mkdir", map[string]any{"path": filepath.Join(uhome, "examples"), "parent": true}},
			{"ls", map[string]any{"path": uhome}},
			{"stat", map[string]any{"path": uhome}},
		}
		ntasks = len(tasks)
		for _, t := range tasks {
			if _, err := c.callJSON(ctx, u, http.MethodPost, "/filesystem/"+t.op+"/"+home, t.body, nil); err != nil {
				return fmt.Errorf("%s's %s task: %w", u, t.op, err)
			}
		}
	}
	fmt.Fprintf(out, "Seeded %d jobs and %d tasks for each of %d users.\n", len(jobs), ntasks, len(users))
	return nil
}
