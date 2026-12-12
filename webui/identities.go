package webui

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/identity"
)

// Identity linking: a logged-in user links an external identity (a
// CILogon or AmSC identity) to their account, proving it either by a
// fresh login at the issuer (the browser proof) or by a token the issuer
// minted minutes ago (the token proof). Either proof ends at a
// confirmation the user accepts; only the confirmation writes the link.

// Linking configures identity linking.
type Linking struct {
	// Linker applies the linking rules; nil offers no linking.
	Linker *identity.Linker
	// Providers returns the providers that take links
	// (IRI_AUTH_<p>_LINKS), as the configuration is now.
	Providers func() []LinkProvider
	// SessionMaxAge is the age of a login past which it must log in
	// again to link (IRI_LINK_SESSION_MAX_AGE).
	SessionMaxAge time.Duration
	// RedirectURL is the browser proof's callback, <public URL>/link/callback.
	RedirectURL string
}

// LinkProvider is a provider that takes links.
type LinkProvider struct {
	Settings auth.LinkSettings
	Prover   auth.LinkProver
	// ClientSecret is LINK_CLIENT_SECRET_FILE's content, "" for a public
	// client.
	ClientSecret string
}

// DefaultLinkSessionMaxAge is IRI_LINK_SESSION_MAX_AGE's default.
const DefaultLinkSessionMaxAge = 900 * time.Second

// Linking limits.
const (
	// linkPendingLifetime is how long a user has to finish a browser
	// proof, and to confirm a proof.
	linkPendingLifetime = 10 * time.Minute
	// maxProofToken bounds a pasted token.
	maxProofToken = 64 << 10
)

// Cookies of linking. Both are sealed with a key made at start and bound
// to the session.
const (
	linkCookie  = "__Host-iri_link"       // a browser proof in progress
	proofCookie = "__Host-iri_link_proof" // a proof awaiting confirmation
)

// pendingLink is a browser proof sent to the issuer and not yet back.
type pendingLink struct {
	Provider string `json:"p"`
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	SID      string `json:"i"` // the session that began it
	Start    int64  `json:"t"` // Unix seconds
	Expires  int64  `json:"e"`
}

// pendingProof is a verified proof awaiting the user's confirmation.
type pendingProof struct {
	Provider   string `json:"provider"`
	Issuer     string `json:"issuer"`
	Subject    string `json:"subject"`
	Email      string `json:"email,omitempty"`
	Name       string `json:"name,omitempty"`
	Via        string `json:"via"`
	VerifiedAt int64  `json:"verified_at"`
}

// proofCookieValue is pendingProof as sealed (with the fields the pages
// are not sent).
type proofCookieValue struct {
	P   pendingProof `json:"p"`
	Jti string       `json:"j,omitempty"`
	SID string       `json:"i"`
	Exp int64        `json:"e"`
}

func (s *Server) identityRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /web/api/identities", s.user(s.handleIdentities))
	mux.HandleFunc("POST /web/api/identities/link", s.user(s.handleLinkStart))
	mux.HandleFunc("POST /web/api/identities/link-token", s.user(s.handleLinkToken))
	mux.HandleFunc("GET /web/api/identities/pending", s.user(s.handlePendingLink))
	mux.HandleFunc("DELETE /web/api/identities/pending", s.user(s.handleCancelLink))
	mux.HandleFunc("POST /web/api/identities/confirm", s.user(s.handleConfirmLink))
	mux.HandleFunc("DELETE /web/api/identities/{id}", s.user(s.handleUnlink))
	mux.HandleFunc("GET /link/callback", s.handleLinkCallback)
}

// linkProviders are the providers that take links now.
func (s *Server) linkProviders() []LinkProvider {
	if s.o.Linking.Linker == nil || s.o.Linking.Providers == nil {
		return nil
	}
	return s.o.Linking.Providers()
}

func (s *Server) linkProvider(name string) (LinkProvider, bool) {
	for _, p := range s.linkProviders() {
		if strings.EqualFold(p.Settings.Provider, name) {
			return p, true
		}
	}
	return LinkProvider{}, false
}

// actor is the session's user as the linking rules' actor.
func (s *Server) actor(r *http.Request, sess *session) identity.Actor {
	return identity.Actor{User: sess.p.LocalUser, Surface: identity.SurfaceWeb, Peer: r.RemoteAddr}
}

// providerView is a linkable provider as the pages show it.
type providerView struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Issuer   string `json:"issuer"`
	Browser  bool   `json:"browser"`
	Token    bool   `json:"token"`
	Audience string `json:"audience,omitempty"`
	// TokenMaxAge is how old a pasted token may be, in seconds.
	TokenMaxAge int `json:"token_max_age"`
}

// handleIdentities lists the session's own links and the providers it
// may link.
func (s *Server) handleIdentities(w http.ResponseWriter, r *http.Request, sess *session) {
	if s.o.Linking.Linker == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "links": []identity.Link{}, "providers": []providerView{}})
		return
	}
	links, err := s.o.Linking.Linker.Store().List(r.Context(), identity.Filter{User: sess.p.LocalUser})
	if err != nil {
		s.linkUnavailable(w, r, err)
		return
	}
	providers := []providerView{}
	for _, p := range s.linkProviders() {
		providers = append(providers, providerView{
			Name: p.Settings.Provider, Type: p.Settings.Type, Issuer: p.Settings.Issuer,
			Browser: p.Settings.ClientID != "" && p.Prover.HasDiscovery(), Token: true,
			Audience: p.Settings.Audience, TokenMaxAge: int(p.Settings.TokenMaxAge / time.Second),
		})
	}
	age := s.now().Sub(sess.created)
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":           true,
		"user":              sess.p.LocalUser,
		"links":             links,
		"providers":         providers,
		"session_fresh":     age <= s.o.Linking.SessionMaxAge,
		"session_max_age":   int(s.o.Linking.SessionMaxAge / time.Second),
		"session_logged_in": sess.created.Unix(),
	})
}

// linkPreamble checks what every link request needs: linking offered,
// the CSRF token, and a login no older than the session bound. It
// answers and reports false when one fails.
func (s *Server) linkPreamble(w http.ResponseWriter, r *http.Request, sess *session) bool {
	if s.o.Linking.Linker == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no_linking", "detail": "This server offers no identity linking."})
		return false
	}
	if !s.csrfOK(r, sess) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "csrf"})
		return false
	}
	if s.now().Sub(sess.created) > s.o.Linking.SessionMaxAge {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login_again",
			"detail": fmt.Sprintf("Linking needs a login from the last %d minutes; log in again.", int(s.o.Linking.SessionMaxAge/time.Minute))})
		return false
	}
	return true
}

// readJSON reads a small JSON body into v.
func readJSON(r *http.Request, v any, limit int64) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return err
	}
	if int64(len(b)) > limit {
		return errors.New("the body is too large")
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// handleLinkStart begins a browser proof: it answers the issuer's
// authorization URL, asking for a fresh login (prompt=login and max_age),
// and keeps the proof's state in a sealed cookie bound to the session.
func (s *Server) handleLinkStart(w http.ResponseWriter, r *http.Request, sess *session) {
	if !s.linkPreamble(w, r, sess) {
		return
	}
	var body struct {
		Provider string `json:"provider"`
	}
	if err := readJSON(r, &body, 4096); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request", "detail": err.Error()})
		return
	}
	p, ok := s.linkProvider(body.Provider)
	if !ok {
		s.o.Linking.Linker.Refuse(r.Context(), sess.p.LocalUser, identity.Proof{Provider: body.Provider, Via: identity.ViaBrowser}, s.actor(r, sess),
			identity.Refused(identity.ReasonDisabledProvider, fmt.Errorf("provider %q does not take links", body.Provider)))
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": identity.ReasonDisabledProvider, "detail": "No such provider takes links."})
		return
	}
	if p.Settings.ClientID == "" || !p.Prover.HasDiscovery() {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "no_browser_proof",
			"detail": "This provider has no browser login for linking; paste a token instead."})
		return
	}
	disc, err := p.Prover.Discovery(r.Context())
	if err != nil || disc.AuthorizationEndpoint == "" || disc.TokenEndpoint == "" {
		s.log.WarnContext(r.Context(), "identity link: the issuer's discovery document is unavailable", "provider", p.Settings.Provider, "error", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable", "detail": "The issuer cannot be reached right now."})
		return
	}
	if pairwiseOnly(disc.SubjectTypes) {
		s.log.ErrorContext(r.Context(), "identity link: the issuer gives only pairwise subjects; a link would not match its tokens", "provider", p.Settings.Provider)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "no_browser_proof",
			"detail": "This issuer gives each client a different subject, so a browser login cannot prove the identity its tokens carry."})
		return
	}
	state, nonce, verifier := randomToken(), randomToken(), randomToken()
	extra := url.Values{"prompt": {"login"}, "max_age": {fmt.Sprint(int(p.Settings.MaxAge / time.Second))}}
	target, err := authorizeURL(disc.AuthorizationEndpoint, p.Settings.ClientID, s.o.Linking.RedirectURL, []string{"openid", "email", "profile"}, state, nonce, verifier, extra)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable", "detail": err.Error()})
		return
	}
	now := s.now()
	setCookie(w, linkCookie, s.linkSealer.sealJSON(linkCookie, pendingLink{
		Provider: p.Settings.Provider, State: state, Nonce: nonce, Verifier: verifier, SID: sess.sid,
		Start: now.Unix(), Expires: now.Add(linkPendingLifetime).Unix(),
	}), linkPendingLifetime)
	writeJSON(w, http.StatusOK, map[string]string{"url": target})
}

// pairwiseOnly reports whether an issuer gives only pairwise subjects.
func pairwiseOnly(types []string) bool {
	return len(types) > 0 && !slices.Contains(types, "public")
}

// handleLinkCallback finishes a browser proof: the state must be the
// pending link's, the session the one that began it; the code is
// redeemed with the link client; the ID token must verify with the link
// client as its audience, carry the nonce, and show a login at the issuer
// made after the link began (auth_time, less the leeway). The proof then
// awaits the user's confirmation.
func (s *Server) handleLinkCallback(w http.ResponseWriter, r *http.Request) {
	securityHeadersNoStore(w)
	q := r.URL.Query()
	c, err := r.Cookie(linkCookie)
	setCookie(w, linkCookie, "", 0)
	var pl pendingLink
	if err != nil || !s.linkSealer.openJSON(linkCookie, c.Value, &pl) || s.now().Unix() >= pl.Expires ||
		subtle.ConstantTimeCompare([]byte(pl.State), []byte(q.Get("state"))) != 1 || q.Get("state") == "" {
		s.linkRedirect(w, r, "expired")
		return
	}
	sess, ok := s.sessions.get(r)
	if !ok || sess.sid != pl.SID {
		s.linkRedirect(w, r, "expired")
		return
	}
	p, ok := s.linkProvider(pl.Provider)
	if !ok {
		s.linkRedirect(w, r, identity.ReasonDisabledProvider)
		return
	}
	proof := identity.Proof{Provider: p.Settings.Provider, Issuer: p.Settings.Issuer, Via: identity.ViaBrowser}
	refuse := func(reason string, err error) {
		s.o.Linking.Linker.Refuse(r.Context(), sess.p.LocalUser, proof, s.actor(r, sess), identity.Refused(reason, err))
		s.log.InfoContext(r.Context(), "identity link refused", "user", sess.p.LocalUser, "provider", p.Settings.Provider, "reason", reason, "error", err)
		s.linkRedirect(w, r, reason)
	}
	if e := q.Get("error"); e != "" {
		s.linkRedirect(w, r, "denied")
		return
	}
	disc, err := p.Prover.Discovery(r.Context())
	if err != nil || disc.TokenEndpoint == "" {
		s.linkRedirect(w, r, "unavailable")
		return
	}
	client := p.Prover.HTTPClient()
	if client == nil {
		client = http.DefaultClient
	}
	tr, err := exchange(r.Context(), client, disc.TokenEndpoint, p.Settings.ClientID, p.ClientSecret, s.o.Linking.RedirectURL, q.Get("code"), pl.Verifier)
	if err != nil || tr.IDToken == "" {
		if err == nil {
			err = errors.New("the token endpoint returned no id_token")
		}
		refuse(identity.ReasonVerification, err)
		return
	}
	v, err := p.Prover.ProofVerifier([]string{p.Settings.ClientID})
	if err != nil {
		refuse(identity.ReasonVerification, err)
		return
	}
	claims, err := v.Verify(r.Context(), tr.IDToken)
	if err == nil && claims.TemporaryKey != "" {
		err = errors.New("signed by a test key")
	}
	if err == nil {
		if azp, ok := claims.String("azp"); ok && azp != p.Settings.ClientID {
			err = fmt.Errorf("azp %q", azp)
		}
	}
	if err == nil {
		if got, _ := claims.String("nonce"); subtle.ConstantTimeCompare([]byte(got), []byte(pl.Nonce)) != 1 {
			err = errors.New("the ID token's nonce is not the link's")
		}
	}
	if err != nil {
		refuse(identity.ReasonVerification, err)
		return
	}
	sub, _ := claims.String("sub")
	proof.Subject = sub
	if sub == "" {
		refuse(identity.ReasonVerification, errors.New("the ID token has no sub"))
		return
	}
	at, err := loginTime(claims, p.Settings.RequireAuthTime)
	if err != nil {
		refuse(identity.ReasonStale, err)
		return
	}
	start := time.Unix(pl.Start, 0)
	if at.Before(start.Add(-p.Settings.Leeway)) || s.now().Sub(at) > p.Settings.MaxAge+p.Settings.Leeway {
		refuse(identity.ReasonStale, fmt.Errorf("the issuer login at %s is not fresh", at.UTC().Format(time.RFC3339)))
		return
	}
	proof.VerifiedAt = at
	proof.Email, _ = claims.String("email")
	proof.Name, _ = claims.String("name")
	s.holdProof(w, sess, proof)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/identities?confirm=1", http.StatusFound)
}

// loginTime is the claims' auth_time, or iat when auth_time is not
// required and absent.
func loginTime(c jwtauth.Claims, requireAuthTime bool) (time.Time, error) {
	if f, ok := c.Raw["auth_time"].(float64); ok && f > 0 {
		return time.Unix(int64(f), 0), nil
	}
	if requireAuthTime {
		return time.Time{}, errors.New("the ID token has no auth_time")
	}
	if f, ok := c.Raw["iat"].(float64); ok && f > 0 {
		return time.Unix(int64(f), 0), nil
	}
	return time.Time{}, errors.New("the ID token has neither auth_time nor iat")
}

func securityHeadersNoStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
}

// linkRedirect sends the browser back to the Identities page with an
// error code.
func (s *Server) linkRedirect(w http.ResponseWriter, r *http.Request, code string) {
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/identities?link_error="+url.QueryEscape(code), http.StatusFound)
}

// holdProof keeps a verified proof for confirmation, bound to sess.
func (s *Server) holdProof(w http.ResponseWriter, sess *session, p identity.Proof) {
	exp := s.now().Add(linkPendingLifetime)
	setCookie(w, proofCookie, s.linkSealer.sealJSON(proofCookie, proofCookieValue{
		P: pendingProof{Provider: p.Provider, Issuer: p.Issuer, Subject: p.Subject, Email: p.Email, Name: p.Name,
			Via: p.Via, VerifiedAt: p.VerifiedAt.Unix()},
		Jti: p.Jti, SID: sess.sid, Exp: exp.Unix(),
	}), linkPendingLifetime)
}

// heldProof is the proof the request's cookie holds for sess.
func (s *Server) heldProof(r *http.Request, sess *session) (proofCookieValue, bool) {
	c, err := r.Cookie(proofCookie)
	if err != nil {
		return proofCookieValue{}, false
	}
	var v proofCookieValue
	if !s.linkSealer.openJSON(proofCookie, c.Value, &v) || v.SID != sess.sid || s.now().Unix() >= v.Exp {
		return proofCookieValue{}, false
	}
	return v, true
}

// handleLinkToken verifies a pasted token as proof of an identity: the
// provider verifies it as it verifies a bearer token, with the link
// audience when one is set; it must have been minted within the
// provider's LINK_TOKEN_MAX_AGE (iat, and auth_time when present). The
// proof then awaits the user's confirmation.
func (s *Server) handleLinkToken(w http.ResponseWriter, r *http.Request, sess *session) {
	if !s.linkPreamble(w, r, sess) {
		return
	}
	var body struct {
		Provider string `json:"provider"`
		Token    string `json:"token"`
	}
	if err := readJSON(r, &body, maxProofToken); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request", "detail": err.Error()})
		return
	}
	body.Token = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(body.Token), "Bearer "))
	p, ok := s.linkProvider(body.Provider)
	if !ok {
		s.o.Linking.Linker.Refuse(r.Context(), sess.p.LocalUser, identity.Proof{Provider: body.Provider, Via: identity.ViaToken}, s.actor(r, sess),
			identity.Refused(identity.ReasonDisabledProvider, fmt.Errorf("provider %q does not take links", body.Provider)))
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": identity.ReasonDisabledProvider, "detail": "No such provider takes links."})
		return
	}
	proof, err := s.verifyTokenProof(r.Context(), p, body.Token)
	if err != nil {
		reason := identity.RefusalReason(err)
		s.o.Linking.Linker.Refuse(r.Context(), sess.p.LocalUser, proof, s.actor(r, sess), err)
		s.log.InfoContext(r.Context(), "identity link refused", "user", sess.p.LocalUser, "provider", p.Settings.Provider, "reason", reason, "error", err)
		detail := "The token is not a proof this server accepts: " + err.Error()
		if reason == identity.ReasonStale {
			detail = fmt.Sprintf("The token is too old: mint one and paste it within %d seconds.", int(p.Settings.TokenMaxAge/time.Second))
		}
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": reason, "detail": detail})
		return
	}
	s.holdProof(w, sess, proof)
	writeJSON(w, http.StatusOK, map[string]any{"pending": s.pendingView(proof, sess)})
}

// verifyTokenProof checks a token proof for p.
func (s *Server) verifyTokenProof(ctx context.Context, p LinkProvider, raw string) (identity.Proof, error) {
	proof := identity.Proof{Provider: p.Settings.Provider, Issuer: p.Settings.Issuer, Via: identity.ViaToken}
	if raw == "" {
		return proof, identity.Refused(identity.ReasonVerification, errors.New("no token"))
	}
	auds := p.Prover.Audiences()
	if p.Settings.Audience != "" {
		auds = []string{p.Settings.Audience}
	}
	claims, err := p.Prover.VerifyProof(ctx, raw, auds)
	if err != nil {
		return proof, identity.Refused(identity.ReasonVerification, err)
	}
	proof.Subject, _ = claims.String("sub")
	proof.Jti = claims.ID
	proof.Email, _ = claims.String("email")
	proof.Name, _ = claims.String("name")
	now := s.now()
	iatF, ok := claims.Raw["iat"].(float64)
	if !ok || iatF <= 0 {
		return proof, identity.Refused(identity.ReasonStale, errors.New("the token has no iat"))
	}
	iat := time.Unix(int64(iatF), 0)
	if now.Sub(iat) > p.Settings.TokenMaxAge {
		return proof, identity.Refused(identity.ReasonStale, fmt.Errorf("issued %s ago", now.Sub(iat).Round(time.Second)))
	}
	proof.VerifiedAt = iat
	if f, ok := claims.Raw["auth_time"].(float64); ok && f > 0 {
		at := time.Unix(int64(f), 0)
		if now.Sub(at) > p.Settings.TokenMaxAge {
			return proof, identity.Refused(identity.ReasonStale, fmt.Errorf("its login was %s ago", now.Sub(at).Round(time.Second)))
		}
		proof.VerifiedAt = at
	}
	return proof, nil
}

// pendingView is a proof as the confirmation shows it.
func (s *Server) pendingView(p identity.Proof, sess *session) map[string]any {
	return map[string]any{
		"provider": p.Provider, "issuer": p.Issuer, "subject": p.Subject, "email": p.Email, "name": p.Name,
		"via": p.Via, "verified_at": p.VerifiedAt.Unix(), "account": sess.p.LocalUser,
	}
}

func (v proofCookieValue) proof() identity.Proof {
	return identity.Proof{
		Provider: v.P.Provider, Issuer: v.P.Issuer, Subject: v.P.Subject, Email: v.P.Email, Name: v.P.Name,
		Via: v.P.Via, VerifiedAt: time.Unix(v.P.VerifiedAt, 0), Jti: v.Jti,
	}
}

// handlePendingLink answers the proof awaiting confirmation, if any.
func (s *Server) handlePendingLink(w http.ResponseWriter, r *http.Request, sess *session) {
	v, ok := s.heldProof(r, sess)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"pending": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pending": s.pendingView(v.proof(), sess)})
}

// handleCancelLink drops the proof awaiting confirmation.
func (s *Server) handleCancelLink(w http.ResponseWriter, r *http.Request, sess *session) {
	if !s.csrfOK(r, sess) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "csrf"})
		return
	}
	setCookie(w, proofCookie, "", 0)
	w.WriteHeader(http.StatusNoContent)
}

// handleConfirmLink writes the link the user confirmed.
func (s *Server) handleConfirmLink(w http.ResponseWriter, r *http.Request, sess *session) {
	if !s.linkPreamble(w, r, sess) {
		return
	}
	v, ok := s.heldProof(r, sess)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "expired", "detail": "No proof awaits confirmation; prove the identity again."})
		return
	}
	setCookie(w, proofCookie, "", 0)
	l, err := s.o.Linking.Linker.Link(r.Context(), sess.p.LocalUser, v.proof(), s.actor(r, sess))
	if err != nil {
		s.linkError(w, r, err)
		return
	}
	s.log.InfoContext(r.Context(), "identity linked", "user", l.User, "provider", l.Provider, "issuer", l.Issuer, "subject", l.Subject, "via", l.Via)
	writeJSON(w, http.StatusOK, map[string]any{"link": l})
}

// linkError answers a link the rules refused.
func (s *Server) linkError(w http.ResponseWriter, r *http.Request, err error) {
	reason := identity.RefusalReason(err)
	status := http.StatusUnprocessableEntity
	switch reason {
	case identity.ReasonTaken:
		status = http.StatusConflict
	case identity.ReasonPrivileged, identity.ReasonSuspended:
		status = http.StatusForbidden
	case "":
		s.linkUnavailable(w, r, err)
		return
	}
	writeJSON(w, status, map[string]string{"error": reason, "detail": err.Error()})
}

func (s *Server) linkUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	s.log.WarnContext(r.Context(), "identity links unavailable", "error", err)
	w.Header().Set("Retry-After", "30")
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable", "detail": "The identity links cannot be read or written right now; retry later."})
}

// handleUnlink removes one of the session's own links.
func (s *Server) handleUnlink(w http.ResponseWriter, r *http.Request, sess *session) {
	if s.o.Linking.Linker == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no_linking"})
		return
	}
	if !s.csrfOK(r, sess) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "csrf"})
		return
	}
	l, err := s.o.Linking.Linker.Unlink(r.Context(), r.PathValue("id"), sess.p.LocalUser, identity.UnlinkUser, s.actor(r, sess))
	switch {
	case errors.Is(err, identity.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "detail": "No such link of yours."})
	case err != nil:
		s.linkUnavailable(w, r, err)
	default:
		s.log.InfoContext(r.Context(), "identity unlinked", "user", l.User, "issuer", l.Issuer, "subject", l.Subject)
		writeJSON(w, http.StatusOK, map[string]any{"link": l})
	}
}
