// Package keystore keeps the off-host SciTokens issuer's signing keys in a
// small SQLite database, sealed with the envelope scheme golang-htcondor
// uses for its own secrets.
//
// A random master key is stored only wrapped, once under each HTCondor
// signing key found in the server's SEC_PASSWORD_DIRECTORY (one master_keys
// row per signing key). Any one of those signing keys recovers the master,
// and a newly added signing key gets its own wrapping on the next open.
// Each issuer private key is sealed with AES-GCM under a key derived from
// the master with the label in SubkeyLabel.
//
// A master that none of the available signing keys opens is an error. It is
// never replaced: a new master would silently orphan every sealed key, and
// the likely cause (a wrong SEC_PASSWORD_DIRECTORY) is recoverable.
package keystore

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/collections/crypt"
	"github.com/go-jose/go-jose/v4"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"

	_ "modernc.org/sqlite" // database/sql driver "sqlite" (pure Go)
)

// SubkeyLabel is the HKDF label that derives the key sealing the issuer's
// private keys from the master.
const SubkeyLabel = "htcondor-iri scitokens issuer"

// FileName is the keystore's file name inside IRI_STATE_DIR.
const FileName = "issuer.db"

// Signing algorithms. scitokens-cpp verifies only these two.
const (
	ES256 = "ES256"
	RS256 = "RS256"
)

// ErrNoSigningKeys means no HTCondor signing key was available to wrap the
// master with.
var ErrNoSigningKeys = errors.New("keystore: no HTCondor signing key is readable in SEC_PASSWORD_DIRECTORY; " +
	"the issuer's keys cannot be sealed without one")

// ErrMasterUnopenable means the stored master is wrapped only under signing
// keys that are not available now.
var ErrMasterUnopenable = errors.New("keystore: the stored master key cannot be opened by any available signing key " +
	"(check SEC_PASSWORD_DIRECTORY)")

// Key is one issuer signing key.
type Key struct {
	// ID is the JWK "kid": the key's RFC 7638 thumbprint, base64url.
	ID string
	// Algorithm is ES256 or RS256.
	Algorithm string
	// Created is when the key was generated.
	Created time.Time
	// ActiveFrom is when the key starts signing. A key is published in
	// the JWKS before then, so verifiers that cache the key set have
	// fetched it by the time a token names it.
	ActiveFrom time.Time
	// RetireAt, when set, is when the key stops being published. A
	// retired key never signs.
	RetireAt time.Time
	// Signer is the private key.
	Signer crypto.Signer
}

// Public returns the key's public half as a JWK.
func (k Key) Public() jose.JSONWebKey {
	return jose.JSONWebKey{Key: k.Signer.Public(), KeyID: k.ID, Algorithm: k.Algorithm, Use: "sig"}
}

// Published reports whether the key belongs in the JWKS at t.
func (k Key) Published(t time.Time) bool {
	return k.RetireAt.IsZero() || t.Before(k.RetireAt)
}

// Signing reports whether the key may sign at t.
func (k Key) Signing(t time.Time) bool {
	return k.Published(t) && !t.Before(k.ActiveFrom)
}

// State is "pending", "active" or "retiring" at t (or "retired" once it is
// no longer published).
func (k Key) State(t time.Time) string {
	switch {
	case !k.Published(t):
		return "retired"
	case t.Before(k.ActiveFrom):
		return "pending"
	case !k.RetireAt.IsZero():
		return "retiring"
	default:
		return "active"
	}
}

// Store is an open keystore. It is safe for concurrent use; several
// processes (the server and the CLI) may open the same file.
type Store struct {
	db   *sql.DB
	aead *crypt.AEAD
	now  func() time.Time
}

// Options configures Open.
type Options struct {
	// KEKs are the key-encryption keys, normally SigningKEKs(cfg).
	KEKs []crypt.KEK
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// SigningKEKs reads the HTCondor signing keys in cfg's
// SEC_PASSWORD_DIRECTORY as key-encryption keys, sorted by name.
// htcondor.LoadSigningKeys skips keys this process cannot read.
func SigningKEKs(cfg *config.Config) ([]crypt.KEK, error) {
	if cfg == nil {
		return nil, nil
	}
	raw, err := htcondor.LoadSigningKeys(cfg)
	if err != nil {
		return nil, fmt.Errorf("loading HTCondor signing keys: %w", err)
	}
	keks := make([]crypt.KEK, 0, len(raw))
	for id, material := range raw {
		keks = append(keks, crypt.KEK{ID: id, Material: material})
	}
	slices.SortFunc(keks, func(a, b crypt.KEK) int { return strings.Compare(a.ID, b.ID) })
	return keks, nil
}

const schema = `
CREATE TABLE IF NOT EXISTS master_keys (
	key_id     TEXT    PRIMARY KEY,
	salt       BLOB    NOT NULL,
	nonce      BLOB    NOT NULL,
	wrapped    BLOB    NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS issuer_keys (
	kid         TEXT    PRIMARY KEY,
	alg         TEXT    NOT NULL,
	nonce       BLOB    NOT NULL,
	sealed      BLOB    NOT NULL,
	created_at  INTEGER NOT NULL,
	active_from INTEGER NOT NULL,
	retire_at   INTEGER
);
`

// Open opens (creating if needed) the keystore at path. It refuses to
// start without a signing key, and when the stored master cannot be
// opened by any of them.
func Open(ctx context.Context, path string, o Options) (*Store, error) {
	if len(o.KEKs) == 0 {
		return nil, ErrNoSigningKeys
	}
	if err := createPrivate(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, fmt.Errorf("keystore: opening %s: %w", path, err)
	}
	s := &Store{db: db, now: o.Now}
	if s.now == nil {
		s.now = time.Now
	}
	if err := s.setup(ctx, o.KEKs); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// createPrivate makes sure path exists with mode 0600 before SQLite
// creates it with the umask's mode.
func createPrivate(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("keystore: creating %s: %w", filepath.Dir(path), err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("keystore: %w", err)
	}
	return f.Close()
}

// dsn takes the write lock when a transaction begins (_txlock=immediate),
// so two processes setting up a fresh file cannot each mint a master, and
// waits up to 10 s for a lock another process holds.
func dsn(path string) string {
	u := url.URL{Scheme: "file", Path: path}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Set("_txlock", "immediate")
	u.RawQuery = q.Encode()
	return u.String()
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) setup(ctx context.Context, keks []crypt.KEK) error {
	var master []byte
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, schema); err != nil {
			return fmt.Errorf("keystore: creating tables: %w", err)
		}
		var err error
		master, err = openOrCreateMaster(ctx, tx, keks, s.now())
		return err
	})
	if err != nil {
		return err
	}
	sub, err := crypt.Subkey(master, SubkeyLabel)
	if err != nil {
		return fmt.Errorf("keystore: deriving the issuer key: %w", err)
	}
	if s.aead, err = crypt.NewAEAD(sub); err != nil {
		return fmt.Errorf("keystore: %w", err)
	}
	return nil
}

func (s *Store) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("keystore: beginning transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("keystore: committing: %w", err)
	}
	return nil
}

// openOrCreateMaster recovers the master, generating one only when no
// master_keys row exists, and wraps it under every KEK that has no row yet.
// It mirrors golang-htcondor's webapi/httpserver openOrCreateMasterIn.
func openOrCreateMaster(ctx context.Context, tx *sql.Tx, keks []crypt.KEK, now time.Time) ([]byte, error) {
	rows, err := loadMasterRows(ctx, tx)
	if err != nil {
		return nil, err
	}
	var master []byte
	if len(rows) == 0 {
		if master, err = crypt.NewMaster(); err != nil {
			return nil, fmt.Errorf("keystore: generating the master key: %w", err)
		}
	} else {
		master, err = crypt.OpenMaster(rows, keks)
		if errors.Is(err, crypt.ErrNoKey) {
			have := make([]string, len(rows))
			for i, r := range rows {
				have[i] = r.KeyID
			}
			return nil, fmt.Errorf("%w; it is wrapped under %s", ErrMasterUnopenable, strings.Join(have, ", "))
		}
		if err != nil {
			return nil, fmt.Errorf("keystore: opening the master key: %w", err)
		}
	}
	have := make(map[string]bool, len(rows))
	for _, r := range rows {
		have[r.KeyID] = true
	}
	for _, k := range keks {
		if have[k.ID] {
			continue
		}
		row, err := crypt.WrapMaster(master, k)
		if err != nil {
			return nil, fmt.Errorf("keystore: wrapping the master key under %q: %w", k.ID, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO master_keys (key_id, salt, nonce, wrapped, created_at) VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(key_id) DO NOTHING`,
			row.KeyID, row.Salt, row.Nonce, row.Wrapped, now.Unix()); err != nil {
			return nil, fmt.Errorf("keystore: saving the master key wrapping for %q: %w", row.KeyID, err)
		}
	}
	return master, nil
}

func loadMasterRows(ctx context.Context, tx *sql.Tx) ([]crypt.MasterKeyRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT key_id, salt, nonce, wrapped FROM master_keys ORDER BY key_id`)
	if err != nil {
		return nil, fmt.Errorf("keystore: reading master keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []crypt.MasterKeyRow
	for rows.Next() {
		var r crypt.MasterKeyRow
		if err := rows.Scan(&r.KeyID, &r.Salt, &r.Nonce, &r.Wrapped); err != nil {
			return nil, fmt.Errorf("keystore: reading a master key row: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("keystore: reading master keys: %w", err)
	}
	return out, nil
}

// Wrappings returns the names of the signing keys the master is wrapped
// under.
func (s *Store) Wrappings(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key_id FROM master_keys ORDER BY key_id`)
	if err != nil {
		return nil, fmt.Errorf("keystore: reading master keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Keys returns every stored key, unsealed, oldest first.
func (s *Store) Keys(ctx context.Context) ([]Key, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT kid, alg, nonce, sealed, created_at, active_from, retire_at FROM issuer_keys ORDER BY active_from, created_at, kid`)
	if err != nil {
		return nil, fmt.Errorf("keystore: reading issuer keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Key
	for rows.Next() {
		var (
			k                 Key
			nonce, sealed     []byte
			created, activeAt int64
			retire            sql.NullInt64
		)
		if err := rows.Scan(&k.ID, &k.Algorithm, &nonce, &sealed, &created, &activeAt, &retire); err != nil {
			return nil, fmt.Errorf("keystore: reading an issuer key: %w", err)
		}
		k.Created = time.Unix(created, 0)
		k.ActiveFrom = time.Unix(activeAt, 0)
		if retire.Valid {
			k.RetireAt = time.Unix(retire.Int64, 0)
		}
		if k.Signer, err = s.unseal(k.ID, k.Algorithm, nonce, sealed); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("keystore: reading issuer keys: %w", err)
	}
	return out, nil
}

func (s *Store) unseal(kid, alg string, nonce, sealed []byte) (crypto.Signer, error) {
	der, err := s.aead.Open(nonce, sealed)
	if err != nil {
		return nil, fmt.Errorf("keystore: unsealing issuer key %s: %w", kid, err)
	}
	priv, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("keystore: issuer key %s: %w", kid, err)
	}
	signer, ok := priv.(crypto.Signer)
	if !ok || algorithmOf(signer) != alg {
		return nil, fmt.Errorf("keystore: issuer key %s is not an %s key", kid, alg)
	}
	// The kid is the key's thumbprint; a row whose sealed key does not
	// match its kid is refused rather than published under that name.
	if id, err := thumbprint(signer); err != nil || id != kid {
		return nil, fmt.Errorf("keystore: issuer key %s does not match its id", kid)
	}
	return signer, nil
}

// Add generates a key with algorithm alg that starts signing at activeFrom.
func (s *Store) Add(ctx context.Context, alg string, activeFrom time.Time) (Key, error) {
	var k Key
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		k, err = s.insert(ctx, tx, alg, activeFrom)
		return err
	})
	return k, err
}

// Ensure generates a key that signs immediately when the store has none.
// created reports whether it generated one.
func (s *Store) Ensure(ctx context.Context, alg string) (created bool, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM issuer_keys`).Scan(&n); err != nil {
			return fmt.Errorf("keystore: counting issuer keys: %w", err)
		}
		if n > 0 {
			return nil
		}
		created = true
		_, err := s.insert(ctx, tx, alg, s.now())
		return err
	})
	return created, err
}

// Rotate generates a key that starts signing after lead, and schedules
// every key not already retiring to stop being published retain after the
// new key takes over. Keys already past their retirement are deleted.
func (s *Store) Rotate(ctx context.Context, alg string, lead, retain time.Duration) (Key, error) {
	now := s.now()
	activeFrom := now.Add(lead)
	var k Key
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if k, err = s.insert(ctx, tx, alg, activeFrom); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE issuer_keys SET retire_at = ? WHERE retire_at IS NULL AND kid != ?`,
			activeFrom.Add(retain).Unix(), k.ID); err != nil {
			return fmt.Errorf("keystore: scheduling retirement: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM issuer_keys WHERE retire_at IS NOT NULL AND retire_at <= ?`, now.Unix()); err != nil {
			return fmt.Errorf("keystore: deleting retired keys: %w", err)
		}
		return nil
	})
	return k, err
}

func (s *Store) insert(ctx context.Context, tx *sql.Tx, alg string, activeFrom time.Time) (Key, error) {
	signer, err := Generate(alg)
	if err != nil {
		return Key{}, err
	}
	kid, err := thumbprint(signer)
	if err != nil {
		return Key{}, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(signer)
	if err != nil {
		return Key{}, fmt.Errorf("keystore: encoding the new key: %w", err)
	}
	nonce, sealed, err := s.aead.Seal(der)
	if err != nil {
		return Key{}, fmt.Errorf("keystore: sealing the new key: %w", err)
	}
	now := s.now()
	k := Key{
		ID: kid, Algorithm: alg, Signer: signer,
		Created: time.Unix(now.Unix(), 0), ActiveFrom: time.Unix(activeFrom.Unix(), 0),
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO issuer_keys (kid, alg, nonce, sealed, created_at, active_from) VALUES (?, ?, ?, ?, ?, ?)`,
		kid, alg, nonce, sealed, k.Created.Unix(), k.ActiveFrom.Unix()); err != nil {
		return Key{}, fmt.Errorf("keystore: saving the new key: %w", err)
	}
	return k, nil
}

// Generate returns a new private key for alg.
func Generate(alg string) (crypto.Signer, error) {
	switch alg {
	case ES256:
		return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case RS256:
		return rsa.GenerateKey(rand.Reader, 2048)
	default:
		return nil, fmt.Errorf("keystore: algorithm %q is not ES256 or RS256", alg)
	}
}

func algorithmOf(s crypto.Signer) string {
	switch k := s.(type) {
	case *ecdsa.PrivateKey:
		if k.Curve == elliptic.P256() {
			return ES256
		}
	case *rsa.PrivateKey:
		return RS256
	}
	return ""
}

func thumbprint(s crypto.Signer) (string, error) {
	jwk := jose.JSONWebKey{Key: s.Public()}
	tp, err := jwk.Thumbprint(crypto.SHA256)
	if err != nil {
		return "", fmt.Errorf("keystore: key thumbprint: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(tp), nil
}
