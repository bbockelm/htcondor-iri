//go:build linux || darwin

package demo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"
)

type bannerInfo struct {
	State
	Dir      string
	Temp     bool
	Password string
	Config   string
	Info     Info
	Self     string
}

func (b bannerInfo) FirstUser() string { return b.Users[0] }
func (b bannerInfo) UserList() string  { return strings.Join(b.Users, ", ") }
func (b bannerInfo) Home() string      { return filepath.Join(b.Dir, "fs", "home", b.Users[0]) }

var bannerTemplate = template.Must(template.New("banner").Parse(`
htcondor-iri demo is ready.

  Web interface   {{.URL}}/
  API             {{.URL}}/api/v2   (OpenAPI: {{.URL}}/api/v2/openapi.json)
  OIDC issuer     {{.Issuer}}
  Users           {{.UserList}} (admin: {{.Admin}}); password: {{.Password}}
  State           {{.Dir}}{{if .Temp}} (removed on exit; use -dir to keep it){{end}}
  Logs            {{.Dir}}/log  (IriLog, MasterLog, SchedLog, ...)
  HTCondor tools  export CONDOR_CONFIG={{.Config}}

Log in to the web interface as any user above with the password.

A token for command-line clients, valid 12 hours, and a header file for
curl that keeps the token out of the process list:

  export IRI_TOKEN=$({{.Self}} demo token -dir {{.Dir}} -user {{.FirstUser}})
  (umask 077; printf 'Authorization: Bearer %s\n' "$IRI_TOKEN" > ~/.iri-demo-auth)

or from the issuer's password grant:

  curl -s -d grant_type=password -d client_id={{.CLIClientID}} -d username={{.FirstUser}} \
       -d password={{.Password}} {{.Issuer}}/token

Then:

  curl -s -H @$HOME/.iri-demo-auth {{.URL}}/api/v2/account/whoami

  python3 -c '
  import os, amsc_iri_v2 as iri
  cfg = iri.Configuration(host="{{.URL}}", access_token=os.environ["IRI_TOKEN"])
  with iri.ApiClient(cfg) as api:
      compute = iri.ComputeApi(api)
      pool = compute.get_compute_resources()[0]
      job = compute.launch_job(pool.id, iri.JobSpec.from_dict({
          "executable": "/bin/hostname", "directory": "{{.Home}}",
          "stdout_path": "hostname.out", "resources": {"exclusive_node_use": False}}))
      print(job.id, compute.get_job(pool.id, job.id).status.state)
  '

Each user's home is {{.Dir}}/fs/home/<user>. Every job and task runs as
your own account; the API, the web interface and HTCondor see the demo user.

Stop with Ctrl-C.
`))

func printBanner(w io.Writer, b bannerInfo) {
	_ = bannerTemplate.Execute(w, b)
}

// Token returns an access token for user from the demo running in dir,
// through its issuer's password grant.
func Token(ctx context.Context, dir, user string) (string, error) {
	st, err := ReadState(dir)
	if err != nil {
		return "", fmt.Errorf("no demo state in %s: %w", dir, err)
	}
	if user == "" {
		user = st.Users[0]
	}
	pw, err := os.ReadFile(filepath.Join(dir, "idp", "password"))
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type": {"password"}, "client_id": {st.CLIClientID},
		"username": {user}, "password": {strings.TrimSpace(string(pw))},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, st.Issuer+"/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return "", fmt.Errorf("is the demo running? %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("%s/token: %d: %w", st.Issuer, resp.StatusCode, err)
	}
	if out.AccessToken == "" {
		if out.Error == "" {
			return "", errors.New("the issuer answered without a token")
		}
		return "", fmt.Errorf("%s: %s", out.Error, out.Description)
	}
	return out.AccessToken, nil
}
