package directory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/bbockelm/htcondor-iri/internal/reload"
)

// SCIMUser is a SCIM User as the directory reads it.
type SCIMUser struct {
	ID       string
	UserName string
	Active   bool
	// DisableReason is the AP extension's disableReason.
	DisableReason string
	// APs are the AP extension's per-AP entries (multi-AP only), by
	// schedd name.
	APs map[string]APState
}

// APState is one AP's entry in a multi-AP User.
type APState struct {
	Enabled       bool
	DisableReason string
}

// SCIMClient reads the AP's SCIM directory.
type SCIMClient interface {
	// UserByName returns the User whose userName is name, nil when there
	// is none.
	UserByName(ctx context.Context, name string) (*SCIMUser, error)
	// InactiveUsers returns every User with active false.
	InactiveUsers(ctx context.Context) ([]SCIMUser, error)
	// AnyUser returns one User, nil when there is none: whether it has
	// per-AP entries says whether the directory spans several APs.
	AnyUser(ctx context.Context) (*SCIMUser, error)
}

// ErrPerAccount: the directory cannot list every account disabled on this
// AP at once; accounts are looked up one at a time.
var ErrPerAccount = errors.New("the directory is read one account at a time")

// SCIM is the scim directory: the AP's SCIM Users. With a single AP one
// query for inactive Users lists every disabled account. In multi-AP mode
// (Users carry per-AP entries) active means enabled on any AP, so that
// query misses an account disabled here and enabled elsewhere: accounts
// are looked up one at a time and this AP's entry (ScheddName) decides.
//
// SCIM does not serve a User deleted through SCIM: its record stays on
// the schedd, disabled. An account SCIM does not have (or, in multi-AP
// mode, has no entry for this AP) is answered by Schedd, and the bulk
// list adds Schedd's disabled records.
type SCIM struct {
	Client SCIMClient
	// ScheddName is this AP's schedd (IRI_SCHEDD_NAME), the key of its
	// entry in a multi-AP User.
	ScheddName string
	// Schedd reads this AP's schedd user records, for the accounts SCIM
	// does not have. Nil: such an account is absent.
	Schedd  Backend
	multiAP atomic.Bool
}

// ErrAbsentUnchecked: the SCIM directory answered, but the schedd's
// records, which answer for accounts SCIM does not have, could not be
// read. The checker then answers accounts SCIM has from SCIM, one at a
// time, and the others fail closed.
var ErrAbsentUnchecked = errors.New("the accounts the SCIM directory does not have cannot be checked against the schedd")

// Name implements Backend.
func (s *SCIM) Name() string { return "scim" }

// Bulk implements Backend: true until a User shows per-AP entries.
func (s *SCIM) Bulk() bool { return !s.multiAP.Load() }

// Disabled implements Backend. In multi-AP mode it answers ErrPerAccount.
func (s *SCIM) Disabled(ctx context.Context) (map[string]string, error) {
	if !s.multiAP.Load() {
		u, err := s.Client.AnyUser(ctx)
		if err != nil {
			return nil, err
		}
		if u != nil && len(u.APs) > 0 {
			s.multiAP.Store(true)
		}
	}
	if s.multiAP.Load() {
		return nil, ErrPerAccount
	}
	users, err := s.Client.InactiveUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, u := range users {
		if len(u.APs) > 0 {
			s.multiAP.Store(true)
			return nil, ErrPerAccount
		}
		if r := s.record(u); r.Disabled {
			out[u.UserName] = r.Reason
		}
	}
	if s.Schedd == nil {
		return out, nil
	}
	// The schedd's disabled records that SCIM does not list are those of
	// Users deleted through SCIM.
	dis, err := s.Schedd.Disabled(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAbsentUnchecked, err)
	}
	for u, reason := range dis {
		if _, ok := out[u]; !ok {
			out[u] = reason
		}
	}
	return out, nil
}

// Lookup implements Backend.
func (s *SCIM) Lookup(ctx context.Context, user string) (Record, error) {
	u, err := s.Client.UserByName(ctx, user)
	if err != nil {
		return Record{}, err
	}
	if u != nil && u.UserName == user {
		if len(u.APs) > 0 {
			s.multiAP.Store(true)
		}
		if r := s.record(*u); r.Present {
			return r, nil
		}
	}
	if s.Schedd == nil {
		return Record{}, nil
	}
	r, err := s.Schedd.Lookup(ctx, user)
	if err != nil {
		return Record{}, fmt.Errorf("%w: %s: %w", ErrAbsentUnchecked, user, err)
	}
	return r, nil
}

// record is u's standing on this AP.
func (s *SCIM) record(u SCIMUser) Record {
	if len(u.APs) > 0 {
		ap, ok := u.APs[s.ScheddName]
		if !ok {
			// No record on this AP.
			return Record{}
		}
		return Record{Present: true, Disabled: !ap.Enabled, Reason: ap.DisableReason}
	}
	return Record{Present: true, Disabled: !u.Active, Reason: u.DisableReason}
}

// Fallback reads Primary, and Secondary when Primary fails.
type Fallback struct {
	Primary, Secondary Backend
	Logger             *slog.Logger
}

// Name implements Backend.
func (f *Fallback) Name() string { return f.Primary.Name() }

// Bulk implements Backend.
func (f *Fallback) Bulk() bool { return f.Primary.Bulk() }

// Disabled implements Backend.
func (f *Fallback) Disabled(ctx context.Context) (map[string]string, error) {
	out, err := f.Primary.Disabled(ctx)
	if err == nil || errors.Is(err, ErrPerAccount) {
		return out, err
	}
	f.warn(err)
	out, err2 := f.Secondary.Disabled(ctx)
	if err2 != nil {
		return nil, errors.Join(err, err2)
	}
	return out, nil
}

// Lookup implements Backend.
func (f *Fallback) Lookup(ctx context.Context, user string) (Record, error) {
	r, err := f.Primary.Lookup(ctx, user)
	if err == nil {
		return r, nil
	}
	f.warn(err)
	r, err2 := f.Secondary.Lookup(ctx, user)
	if err2 != nil {
		return Record{}, errors.Join(err, err2)
	}
	return r, nil
}

func (f *Fallback) warn(err error) {
	if f.Logger != nil {
		f.Logger.Warn("account directory: reading "+f.Secondary.Name()+" instead", "directory", f.Primary.Name(), "error", err)
	}
}

// APExtension is the AP's SCIM User extension (golang-htcondor's SCIM
// directory).
const APExtension = "urn:htcondor:params:scim:schemas:extension:access-point:2.0:User"

// maxSCIMBody bounds one SCIM answer.
const maxSCIMBody = 16 << 20

// HTTPClient reads a SCIM directory over HTTPS with a bearer API key.
type HTTPClient struct {
	// BaseURL is the SCIM base, e.g. https://ap.example.org/scim/v2.
	BaseURL string
	// Token is the API key (IRI_ACCOUNT_DIRECTORY_TOKEN_FILE), reread
	// when the file changes.
	Token *reload.File[string]
	HTTP  *http.Client
}

// UserByName implements SCIMClient.
func (c *HTTPClient) UserByName(ctx context.Context, name string) (*SCIMUser, error) {
	users, err := c.list(ctx, fmt.Sprintf("userName eq %q", name))
	if err != nil {
		return nil, err
	}
	for i := range users {
		if users[i].UserName == name {
			return &users[i], nil
		}
	}
	return nil, nil
}

// AnyUser implements SCIMClient.
func (c *HTTPClient) AnyUser(ctx context.Context) (*SCIMUser, error) {
	q := url.Values{"filter": {"active pr"}, "startIndex": {"1"}, "count": {"1"}}
	users, _, err := c.page(ctx, strings.TrimRight(c.BaseURL, "/")+"/Users?"+q.Encode())
	if err != nil || len(users) == 0 {
		return nil, err
	}
	return &users[0], nil
}

// InactiveUsers implements SCIMClient.
func (c *HTTPClient) InactiveUsers(ctx context.Context) ([]SCIMUser, error) {
	return c.list(ctx, "active eq false")
}

// list reads every page of /Users?filter=.
func (c *HTTPClient) list(ctx context.Context, filter string) ([]SCIMUser, error) {
	var out []SCIMUser
	start := 1
	for range 1000 {
		q := url.Values{"filter": {filter}, "startIndex": {fmt.Sprint(start)}, "count": {"1000"}}
		page, total, err := c.page(ctx, strings.TrimRight(c.BaseURL, "/")+"/Users?"+q.Encode())
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		start += len(page)
		if len(page) == 0 || start > total {
			return out, nil
		}
	}
	return out, nil
}

// scimUser is a User on the wire.
type scimUser struct {
	ID       string          `json:"id"`
	UserName string          `json:"userName"`
	Active   *bool           `json:"active"`
	Ext      json.RawMessage `json:"urn:htcondor:params:scim:schemas:extension:access-point:2.0:User"`
}

type scimExt struct {
	DisableReason string `json:"disableReason"`
	// APs: each AP's entry, {"name", "active", "disableReason"}.
	APs []struct {
		Name          string `json:"name"`
		Schedd        string `json:"schedd"`
		Active        *bool  `json:"active"`
		Enabled       *bool  `json:"enabled"`
		DisableReason string `json:"disableReason"`
	} `json:"aps"`
}

func (c *HTTPClient) page(ctx context.Context, u string) ([]SCIMUser, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/scim+json, application/json")
	if c.Token != nil {
		tok, err := c.Token.Get()
		if err != nil {
			return nil, 0, fmt.Errorf("SCIM directory token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("SCIM directory: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSCIMBody))
	if err != nil {
		return nil, 0, fmt.Errorf("SCIM directory: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("SCIM directory answered %s", resp.Status)
	}
	var lr struct {
		Schemas      []string   `json:"schemas"`
		TotalResults int        `json:"totalResults"`
		Resources    []scimUser `json:"Resources"`
	}
	if err := json.Unmarshal(body, &lr); err != nil {
		return nil, 0, fmt.Errorf("SCIM directory answered no list: %w", err)
	}
	out := make([]SCIMUser, 0, len(lr.Resources))
	for _, r := range lr.Resources {
		u := SCIMUser{ID: r.ID, UserName: r.UserName, Active: r.Active == nil || *r.Active}
		if len(r.Ext) > 0 {
			var e scimExt
			if json.Unmarshal(r.Ext, &e) == nil {
				u.DisableReason = e.DisableReason
				for _, ap := range e.APs {
					if ap.Name == "" {
						ap.Name = ap.Schedd
					}
					if ap.Name == "" {
						continue
					}
					if u.APs == nil {
						u.APs = map[string]APState{}
					}
					enabled := true
					switch {
					case ap.Active != nil:
						enabled = *ap.Active
					case ap.Enabled != nil:
						enabled = *ap.Enabled
					}
					u.APs[ap.Name] = APState{Enabled: enabled, DisableReason: ap.DisableReason}
				}
			}
		}
		out = append(out, u)
	}
	return out, lr.TotalResults, nil
}
