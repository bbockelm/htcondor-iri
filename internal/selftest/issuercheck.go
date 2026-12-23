package selftest

import (
	"context"
	"slices"
	"strings"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/issuer"
)

// checkIssuer checks the off-host SciTokens issuer: a key for each
// configured algorithm, the published key set, and that the schedd
// accepted a token the issuer signed.
func checkIssuer(ctx context.Context, r *Report, e *Env) {
	const g = "issuer"
	cfg := e.Config
	if cfg.Topology != config.TopologyRemote {
		return
	}
	if cfg.GrantsFromHTCondorAPI() {
		r.Pass(g, "mode", "IRI_USER_CREDENTIALS = htcondor-api: the server runs no SciTokens issuer and acts for users with the IDTOKENs from their htcondor-api login grants")
		return
	}
	is := cfg.Issuer
	var published []string
	if e.IssuerKeys == nil {
		r.Skip(g, "keys", "the keystore was not opened")
	} else {
		keys, err := e.IssuerKeys(ctx)
		if err != nil {
			r.Fail(g, "keys", "run htcondor-iri issuer init, which creates the host's signing key and the keystore; "+
				"or run as the account that can read the keystore in IRI_STATE_DIR and this host's signing keys", "keystore: %v", err)
		} else {
			now := e.Now()
			for _, alg := range is.Algorithms() {
				var pub, sign int
				for _, k := range keys {
					if k.Algorithm != alg {
						continue
					}
					if k.Published(now) {
						pub++
						published = append(published, k.ID)
					}
					if k.Signing(now) {
						sign++
					}
				}
				role := "standby"
				if alg == is.Algorithm {
					role = "signing"
				}
				switch {
				case pub == 0:
					r.Fail(g, "keys", "start the server, or run `htcondor-iri issuer init`, to create it", "no %s key for the %s algorithm %s", "published", role, alg)
				case alg == is.Algorithm && sign == 0:
					r.Fail(g, "keys", "wait for the pending key to activate (IRI_ISSUER_KEY_LEAD), or `htcondor-iri issuer rotate -now`", "no %s key is active yet", alg)
				default:
					r.Pass(g, "keys", "%s (%s): %d published key(s)", alg, role, pub)
				}
			}
		}
	}

	discURL := is.URL + "/.well-known/openid-configuration"
	var disc struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if _, err := getJSON(ctx, e, e.PublicHTTP, discURL, &disc); err != nil {
		r.Fail(g, "jwks", "the server must serve "+discURL+" over HTTPS with a certificate the schedd's host trusts", "%s: %v", discURL, err)
	} else {
		var set struct {
			Keys []struct {
				Kid string `json:"kid"`
				Alg string `json:"alg"`
			} `json:"keys"`
		}
		switch _, err := getJSON(ctx, e, e.PublicHTTP, disc.JWKSURI, &set); {
		case disc.Issuer != is.URL:
			r.Fail(g, "jwks", "the server at IRI_ISSUER_URL is not this deployment's", "%s names issuer %q, not %q", discURL, disc.Issuer, is.URL)
		case err != nil:
			r.Fail(g, "jwks", "the key set must be served beside the discovery document", "%s: %v", disc.JWKSURI, err)
		default:
			var kids []string
			for _, k := range set.Keys {
				kids = append(kids, k.Kid)
			}
			var missing []string
			for _, id := range published {
				if !slices.Contains(kids, id) {
					missing = append(missing, id)
				}
			}
			if len(missing) > 0 {
				r.Warn(g, "jwks", "restart the server so it publishes the keystore's keys", "%s lacks key(s) %s from the keystore", disc.JWKSURI, strings.Join(missing, ", "))
			} else {
				r.Pass(g, "jwks", "%s publishes %d key(s)", disc.JWKSURI, len(set.Keys))
			}
		}
	}

	// The schedd ping above presented a token this issuer signed.
	mapLine := issuer.MapfileLine(is.URL)
	for _, res := range append(r.Find("schedd", "reachable"), r.Find("schedd", "identity")...) {
		if res.Status == Fail {
			r.Fail(g, "schedd-trust", "on the schedd's host: fetch "+discURL+" (curl) to test the key fetch and its CA, and check the CERTIFICATE_MAPFILE line `"+mapLine+"`",
				"the schedd did not accept a token from this issuer as %s: %s", cfg.ServiceUser, res.Reason)
			return
		}
	}
	if len(r.Find("schedd", "reachable")) > 0 {
		r.Pass(g, "schedd-trust", "the schedd fetched this issuer's keys and mapped its token (%s)", mapLine)
	}
}
