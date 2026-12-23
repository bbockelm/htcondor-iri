// Package grant keeps the OAuth2 grants users give the server when they
// log in to the web interface through htcondor-api (IRI_USER_CREDENTIALS =
// htcondor-api), and turns each into the user's HTCondor IDTOKEN.
//
// The login asks htcondor-api for offline_access and htcondor:idtoken: its
// access tokens are then IDTOKENs signed with the schedd host's pool key,
// for the user, and a refresh token renews them. The refresh token is kept
// in htcondordb beside the identity links (identity.Table), sealed under a
// key derived from the server's keystore master (keystore.Store.Sealer),
// one ad per local user. Access tokens are kept in memory only.
//
// htcondor-api rotates the refresh token at every refresh and ends the
// whole grant when an old one is used again, so refreshes are serialized
// per user and the rotated token is stored before the access token is
// used. One server process refreshes a deployment's grants.
package grant

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/identity"
)

// Table is the htcondordb table grants are kept in: the identity links'
// table, which only the server's identity writes.
const Table = identity.Table

// SealerLabel is the keystore label of the key that seals refresh tokens.
const SealerLabel = "htcondor-iri login grants"

// ClassAd attributes of a grant's ad. None is an identity link's Issuer or
// Subject, so the links' lookups never match a grant.
const (
	adType          = "IriLoginGrant"
	attrMyType      = "MyType"
	attrUser        = "GrantUser"
	attrIssuer      = "GrantIssuer"
	attrNonce       = "GrantNonce"
	attrSealed      = "GrantSealed"
	attrGrantedAt   = "GrantedAt"
	attrRefreshedAt = "GrantRefreshedAt"
)

// keyPrefix starts a grant's key. A link's key, "<issuer> <subject>",
// always holds a space and a grant's never does.
const keyPrefix = "login-grant/"

// DB is the part of htcondordb the store uses; store.Mirror and
// store.Memory implement it.
type DB interface {
	Query(ctx context.Context, table, constraint string, limit int) ([]string, error)
	ReplaceIf(ctx context.Context, table, key string, match func(old string, exists bool) bool, text string) (bool, error)
	DeleteIf(ctx context.Context, table, key string, match func(old string) bool) (bool, error)
}

// Sealer seals and opens secrets; *crypt.AEAD implements it.
type Sealer interface {
	Seal(plaintext []byte) (nonce, ciphertext []byte, err error)
	Open(nonce, ciphertext []byte) ([]byte, error)
}

// Grant is one user's stored grant.
type Grant struct {
	// User is the local account.
	User string
	// Issuer is htcondor-api's issuer, which issued the refresh token.
	Issuer string
	// RefreshToken renews the grant's access token.
	RefreshToken string
	// GrantedAt is when the user consented; RefreshedAt when the refresh
	// token last rotated.
	GrantedAt, RefreshedAt time.Time
}

// ErrStoreUnavailable means htcondordb cannot be read or written now.
var ErrStoreUnavailable = errors.New("the stored grants cannot be read now")

// errChanged means the stored grant is no longer the one expected.
var errChanged = errors.New("the stored grant changed")

// Store reads and writes grants. It is safe for concurrent use.
type Store struct {
	db     DB
	sealer Sealer
}

// NewStore returns a Store over db, sealing with sealer.
func NewStore(db DB, sealer Sealer) *Store {
	return &Store{db: db, sealer: sealer}
}

func key(user string) string { return keyPrefix + user }

// secret is what the sealed attribute holds. The user and issuer are
// sealed with the token, so a sealed value copied to another user's ad
// does not open there.
type secret struct {
	User    string `json:"u"`
	Issuer  string `json:"i"`
	Refresh string `json:"r"`
}

func (s *Store) encode(g Grant) (string, error) {
	plain, err := json.Marshal(secret{User: g.User, Issuer: g.Issuer, Refresh: g.RefreshToken})
	if err != nil {
		return "", err
	}
	nonce, sealed, err := s.sealer.Seal(plain)
	if err != nil {
		return "", fmt.Errorf("sealing the grant: %w", err)
	}
	ad := classad.New()
	ad.InsertAttrString(attrMyType, adType)
	ad.InsertAttrString(attrUser, g.User)
	ad.InsertAttrString(attrIssuer, g.Issuer)
	ad.InsertAttrString(attrNonce, base64.StdEncoding.EncodeToString(nonce))
	ad.InsertAttrString(attrSealed, base64.StdEncoding.EncodeToString(sealed))
	ad.InsertAttr(attrGrantedAt, g.GrantedAt.Unix())
	ad.InsertAttr(attrRefreshedAt, g.RefreshedAt.Unix())
	return ad.MarshalOld(), nil
}

func (s *Store) decode(text string) (Grant, error) {
	var ad *classad.ClassAd
	var err error
	if t := strings.TrimSpace(text); strings.HasPrefix(t, "[") {
		ad, err = classad.Parse(t)
	} else {
		ad, err = classad.ParseOld(text)
	}
	if err != nil {
		return Grant{}, err
	}
	str := func(a string) string { v, _ := ad.EvaluateAttrString(a); return v }
	at := func(a string) time.Time {
		n, ok := ad.EvaluateAttrInt(a)
		if !ok || n <= 0 {
			return time.Time{}
		}
		return time.Unix(n, 0).UTC()
	}
	if str(attrMyType) != adType {
		return Grant{}, errors.New("not a grant")
	}
	nonce, err1 := base64.StdEncoding.DecodeString(str(attrNonce))
	sealed, err2 := base64.StdEncoding.DecodeString(str(attrSealed))
	if err1 != nil || err2 != nil {
		return Grant{}, errors.New("a grant whose sealed token is not base64")
	}
	plain, err := s.sealer.Open(nonce, sealed)
	if err != nil {
		return Grant{}, fmt.Errorf("the grant's token does not open: %w", err)
	}
	var sec secret
	if err := json.Unmarshal(plain, &sec); err != nil {
		return Grant{}, err
	}
	g := Grant{User: str(attrUser), Issuer: str(attrIssuer), RefreshToken: sec.Refresh,
		GrantedAt: at(attrGrantedAt), RefreshedAt: at(attrRefreshedAt)}
	if sec.User != g.User || sec.Issuer != g.Issuer || g.User == "" || g.RefreshToken == "" {
		return Grant{}, errors.New("a grant whose sealed token belongs to another user or issuer")
	}
	return g, nil
}

// read returns user's stored grant and its ad's text. A stored ad that
// does not open (sealed under another master) is no grant.
func (s *Store) read(ctx context.Context, user string) (Grant, string, bool, error) {
	rows, err := s.db.Query(ctx, Table, fmt.Sprintf("%s =?= %s && %s =?= %s",
		attrMyType, classad.Quote(adType), attrUser, classad.Quote(user)), 2)
	if err != nil {
		return Grant{}, "", false, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}
	for _, r := range rows {
		if g, err := s.decode(r); err == nil && g.User == user {
			return g, r, true, nil
		}
	}
	return Grant{}, "", false, nil
}

// Get returns user's grant.
func (s *Store) Get(ctx context.Context, user string) (Grant, bool, error) {
	g, _, ok, err := s.read(ctx, user)
	return g, ok, err
}

// putAttempts bounds the retries of a write that met a concurrent one.
const putAttempts = 5

// Put stores g as its user's grant, replacing any other, and returns the
// grant it replaced.
func (s *Store) Put(ctx context.Context, g Grant) (Grant, bool, error) {
	text, err := s.encode(g)
	if err != nil {
		return Grant{}, false, err
	}
	for range putAttempts {
		old, oldText, exists, err := s.read(ctx, g.User)
		if err != nil {
			return Grant{}, false, err
		}
		wrote, err := s.db.ReplaceIf(ctx, Table, key(g.User), func(cur string, curExists bool) bool {
			if !exists {
				// Nothing that opens was there; whatever is (an ad
				// sealed under another master) is replaced.
				return !curExists || s.undecodable(cur)
			}
			return curExists && cur == oldText
		}, text)
		if err != nil {
			return Grant{}, false, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
		}
		if wrote {
			return old, exists, nil
		}
	}
	return Grant{}, false, fmt.Errorf("%w: the grant was changed concurrently too many times", ErrStoreUnavailable)
}

func (s *Store) undecodable(text string) bool {
	_, err := s.decode(text)
	return err != nil
}

// Rotate replaces user's refresh token old with next, only while the
// stored grant still holds old; errChanged when it no longer does (a newer
// login replaced it, or it was deleted).
func (s *Store) Rotate(ctx context.Context, user, old, next string, at time.Time) error {
	cur, curText, exists, err := s.read(ctx, user)
	if err != nil {
		return err
	}
	if !exists || cur.RefreshToken != old {
		return errChanged
	}
	upd := cur
	upd.RefreshToken, upd.RefreshedAt = next, at
	text, err := s.encode(upd)
	if err != nil {
		return err
	}
	wrote, err := s.db.ReplaceIf(ctx, Table, key(user), func(t string, ok bool) bool { return ok && t == curText }, text)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}
	if !wrote {
		return errChanged
	}
	return nil
}

// Delete removes user's grant while it still holds refresh; false when
// it no longer does.
func (s *Store) Delete(ctx context.Context, user, refresh string) (bool, error) {
	removed, err := s.db.DeleteIf(ctx, Table, key(user), func(text string) bool {
		g, err := s.decode(text)
		return err == nil && g.User == user && g.RefreshToken == refresh
	})
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}
	return removed, nil
}
