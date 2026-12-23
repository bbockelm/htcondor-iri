package htcapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Tokens is a token endpoint's answer to a refresh.
type Tokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	// ExpiresIn is the access token's lifetime in seconds; 0 when the
	// answer gives none.
	ExpiresIn int64  `json:"expires_in"`
	Scope     string `json:"scope"`
}

// TokenError is the token endpoint refusing a request with an OAuth2
// error (RFC 6749 section 5.2).
type TokenError struct {
	// Status is the HTTP status of the answer.
	Status int
	// Code is the error code, e.g. invalid_grant.
	Code        string
	Description string
}

func (e *TokenError) Error() string {
	msg := fmt.Sprintf("token endpoint answered %d %s", e.Status, e.Code)
	if e.Description != "" {
		msg += ": " + e.Description
	}
	return msg
}

// GrantEnded reports whether the refusal ends the grant: invalid_grant
// (the refresh token is expired, revoked or already used, or the user may
// no longer hold the grant) or invalid_scope (the client may no longer
// have a scope the grant holds). Other refusals concern the client or the
// request, not the grant.
func (e *TokenError) GrantEnded() bool {
	return e.Code == "invalid_grant" || e.Code == "invalid_scope"
}

// Refresh redeems refreshToken at the token endpoint, as client clientID
// with secret (none for a public client). A refusal is a *TokenError; an
// endpoint that cannot be reached, or answers outside the OAuth2
// contract, is ErrUnavailable.
func (p *Provider) Refresh(ctx context.Context, refreshToken, clientID, secret string) (Tokens, error) {
	m, err := p.Metadata(ctx)
	if err != nil {
		return Tokens{}, err
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}
	if secret == "" {
		form.Set("client_id", clientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if secret != "" {
		// client_secret_basic: each part form-encoded first (RFC 6749 2.3.1).
		req.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(secret))
	}
	resp, err := p.cfg.HTTPClient.Do(req)
	if err != nil {
		return Tokens{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return Tokens{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		var oe struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		// RFC 6749 answers errors with 400, or 401 for client
		// authentication; anything else (a proxy's 502) is not the
		// authorization server speaking.
		if (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized) &&
			json.Unmarshal(body, &oe) == nil && oe.Error != "" {
			return Tokens{}, &TokenError{Status: resp.StatusCode, Code: oe.Error, Description: oe.Description}
		}
		return Tokens{}, fmt.Errorf("%w: the token endpoint answered %s", ErrUnavailable, resp.Status)
	}
	var t Tokens
	if err := json.Unmarshal(body, &t); err != nil {
		return Tokens{}, fmt.Errorf("%w: the token endpoint answered no JSON", ErrUnavailable)
	}
	if t.AccessToken == "" {
		return Tokens{}, errors.Join(ErrUnavailable, errors.New("the token endpoint returned no access_token"))
	}
	return t, nil
}
