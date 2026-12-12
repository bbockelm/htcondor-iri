package issuer

import (
	"encoding/json"
	"net/http"
	"strings"
)

// Metadata is the issuer's discovery document. Only jwks_uri is read by
// the SciTokens library; the rest names what the tokens are.
type Metadata struct {
	Issuer                           string   `json:"issuer"`
	JWKSURI                          string   `json:"jwks_uri"`
	ScopesSupported                  []string `json:"scopes_supported"`
	ClaimsSupported                  []string `json:"claims_supported"`
	IDTokenSigningAlgValuesSupported []string `json:"id_token_signing_alg_values_supported"`
	ResponseTypesSupported           []string `json:"response_types_supported"`
	SubjectTypesSupported            []string `json:"subject_types_supported"`
}

// JWKSURL returns the URL the key set is served at.
func (i *Issuer) JWKSURL() string { return i.o.URL + "/jwks" }

// Metadata returns the discovery document.
func (i *Issuer) Metadata() Metadata {
	return Metadata{
		Issuer:                           i.o.URL,
		JWKSURI:                          i.JWKSURL(),
		ScopesSupported:                  strings.Fields(UserScope),
		ClaimsSupported:                  []string{"iss", "sub", "aud", "exp", "nbf", "iat", "jti", "scope", "ver"},
		IDTokenSigningAlgValuesSupported: []string{"ES256", "RS256"},
		ResponseTypesSupported:           []string{"token"},
		SubjectTypesSupported:            []string{"public"},
	}
}

// Paths returns the URL paths Mount serves.
func (i *Issuer) Paths() []string {
	return []string{
		i.path + "/.well-known/openid-configuration",
		"/.well-known/oauth-authorization-server" + i.path,
		i.path + "/jwks",
	}
}

// Mount returns a handler that serves the issuer's metadata and key set
// at Paths and passes every other request to next.
func (i *Issuer) Mount(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	meta := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, i.Metadata(), "max-age=3600")
	})
	p := i.Paths()
	mux.Handle("GET "+p[0], meta)
	mux.Handle("GET "+p[1], meta)
	mux.HandleFunc("GET "+p[2], func(w http.ResponseWriter, r *http.Request) {
		set, err := i.JWKS(r.Context())
		if err != nil {
			http.Error(w, "the issuer's keys are unavailable", http.StatusServiceUnavailable)
			return
		}
		// Short, so a rotated-in key is seen well before it signs.
		writeJSON(w, http.StatusOK, set, "max-age=300")
	})
	mux.Handle("/", next)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any, cacheControl string) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		http.Error(w, "encoding failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", cacheControl)
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}
