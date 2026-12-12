// Package keystore keeps the off-host SciTokens issuer's signing keys in a
// small JSON file, sealed with the envelope scheme golang-htcondor uses for
// its own secrets.
//
// A random master key is stored only wrapped, once under each HTCondor
// signing key found in the server's SEC_PASSWORD_DIRECTORY (one master_keys
// entry per signing key). Any one of those signing keys recovers the
// master, and a newly added signing key gets its own wrapping on the next
// open. Each issuer private key is sealed with AES-GCM under a key derived
// from the master with the label in SubkeyLabel.
//
// A master that none of the available signing keys opens is an error. It is
// never replaced: a new master would silently orphan every sealed key, and
// the likely cause (a wrong SEC_PASSWORD_DIRECTORY) is recoverable.
//
// Writers (the server creating its first key, the issuer CLI) hold an
// exclusive lock on a sibling ".lock" file, and replace the file by
// renaming a complete new copy over it, so a reader never sees a partial
// file and needs no lock.
package keystore

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/collections/crypt"
	"github.com/go-jose/go-jose/v4"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
)

// SubkeyLabel is the HKDF label that derives the key sealing the issuer's
// private keys from the master.
const SubkeyLabel = "htcondor-iri scitokens issuer"

// FileName is the keystore's file name inside IRI_STATE_DIR.
const FileName = "issuer.json"

// RS256 is the issuer's signing algorithm. scitokens-cpp verifies only
// RS256 and ES256; the issuer uses RSA rather than the P-256 curve.
const RS256 = "RS256"

// RSABits is the size of new issuer keys.
const RSABits = 3072

// minRSABits is the smallest stored key Keys accepts.
const minRSABits = 2048

// fileVersion is the format version this package reads and writes.
const fileVersion = 1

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
	// Algorithm is RS256.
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

// document is the file's content. Byte fields are base64 in JSON; times
// are whole seconds.
type document struct {
	Version    int         `json:"version"`
	MasterKeys []masterKey `json:"master_keys"`
	IssuerKeys []issuerKey `json:"issuer_keys"`
}

type masterKey struct {
	KeyID   string    `json:"key_id"`
	Salt    []byte    `json:"salt"`
	Nonce   []byte    `json:"nonce"`
	Wrapped []byte    `json:"wrapped"`
	Created time.Time `json:"created"`
}

type issuerKey struct {
	KID        string    `json:"kid"`
	Alg        string    `json:"alg"`
	Nonce      []byte    `json:"nonce"`
	Sealed     []byte    `json:"sealed"`
	Created    time.Time `json:"created"`
	ActiveFrom time.Time `json:"active_from"`
	RetireAt   time.Time `json:"retire_at,omitzero"`
}

// Store is an open keystore. It is safe for concurrent use; several
// processes (the server and the CLI) may open the same file.
type Store struct {
	path string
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

// Open opens (creating if needed) the keystore at path. It refuses to
// start without a signing key, and when the stored master cannot be
// opened by any of them.
func Open(_ context.Context, path string, o Options) (*Store, error) {
	if len(o.KEKs) == 0 {
		return nil, ErrNoSigningKeys
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("keystore: creating %s: %w", filepath.Dir(path), err)
	}
	s := &Store{path: path, now: o.Now}
	if s.now == nil {
		s.now = time.Now
	}
	var master []byte
	err := s.update(func(d *document) (bool, error) {
		var (
			changed bool
			err     error
		)
		master, changed, err = openOrCreateMaster(d, o.KEKs, s.now())
		return changed, err
	})
	if err != nil {
		return nil, err
	}
	sub, err := crypt.Subkey(master, SubkeyLabel)
	if err != nil {
		return nil, fmt.Errorf("keystore: deriving the issuer key: %w", err)
	}
	if s.aead, err = crypt.NewAEAD(sub); err != nil {
		return nil, fmt.Errorf("keystore: %w", err)
	}
	return s, nil
}

// Chown gives the keystore's directory, file and lock file to uid and gid,
// so a server that opened the keystore as root still reads it after it gives
// up root.
func (s *Store) Chown(uid, gid int) error {
	for _, p := range []string{filepath.Dir(s.path), s.path, s.path + ".lock"} {
		if err := os.Lchown(p, uid, gid); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("keystore: %w", err)
		}
	}
	return nil
}

// Close releases nothing; the store holds no open file between calls.
func (s *Store) Close() error { return nil }

// read returns the stored document, or an empty one when the file does not
// exist yet.
func (s *Store) read() (*document, error) {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return &document{Version: fileVersion}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("keystore: %w", err)
	}
	var d document
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("keystore: %s is not a keystore: %w", s.path, err)
	}
	if d.Version != fileVersion {
		return nil, fmt.Errorf("keystore: %s has format version %d; this server reads version %d", s.path, d.Version, fileVersion)
	}
	return &d, nil
}

// update runs fn on the stored document under the write lock, and saves
// the document when fn reports a change. Nothing is saved when fn fails.
func (s *Store) update(fn func(*document) (bool, error)) error {
	unlock, err := lockFile(s.path + ".lock")
	if err != nil {
		return fmt.Errorf("keystore: locking %s: %w", s.path, err)
	}
	defer unlock()
	d, err := s.read()
	if err != nil {
		return err
	}
	changed, err := fn(d)
	if err != nil || !changed {
		return err
	}
	return s.write(d)
}

// write replaces the file with d: a private temporary file in the same
// directory, flushed to disk, then renamed over the old one.
func (s *Store) write(d *document) error {
	raw, err := json.MarshalIndent(d, "", "\t")
	if err != nil {
		return fmt.Errorf("keystore: encoding: %w", err)
	}
	raw = append(raw, '\n')
	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(s.path)+".*")
	if err != nil {
		return fmt.Errorf("keystore: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("keystore: %w", err)
	}
	// Root (the issuer CLI) keeps the file with the account that owns it,
	// normally the server's service account.
	if err := keepOwner(tmp, s.path); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("keystore: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("keystore: writing %s: %w", tmp.Name(), err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("keystore: writing %s: %w", tmp.Name(), err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("keystore: writing %s: %w", tmp.Name(), err)
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		return fmt.Errorf("keystore: %w", err)
	}
	// Make the rename itself durable.
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}

// openOrCreateMaster recovers the master, generating one only when no
// master_keys entry exists, and wraps it under every KEK that has no entry
// yet. It mirrors golang-htcondor's webapi/httpserver openOrCreateMasterIn.
func openOrCreateMaster(d *document, keks []crypt.KEK, now time.Time) (master []byte, changed bool, err error) {
	rows := make([]crypt.MasterKeyRow, len(d.MasterKeys))
	for i, m := range d.MasterKeys {
		rows[i] = crypt.MasterKeyRow{KeyID: m.KeyID, Salt: m.Salt, Nonce: m.Nonce, Wrapped: m.Wrapped}
	}
	if len(rows) == 0 {
		if master, err = crypt.NewMaster(); err != nil {
			return nil, false, fmt.Errorf("keystore: generating the master key: %w", err)
		}
	} else {
		master, err = crypt.OpenMaster(rows, keks)
		if errors.Is(err, crypt.ErrNoKey) {
			have := make([]string, len(rows))
			for i, r := range rows {
				have[i] = r.KeyID
			}
			return nil, false, fmt.Errorf("%w; it is wrapped under %s", ErrMasterUnopenable, strings.Join(have, ", "))
		}
		if err != nil {
			return nil, false, fmt.Errorf("keystore: opening the master key: %w", err)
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
			return nil, false, fmt.Errorf("keystore: wrapping the master key under %q: %w", k.ID, err)
		}
		d.MasterKeys = append(d.MasterKeys, masterKey{
			KeyID: row.KeyID, Salt: row.Salt, Nonce: row.Nonce, Wrapped: row.Wrapped,
			Created: seconds(now),
		})
		have[k.ID] = true
		changed = true
	}
	slices.SortFunc(d.MasterKeys, func(a, b masterKey) int { return strings.Compare(a.KeyID, b.KeyID) })
	return master, changed, nil
}

// Wrappings returns the names of the signing keys the master is wrapped
// under.
func (s *Store) Wrappings(context.Context) ([]string, error) {
	d, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(d.MasterKeys))
	for _, m := range d.MasterKeys {
		out = append(out, m.KeyID)
	}
	slices.Sort(out)
	return out, nil
}

// Keys returns every stored key, unsealed, oldest first.
func (s *Store) Keys(context.Context) ([]Key, error) {
	d, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]Key, 0, len(d.IssuerKeys))
	for _, e := range d.IssuerKeys {
		k := Key{
			ID: e.KID, Algorithm: e.Alg,
			Created: seconds(e.Created), ActiveFrom: seconds(e.ActiveFrom),
		}
		if !e.RetireAt.IsZero() {
			k.RetireAt = seconds(e.RetireAt)
		}
		if k.Signer, err = s.unseal(e.KID, e.Alg, e.Nonce, e.Sealed); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	slices.SortStableFunc(out, func(a, b Key) int {
		if c := a.ActiveFrom.Compare(b.ActiveFrom); c != 0 {
			return c
		}
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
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
	if !ok || alg != RS256 || algorithmOf(signer) != alg {
		return nil, fmt.Errorf("keystore: issuer key %s is not an %s key of at least %d bits", kid, RS256, minRSABits)
	}
	// The kid is the key's thumbprint; an entry whose sealed key does not
	// match its kid is refused rather than published under that name.
	if id, err := thumbprint(signer); err != nil || id != kid {
		return nil, fmt.Errorf("keystore: issuer key %s does not match its id", kid)
	}
	return signer, nil
}

// Add generates a key that starts signing at activeFrom.
func (s *Store) Add(_ context.Context, activeFrom time.Time) (Key, error) {
	var k Key
	err := s.update(func(d *document) (bool, error) {
		var err error
		k, err = s.insert(d, activeFrom)
		return err == nil, err
	})
	return k, err
}

// Ensure generates a key that signs immediately when the store has none.
// created reports whether it generated one.
func (s *Store) Ensure(context.Context) (created bool, err error) {
	err = s.update(func(d *document) (bool, error) {
		if len(d.IssuerKeys) > 0 {
			return false, nil
		}
		created = true
		_, err := s.insert(d, s.now())
		return err == nil, err
	})
	return created, err
}

// Rotate generates a key that starts signing after lead, and schedules
// every key not already retiring to stop being published retain after the
// new key takes over. Keys already past their retirement are deleted.
func (s *Store) Rotate(_ context.Context, lead, retain time.Duration) (Key, error) {
	now := s.now()
	activeFrom := now.Add(lead)
	var k Key
	err := s.update(func(d *document) (bool, error) {
		var err error
		if k, err = s.insert(d, activeFrom); err != nil {
			return false, err
		}
		retireAt := seconds(activeFrom.Add(retain))
		kept := d.IssuerKeys[:0]
		for _, e := range d.IssuerKeys {
			if e.KID != k.ID && e.RetireAt.IsZero() {
				e.RetireAt = retireAt
			}
			if !e.RetireAt.IsZero() && !seconds(now).Before(e.RetireAt) {
				continue
			}
			kept = append(kept, e)
		}
		d.IssuerKeys = kept
		return true, nil
	})
	return k, err
}

// insert generates a key and appends it, sealed, to d.
func (s *Store) insert(d *document, activeFrom time.Time) (Key, error) {
	signer, err := Generate()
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
	k := Key{
		ID: kid, Algorithm: RS256, Signer: signer,
		Created: seconds(s.now()), ActiveFrom: seconds(activeFrom),
	}
	d.IssuerKeys = append(d.IssuerKeys, issuerKey{
		KID: kid, Alg: RS256, Nonce: nonce, Sealed: sealed,
		Created: k.Created, ActiveFrom: k.ActiveFrom,
	})
	return k, nil
}

// Generate returns a new RSABits-bit RSA private key.
func Generate() (crypto.Signer, error) {
	return rsa.GenerateKey(rand.Reader, RSABits)
}

func algorithmOf(s crypto.Signer) string {
	if k, ok := s.(*rsa.PrivateKey); ok && k.N.BitLen() >= minRSABits {
		return RS256
	}
	return ""
}

// seconds is t truncated to whole seconds, in UTC.
func seconds(t time.Time) time.Time {
	return time.Unix(t.Unix(), 0).UTC()
}

func thumbprint(s crypto.Signer) (string, error) {
	jwk := jose.JSONWebKey{Key: s.Public()}
	tp, err := jwk.Thumbprint(crypto.SHA256)
	if err != nil {
		return "", fmt.Errorf("keystore: key thumbprint: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(tp), nil
}
