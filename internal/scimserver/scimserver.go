// Package scimserver serves the SCIM identities extension: a site's
// provisioning system pushes each account's external identities (its
// CILogon and AmSC identities) as a User extension, and they become
// identity links with Via provisioned.
//
// It is a subset of SCIM 2.0 (RFC 7644): GET /scim/v2/Users/{id}, GET
// /scim/v2/Users?filter=userName eq "<name>", and PUT and PATCH of the
// extension only. A User's id and userName are the local account; core
// attributes are accepted and ignored. The extension's identities are
// the account's provisioned links: a PUT, or a PATCH replace, sets them,
// removing the provisioned links it does not list. Links users made
// themselves are listed read-only as selfLinkedIdentities and never
// removed. Clients authenticate with a bearer secret whose SHA-256 is in
// the clients file.
package scimserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/bbockelm/htcondor-iri/identity"
	"github.com/bbockelm/htcondor-iri/internal/reload"
)

// Schemas.
const (
	SchemaUser      = "urn:ietf:params:scim:schemas:core:2.0:User"
	SchemaExtension = "urn:htcondor:params:scim:schemas:extension:iri:2.0:User"
	schemaList      = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	schemaError     = "urn:ietf:params:scim:api:messages:2.0:Error"
	schemaPatch     = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
)

// Prefix is the path the SCIM routes are served under.
const Prefix = "/scim/v2"

// maxBody bounds a request body.
const maxBody = 1 << 20

// maxIdentities bounds the identities of one User.
const maxIdentities = 100

// Options configures a Server.
type Options struct {
	Linker *identity.Linker
	// Providers returns the providers that take links, by name, with
	// their issuers: a provisioned identity's issuer must be one of them.
	Providers func() map[string]string
	// ClientsFile lists the clients, one "<name> <sha256 hex of the
	// secret>" per line; reread when it changes.
	ClientsFile string
	// PublicURL is this server's URL, for meta.location.
	PublicURL string
	Logger    *slog.Logger
}

// Server answers the SCIM routes.
type Server struct {
	o       Options
	clients *reload.File[map[string]string] // sha256 hex -> client name
}

// New returns a Server; it reads the clients file now.
func New(o Options) (*Server, error) {
	if o.Linker == nil {
		return nil, errors.New("scimserver: a linker is required")
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	f, err := reload.New(o.ClientsFile, loadClients)
	if err != nil {
		return nil, fmt.Errorf("IRI_SCIM_CLIENTS_FILE: %w", err)
	}
	return &Server{o: o, clients: f}, nil
}

var hashRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// loadClients reads a clients file.
func loadClients(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 || !hashRE.MatchString(strings.ToLower(f[1])) {
			return nil, fmt.Errorf("line %d: want \"<name> <sha256 hex of the secret>\"", n)
		}
		out[strings.ToLower(f[1])] = f[0]
	}
	return out, sc.Err()
}

// Mount returns a handler that sends Prefix's paths to s and the rest to
// next.
func (s *Server) Mount(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == Prefix || strings.HasPrefix(r.URL.Path, Prefix+"/") {
			s.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// client is the authenticated client's name, "" when the request carries
// no known secret.
func (s *Server) client(r *http.Request) string {
	scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(tok) == "" {
		return ""
	}
	clients, err := s.clients.Get()
	if err != nil {
		s.o.Logger.Error("SCIM: the clients file is unusable", "error", err)
		return ""
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(tok)))
	got := hex.EncodeToString(sum[:])
	for h, name := range clients {
		if subtle.ConstantTimeCompare([]byte(h), []byte(got)) == 1 {
			return name
		}
	}
	return ""
}

// ServeHTTP answers the SCIM routes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	name := s.client(r)
	if name == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="scim"`)
		scimError(w, http.StatusUnauthorized, "", "A SCIM client secret is required.")
		return
	}
	actor := identity.Actor{User: "scim:" + name, Surface: identity.SurfaceSCIM, Peer: r.RemoteAddr}
	rest := strings.TrimPrefix(r.URL.Path, Prefix)
	switch {
	case rest == "/Users" && r.Method == http.MethodGet:
		s.list(w, r)
	case strings.HasPrefix(rest, "/Users/") && strings.Count(rest, "/") == 2:
		id := strings.TrimPrefix(rest, "/Users/")
		if !identity.ValidName(id) {
			scimError(w, http.StatusNotFound, "", "No such User.")
			return
		}
		switch r.Method {
		case http.MethodGet:
			s.get(w, r, id)
		case http.MethodPut:
			s.put(w, r, id, actor)
		case http.MethodPatch:
			s.patch(w, r, id, actor)
		default:
			w.Header().Set("Allow", "GET, PUT, PATCH")
			scimError(w, http.StatusMethodNotAllowed, "", "Only GET, PUT and PATCH are served.")
		}
	default:
		scimError(w, http.StatusNotFound, "", "Only /Users is served.")
	}
}

// Identity is an identity in the extension.
type Identity struct {
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

type extension struct {
	Identities []Identity `json:"identities"`
	// SelfLinkedIdentities are read-only: the links users made.
	SelfLinkedIdentities []Identity `json:"selfLinkedIdentities,omitempty"`
}

// user is the User resource of account.
func (s *Server) user(ctx context.Context, account string) (map[string]any, error) {
	links, err := s.o.Linker.Store().List(ctx, identity.Filter{User: account})
	if err != nil {
		return nil, err
	}
	ext := extension{Identities: []Identity{}, SelfLinkedIdentities: []Identity{}}
	for _, l := range links {
		id := Identity{Issuer: l.Issuer, Subject: l.Subject}
		if l.Via == identity.ViaProvisioned {
			ext.Identities = append(ext.Identities, id)
		} else {
			ext.SelfLinkedIdentities = append(ext.SelfLinkedIdentities, id)
		}
	}
	return map[string]any{
		"schemas":       []string{SchemaUser, SchemaExtension},
		"id":            account,
		"userName":      account,
		SchemaExtension: ext,
		"meta": map[string]any{
			"resourceType": "User",
			"location":     strings.TrimRight(s.o.PublicURL, "/") + Prefix + "/Users/" + account,
		},
	}, nil
}

func (s *Server) get(w http.ResponseWriter, r *http.Request, id string) {
	u, err := s.user(r.Context(), id)
	if err != nil {
		s.unavailable(w, err)
		return
	}
	writeSCIM(w, http.StatusOK, u)
}

// filterRE is the one filter served: userName eq "<name>".
var filterRE = regexp.MustCompile(`^\s*userName\s+eq\s+"([^"\\]*)"\s*$`)

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	m := filterRE.FindStringSubmatch(r.URL.Query().Get("filter"))
	if m == nil {
		scimError(w, http.StatusBadRequest, "invalidFilter", `Only the filter userName eq "<name>" is served.`)
		return
	}
	resources := []any{}
	if identity.ValidName(m[1]) {
		u, err := s.user(r.Context(), m[1])
		if err != nil {
			s.unavailable(w, err)
			return
		}
		resources = append(resources, u)
	}
	writeSCIM(w, http.StatusOK, map[string]any{
		"schemas": []string{schemaList}, "totalResults": len(resources), "startIndex": 1, "itemsPerPage": len(resources),
		"Resources": resources,
	})
}

// readBody reads a JSON body.
func readBody(r *http.Request, v any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return err
	}
	if len(b) > maxBody {
		return errors.New("the body is larger than 1 MiB")
	}
	return json.Unmarshal(b, v)
}

func (s *Server) put(w http.ResponseWriter, r *http.Request, id string, a identity.Actor) {
	var body map[string]json.RawMessage
	if err := readBody(r, &body); err != nil {
		scimError(w, http.StatusBadRequest, "invalidSyntax", err.Error())
		return
	}
	if raw, ok := body["userName"]; ok {
		var name string
		if json.Unmarshal(raw, &name) != nil || name != id {
			scimError(w, http.StatusBadRequest, "mutability", "userName is the account and cannot change.")
			return
		}
	}
	var ext extension
	if raw, ok := body[SchemaExtension]; ok {
		if err := json.Unmarshal(raw, &ext); err != nil {
			scimError(w, http.StatusBadRequest, "invalidValue", "The extension is not readable: "+err.Error())
			return
		}
	}
	if !s.replace(w, r, id, ext.Identities, a) {
		return
	}
	s.get(w, r, id)
}

// patchOp is one PATCH operation.
type patchOp struct {
	Op    string          `json:"op"`
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value"`
}

func (s *Server) patch(w http.ResponseWriter, r *http.Request, id string, a identity.Actor) {
	var body struct {
		Schemas    []string  `json:"schemas"`
		Operations []patchOp `json:"Operations"`
	}
	if err := readBody(r, &body); err != nil {
		scimError(w, http.StatusBadRequest, "invalidSyntax", err.Error())
		return
	}
	if len(body.Operations) == 0 {
		scimError(w, http.StatusBadRequest, "invalidSyntax", "No Operations.")
		return
	}
	current, err := s.provisioned(r.Context(), id)
	if err != nil {
		s.unavailable(w, err)
		return
	}
	want := current
	for _, op := range body.Operations {
		verb := strings.ToLower(op.Op)
		if verb != "add" && verb != "replace" && verb != "remove" {
			scimError(w, http.StatusBadRequest, "invalidSyntax", fmt.Sprintf("op %q is not add, replace or remove", op.Op))
			return
		}
		ids, isIDs, match, err := opIdentities(op)
		if err != nil {
			var pe pathError
			if errors.As(err, &pe) {
				scimError(w, http.StatusBadRequest, pe.scimType, err.Error())
				return
			}
			scimError(w, http.StatusBadRequest, "invalidValue", err.Error())
			return
		}
		if !isIDs {
			// Core attributes are accepted and ignored.
			continue
		}
		switch {
		case match != nil && verb != "remove":
			scimError(w, http.StatusBadRequest, "invalidPath", "a value filter on identities is served only for remove")
			return
		case match != nil:
			var keep []Identity
			for _, x := range want {
				if !match(x) {
					keep = append(keep, x)
				}
			}
			want = keep
		case verb == "replace":
			want = ids
		case verb == "add":
			want = union(want, ids)
		case len(op.Value) == 0 || string(op.Value) == "null":
			want = nil
		default:
			want = minus(want, ids)
		}
	}
	if !s.replace(w, r, id, want, a) {
		return
	}
	s.get(w, r, id)
}

// pathError is a PATCH path this server does not serve.
type pathError struct{ scimType, msg string }

func (e pathError) Error() string { return e.msg }

// valueFilterRE is a value filter on identities: comparisons of issuer or
// subject with eq, joined by and.
var (
	valueFilterRE = regexp.MustCompile(`^(?i:(?:` + regexp.QuoteMeta(SchemaExtension) + `:)?identities)\[(.*)\]$`)
	compareRE     = regexp.MustCompile(`^\s*(issuer|subject)\s+eq\s+"((?:[^"\\]|\\.)*)"\s*$`)
)

// parseValueFilter reads `issuer eq "x" and subject eq "y"`.
func parseValueFilter(f string) (func(Identity) bool, error) {
	want := map[string]string{}
	for _, part := range regexp.MustCompile(`(?i)\s+and\s+`).Split(f, -1) {
		m := compareRE.FindStringSubmatch(part)
		if m == nil {
			return nil, pathError{"invalidFilter", fmt.Sprintf("the value filter %q is not issuer or subject eq a string, joined by and", f)}
		}
		var v string
		if err := json.Unmarshal([]byte(`"`+m[2]+`"`), &v); err != nil {
			return nil, pathError{"invalidFilter", fmt.Sprintf("the value filter %q: %v", f, err)}
		}
		want[m[1]] = v
	}
	return func(x Identity) bool {
		if v, ok := want["issuer"]; ok && x.Issuer != v {
			return false
		}
		if v, ok := want["subject"]; ok && x.Subject != v {
			return false
		}
		return true
	}, nil
}

// opIdentities reads the identities a PATCH operation names: a path of
// the extension's identities with a list, a path with a value filter
// (match), or no path with an object holding the extension. isIDs is
// false for an operation on a core attribute; a path into the extension
// this server does not serve is a pathError.
func opIdentities(op patchOp) (ids []Identity, isIDs bool, match func(Identity) bool, err error) {
	path := strings.TrimSpace(op.Path)
	lower := strings.ToLower(path)
	switch {
	case strings.EqualFold(path, SchemaExtension+":identities"), strings.EqualFold(path, "identities"):
		if len(op.Value) == 0 || string(op.Value) == "null" {
			return nil, true, nil, nil
		}
		if err := json.Unmarshal(op.Value, &ids); err != nil {
			return nil, true, nil, fmt.Errorf("identities must be a list of {issuer, subject}: %v", err)
		}
		return ids, true, nil, nil
	case valueFilterRE.MatchString(path):
		m, err := parseValueFilter(valueFilterRE.FindStringSubmatch(path)[1])
		return nil, true, m, err
	case strings.EqualFold(path, SchemaExtension):
		var ext extension
		if err := json.Unmarshal(op.Value, &ext); err != nil {
			return nil, true, nil, fmt.Errorf("the extension is not readable: %v", err)
		}
		return ext.Identities, true, nil, nil
	case strings.Contains(lower, "selflinkedidentities"):
		return nil, true, nil, pathError{"mutability", "selfLinkedIdentities is read-only"}
	case strings.Contains(lower, "identities"), strings.HasPrefix(lower, strings.ToLower(SchemaExtension)):
		return nil, true, nil, pathError{"invalidPath", fmt.Sprintf("the path %q is not served", path)}
	case path == "":
		var v map[string]json.RawMessage
		if json.Unmarshal(op.Value, &v) != nil {
			return nil, false, nil, nil
		}
		raw, ok := v[SchemaExtension]
		if !ok {
			return nil, false, nil, nil
		}
		var ext extension
		if err := json.Unmarshal(raw, &ext); err != nil {
			return nil, true, nil, fmt.Errorf("the extension is not readable: %v", err)
		}
		return ext.Identities, true, nil, nil
	}
	return nil, false, nil, nil
}

func union(a, b []Identity) []Identity {
	out := append([]Identity(nil), a...)
	for _, x := range b {
		if !containsID(out, x) {
			out = append(out, x)
		}
	}
	return out
}

func minus(a, b []Identity) []Identity {
	var out []Identity
	for _, x := range a {
		if !containsID(b, x) {
			out = append(out, x)
		}
	}
	return out
}

func containsID(list []Identity, x Identity) bool {
	for _, y := range list {
		if y == x {
			return true
		}
	}
	return false
}

// provisioned are account's provisioned identities.
func (s *Server) provisioned(ctx context.Context, account string) ([]Identity, error) {
	links, err := s.o.Linker.Store().List(ctx, identity.Filter{User: account, Via: identity.ViaProvisioned})
	if err != nil {
		return nil, err
	}
	out := make([]Identity, 0, len(links))
	for _, l := range links {
		out = append(out, Identity{Issuer: l.Issuer, Subject: l.Subject})
	}
	return out, nil
}

// replace makes want the account's provisioned links. The whole request
// is checked first, and nothing is written when it is refused: an issuer
// no provider takes links of, a reserved account, or an identity linked
// to another account. Then the provisioned links not in want are removed
// and the new identities linked as provisioned; an identity the account
// itself already holds stays as it is, and one already provisioned is
// left alone. A suspended account's removals are applied and its new
// identities refused (403). A write that fails part way answers with what
// was applied. It answers the error and reports false on a failure.
func (s *Server) replace(w http.ResponseWriter, r *http.Request, account string, want []Identity, a identity.Actor) bool {
	ctx := r.Context()
	if len(want) > maxIdentities {
		scimError(w, http.StatusBadRequest, "invalidValue", fmt.Sprintf("at most %d identities", maxIdentities))
		return false
	}
	providers := map[string]string{} // issuer -> provider
	if s.o.Providers != nil {
		for name, iss := range s.o.Providers() {
			if old, dup := providers[iss]; !dup || name < old {
				providers[iss] = name
			}
		}
	}
	for _, id := range want {
		if id.Issuer == "" || id.Subject == "" {
			scimError(w, http.StatusBadRequest, "invalidValue", "Each identity needs an issuer and a subject.")
			return false
		}
		if _, ok := providers[id.Issuer]; !ok {
			scimError(w, http.StatusBadRequest, "invalidValue", fmt.Sprintf("No provider of this server takes links of issuer %q.", id.Issuer))
			return false
		}
	}
	links, err := s.o.Linker.Store().List(ctx, identity.Filter{User: account})
	if err != nil {
		s.unavailable(w, err)
		return false
	}
	held := map[Identity]identity.Link{}
	for _, l := range links {
		held[Identity{Issuer: l.Issuer, Subject: l.Subject}] = l
	}
	var adds []Identity
	for _, id := range want {
		if _, ok := held[id]; !ok && !containsID(adds, id) {
			adds = append(adds, id)
		}
	}
	var removes []identity.Link
	for idt, l := range held {
		if l.Via == identity.ViaProvisioned && !containsID(want, idt) {
			removes = append(removes, l)
		}
	}
	slices.SortFunc(removes, func(x, y identity.Link) int { return strings.Compare(x.Subject, y.Subject) })

	// Check every addition before writing anything.
	suspended := false
	for _, id := range adds {
		err := s.o.Linker.Check(ctx, account, identity.Proof{Provider: providers[id.Issuer], Issuer: id.Issuer, Subject: id.Subject, Via: identity.ViaProvisioned})
		switch identity.RefusalReason(err) {
		case "":
			if err != nil {
				s.unavailable(w, err)
				return false
			}
		case identity.ReasonSuspended:
			suspended = true
		default:
			scimError(w, http.StatusBadRequest, "invalidValue", err.Error())
			return false
		}
		if suspended {
			break
		}
		if l, ok, err := s.o.Linker.Store().Lookup(ctx, id.Issuer, id.Subject); err != nil {
			s.unavailable(w, err)
			return false
		} else if ok && l.User != account {
			scimError(w, http.StatusConflict, "uniqueness", fmt.Sprintf("The identity %s %s is linked to another account; nothing was changed.", id.Issuer, id.Subject))
			return false
		}
	}

	var applied []string
	for _, l := range removes {
		if _, err := s.o.Linker.Unlink(ctx, l.ID, account, identity.UnlinkProvisioned, a); err != nil && !errors.Is(err, identity.ErrNotFound) {
			s.partial(w, http.StatusServiceUnavailable, "", applied, fmt.Sprintf("removing %s %s: %v", l.Issuer, l.Subject, err))
			return false
		}
		applied = append(applied, "removed "+l.Issuer+" "+l.Subject)
	}
	if suspended && len(adds) > 0 {
		var refused []string
		for _, id := range adds {
			refused = append(refused, id.Issuer+" "+id.Subject)
		}
		s.partial(w, http.StatusForbidden, "", applied, "the account is suspended; not linked: "+strings.Join(refused, ", "))
		return false
	}
	for _, id := range adds {
		_, err := s.o.Linker.Link(ctx, account, identity.Proof{Provider: providers[id.Issuer], Issuer: id.Issuer, Subject: id.Subject, Via: identity.ViaProvisioned}, a)
		switch {
		case identity.RefusalReason(err) == identity.ReasonTaken:
			s.partial(w, http.StatusConflict, "uniqueness", applied, fmt.Sprintf("the identity %s %s is linked to another account", id.Issuer, id.Subject))
			return false
		case err != nil:
			s.partial(w, http.StatusServiceUnavailable, "", applied, fmt.Sprintf("linking %s %s: %v", id.Issuer, id.Subject, err))
			return false
		}
		applied = append(applied, "linked "+id.Issuer+" "+id.Subject)
	}
	return true
}

// partial answers a request that stopped part way, naming what was
// applied.
func (s *Server) partial(w http.ResponseWriter, status int, scimType string, applied []string, why string) {
	done := "nothing was changed"
	if len(applied) > 0 {
		done = "applied: " + strings.Join(applied, "; ")
	}
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "30")
	}
	scimError(w, status, scimType, fmt.Sprintf("Stopped: %s; %s.", why, done))
}

func (s *Server) unavailable(w http.ResponseWriter, err error) {
	s.o.Logger.Warn("SCIM: identity links unavailable", "error", err)
	w.Header().Set("Retry-After", "30")
	scimError(w, http.StatusServiceUnavailable, "", "The identity links cannot be read or written right now.")
}

func writeSCIM(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/scim+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func scimError(w http.ResponseWriter, status int, scimType, detail string) {
	body := map[string]any{"schemas": []string{schemaError}, "status": fmt.Sprint(status), "detail": detail}
	if scimType != "" {
		body["scimType"] = scimType
	}
	writeSCIM(w, status, body)
}
