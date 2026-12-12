package admin

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/identity"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Identities are the identity links' admin operations.
type Identities struct {
	Linker *identity.Linker
	// Providers returns the providers that take links, by name, with
	// their issuers.
	Providers func() map[string]string
}

// LinkInput is an administrator's link.
type LinkInput struct {
	User     string `json:"user"`
	Provider string `json:"provider"`
	Issuer   string `json:"issuer"`
	Subject  string `json:"subject"`
}

func (s *Service) identities() (*Identities, error) {
	if s.o.Identities == nil || s.o.Identities.Linker == nil {
		return nil, iri.Unavailable("Identity links are not available on this server.")
	}
	return s.o.Identities, nil
}

// actorOf is the caller as the linking rules' actor.
func actorOf(c Caller) identity.Actor {
	surface := identity.SurfaceAPI
	switch c.Surface {
	case SurfaceWeb:
		surface = identity.SurfaceWeb
	case SurfaceCLI:
		surface = identity.SurfaceCLI
	}
	return identity.Actor{User: c.User, Surface: surface, Peer: c.Peer, RequestID: c.RequestID}
}

// ListIdentities lists the links matching user and issuer ("" matches
// any).
func (s *Service) ListIdentities(ctx context.Context, user, issuer string) ([]identity.Link, error) {
	ids, err := s.identities()
	if err != nil {
		return nil, err
	}
	links, err := ids.Linker.Store().List(ctx, identity.Filter{User: user, Issuer: issuer})
	if err != nil {
		return nil, storeError(err)
	}
	return links, nil
}

// LinkIdentity links an identity to an account for an administrator: no
// proof, recorded as Via admin. The provider must take links; the rules
// of every link (first link wins, no reserved or suspended account)
// apply.
func (s *Service) LinkIdentity(ctx context.Context, c Caller, in LinkInput) (identity.Link, error) {
	ids, err := s.identities()
	if err != nil {
		return identity.Link{}, err
	}
	var p problems
	if in.User == "" {
		p.add("user", "is required")
	}
	if in.Subject == "" {
		p.add("subject", "is required")
	}
	checkLen(&p, "subject", in.Subject, 1024)
	provider, issuer := in.Provider, in.Issuer
	if ids.Providers != nil {
		for name, iss := range ids.Providers() {
			switch {
			case provider != "" && strings.EqualFold(name, provider):
				provider = name
				if issuer == "" {
					issuer = iss
				}
			case provider == "" && issuer != "" && iss == issuer:
				provider = name
			}
		}
	}
	if provider == "" && issuer == "" {
		p.add("provider", "a provider or an issuer is required")
	}
	if err := p.err(); err != nil {
		ids.Linker.Refuse(ctx, in.User, identity.Proof{Provider: provider, Issuer: issuer, Subject: in.Subject, Via: identity.ViaAdmin}, actorOf(c),
			identity.Refused(identity.ReasonVerification, err))
		return identity.Link{}, err
	}
	l, err := ids.Linker.Link(ctx, in.User, identity.Proof{Provider: provider, Issuer: issuer, Subject: in.Subject, Via: identity.ViaAdmin}, actorOf(c))
	if err != nil {
		return identity.Link{}, linkProblem(err)
	}
	return l, nil
}

// UnlinkIdentity removes any link for an administrator.
func (s *Service) UnlinkIdentity(ctx context.Context, c Caller, id string) (identity.Link, error) {
	ids, err := s.identities()
	if err != nil {
		return identity.Link{}, err
	}
	l, err := ids.Linker.Unlink(ctx, id, "", identity.UnlinkAdmin, actorOf(c))
	switch {
	case errors.Is(err, identity.ErrNotFound):
		return identity.Link{}, iri.NotFound("No identity link %q.", id)
	case err != nil:
		return identity.Link{}, storeError(err)
	}
	return l, nil
}

// linkProblem is a refused link as the API answers it.
func linkProblem(err error) error {
	switch identity.RefusalReason(err) {
	case identity.ReasonTaken:
		return iri.Conflict(0, "%s", err.Error())
	case identity.ReasonPrivileged, identity.ReasonSuspended:
		return iri.NewError(http.StatusForbidden, "%s", err.Error())
	case "":
		return storeError(err)
	default:
		return iri.Unprocessable("provider", err.Error())
	}
}

// identityExtensions are the list of links, for administrators.
func (s *Service) identityExtensions() []iri.Extension {
	return []iri.Extension{{
		ID: "x-htcondor-listIdentities", Method: "GET", Path: IdentitiesPath,
		Summary:     "List identity links",
		Description: "For the accounts in IRI_ADMINS. Query parameters user and issuer narrow the list.",
		Admin:       true,
		Response:    linkListSchema,
		Serve: func(r *http.Request) (any, error) {
			links, err := s.ListIdentities(r.Context(), r.URL.Query().Get("user"), r.URL.Query().Get("issuer"))
			if err != nil {
				return nil, err
			}
			if links == nil {
				links = []identity.Link{}
			}
			return map[string]any{"links": links}, nil
		},
		Refused: func(ctx context.Context, p principal.Principal) {
			if s.o.Record == nil {
				return
			}
			c := CallerFrom(ctx)
			e := audit.AppEvent{Type: identity.AuditListRefused, Actor: p.LocalUser, Peer: c.Peer, Outcome: audit.OutcomeDenied, Reason: "not_admin",
				Details: map[string]any{"Via": c.Surface, "RequestID": c.RequestID, "Provider": p.Provider}}
			if p.TestKey != "" {
				e.Details["TestKey"] = p.TestKey
			}
			s.o.Record(ctx, e)
		},
	}}
}
