//go:build linux || darwin

package demo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// client calls the demo's API as a demo user, with tokens from the
// demo's own provider.
type client struct {
	base  string
	http  *http.Client
	token func(user string) (string, error)
}

// call sends one request to base+/api/v2+path as user ("" for none) and
// returns the status and body. body, if not nil, is sent as JSON.
func (c *client) call(ctx context.Context, user, method, path string, body any, header map[string]string) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/api/v2"+path, rd)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if user != "" {
		tok, err := c.token(user)
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return resp.StatusCode, b, err
}

// callJSON is call, decoding a 2xx answer into out.
func (c *client) callJSON(ctx context.Context, user, method, path string, body, out any) (int, error) {
	code, b, err := c.call(ctx, user, method, path, body, nil)
	if err != nil {
		return code, err
	}
	if code/100 != 2 {
		return code, fmt.Errorf("%s %s: %d %s", method, path, code, bytes.TrimSpace(b))
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return code, fmt.Errorf("%s %s: %w", method, path, err)
		}
	}
	return code, nil
}

// Info is what the demo learns from the running server.
type Info struct {
	// ComputeID is the compute resource's id.
	ComputeID string
	// Filesystems maps each filesystem resource's name to its id.
	Filesystems map[string]string
}

// waitReady polls until the server answers, the schedd is up, and
// htcondordb answers job queries as user; or ctx ends; or m exits.
func waitReady(ctx context.Context, c *client, user string, m *master) (Info, error) {
	var info Info
	var last error
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		last = readyOnce(ctx, c, user, &info)
		if last == nil {
			return info, nil
		}
		select {
		case <-ctx.Done():
			return info, fmt.Errorf("%w (last: %v)", ctx.Err(), last)
		case <-m.done:
			return info, fmt.Errorf("condor_master exited (%v) (last: %v)", m.err, last)
		case <-tick.C:
		}
	}
}

func readyOnce(ctx context.Context, c *client, user string, info *Info) error {
	if _, err := c.callJSON(ctx, "", http.MethodGet, "/facility", nil, nil); err != nil {
		return err
	}
	var compute []struct {
		ID string `json:"id"`
	}
	if _, err := c.callJSON(ctx, user, http.MethodGet, "/compute/resources", nil, &compute); err != nil {
		return err
	}
	if len(compute) != 1 {
		return fmt.Errorf("%d compute resources, want 1", len(compute))
	}
	info.ComputeID = compute[0].ID
	var fss []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if _, err := c.callJSON(ctx, user, http.MethodPost, "/filesystem/resources", nil, &fss); err != nil {
		return err
	}
	info.Filesystems = map[string]string{}
	for _, f := range fss {
		info.Filesystems[f.Name] = f.ID
	}
	var statuses []struct {
		ID     string `json:"id"`
		Status string `json:"current_status"`
	}
	if _, err := c.callJSON(ctx, "", http.MethodGet, "/status/resources", nil, &statuses); err != nil {
		return err
	}
	up := false
	for _, s := range statuses {
		if s.ID == info.ComputeID {
			up = s.Status == "up"
		}
	}
	if !up {
		return errors.New("the compute resource is not up yet (the schedd)")
	}
	// Job queries read htcondordb.
	if _, err := c.callJSON(ctx, user, http.MethodPost, "/compute/status/"+info.ComputeID, map[string]any{}, nil); err != nil {
		return err
	}
	return nil
}
