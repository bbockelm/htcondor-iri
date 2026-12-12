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
		ids, isIDs, err := opIdentities(op)
		if err != nil {
			scimError(w, http.StatusBadRequest, "invalidValue", err.Error())
			return
		}
		if !isIDs {
			// Core attributes are accepted and ignored.
			continue
		}
		switch strings.ToLower(op.Op) {
		case "replace":
			want = ids
		case "add":
			want = union(want, ids)
		case "remove":
			if len(op.Value) == 0 || string(op.Value) == "null" {
				want = nil
			} else {
				want = minus(want, ids)
			}
		default:
			scimError(w, http.StatusBadRequest, "invalidSyntax", fmt.Sprintf("op %q is not add, replace or remove", op.Op))
			return
		}
	}
	if !s.replace(w, r, id, want, a) {
		return
	}
	s.get(w, r, id)
}

// opIdentities reads the identities a PATCH operation names: a path of
// the extension's identities with a list, or no path with an object
// holding the extension. isIDs is false for an operation on anything else.
func opIdentities(op patchOp) (ids []Identity, isIDs bool, err error) {
	path := strings.TrimSpace(op.Path)
	switch {
	case strings.EqualFold(path, SchemaExtension+":identities"), strings.EqualFold(path, "identities"):
		if len(op.Value) == 0 || string(op.Value) == "null" {
			return nil, true, nil
		}
		if err := json.Unmarshal(op.Value, &ids); err != nil {
			return nil, true, fmt.Errorf("identities must be a list of {issuer, subject}: %v", err)
		}
		return ids, true, nil
	case strings.EqualFold(path, SchemaExtension):
		var ext extension
		if err := json.Unmarshal(op.Value, &ext); err != nil {
			return nil, true, fmt.Errorf("the extension is not readable: %v", err)
		}
		return ext.Identities, true, nil
	case path == "":
		var v map[string]json.RawMessage
		if json.Unmarshal(op.Value, &v) != nil {
			return nil, false, nil
		}
		raw, ok := v[SchemaExtension]
		if !ok {
			return nil, false, nil
		}
		var ext extension
		if err := json.Unmarshal(raw, &ext); err != nil {
			return nil, true, fmt.Errorf("the extension is not readable: %v", err)
		}
		return ext.Identities, true, nil
	}
	return nil, false, nil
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

// replace makes want the account's provisioned links: links not in want
// that were provisioned are removed; identities in want are linked as
// provisioned, except one the account itself already holds, which stays
// as it is. It answers the error and reports false on a failure.
func (s *Server) replace(w http.ResponseWriter, r *http.Request, account string, want []Identity, a identity.Actor) bool {
	ctx := r.Context()
	if len(want) > maxIdentities {
		scimError(w, http.StatusBadRequest, "invalidValue", fmt.Sprintf("at most %d identities", maxIdentities))
		return false
	}
	providers := map[string]string{} // issuer -> provider
	if s.o.Providers != nil {
		for name, iss := range s.o.Providers() {
			if _, dup := providers[iss]; !dup {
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
	for _, id := range want {
		if l, ok := held[id]; ok && l.Via != identity.ViaProvisioned {
			continue // the account's own link stays as it is
		}
		_, err := s.o.Linker.Link(ctx, account, identity.Proof{Provider: providers[id.Issuer], Issuer: id.Issuer, Subject: id.Subject, Via: identity.ViaProvisioned}, a)
		switch identity.RefusalReason(err) {
		case "":
			if err != nil {
				s.unavailable(w, err)
				return false
			}
		case identity.ReasonTaken:
			scimError(w, http.StatusConflict, "uniqueness", fmt.Sprintf("The identity %s %s is linked to another account.", id.Issuer, id.Subject))
			return false
		default:
			scimError(w, http.StatusBadRequest, "invalidValue", err.Error())
			return false
		}
	}
	for idt, l := range held {
		if l.Via != identity.ViaProvisioned || containsID(want, idt) {
			continue
		}
		if _, err := s.o.Linker.Unlink(ctx, l.ID, account, identity.UnlinkProvisioned, a); err != nil && !errors.Is(err, identity.ErrNotFound) {
			s.unavailable(w, err)
			return false
		}
	}
	return true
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
