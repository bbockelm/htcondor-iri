package jwtauth

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// TemporaryKey is a verification key added to a KeySource at run time, in
// memory only, for a bounded time: the public half of a test token's key
// pair. Tokens it signed verify as if the issuer had published the key.
type TemporaryKey struct {
	// Key's kid must start with TemporaryKeyIDPrefix.
	Key     jose.JSONWebKey
	Expires time.Time
	// Subject is the only "sub" a token the key signed may carry.
	Subject string
	// Note says who installed the key and why; it is logged.
	Note string
}

// TemporaryKeyIDPrefix starts every temporary key's kid, so one is never
// taken for, or installed in place of, a key the issuer publishes.
const TemporaryKeyIDPrefix = "iri-test-"

// Errors from AddTemporaryKey, RemoveTemporaryKey and Verify.
var (
	ErrTemporaryKeyInvalid = errors.New("temporary key is not a usable public signing key")
	ErrTemporaryKeyExists  = errors.New("a temporary key with this kid is already installed")
	ErrTemporaryKeyShadows = errors.New("the issuer publishes a key with this kid")
	ErrTemporaryKeyUnknown = errors.New("no temporary key with this kid is installed")
	// ErrTemporaryKeySubject: a token signed by a temporary key names
	// another subject than the key was installed for.
	ErrTemporaryKeySubject = errors.New("the token's subject is not the one its temporary key was installed for")
)

// MaxTemporaryKeys bounds the temporary keys one KeySource holds at once.
const MaxTemporaryKeys = 32

// temporaryKeys is a KeySource's set of temporary keys.
type temporaryKeys struct {
	mu   sync.Mutex
	keys map[string]*temporaryEntry // by kid
}

type temporaryEntry struct {
	TemporaryKey
	timer *time.Timer
}

// AddTemporaryKey adds a public key that verifies tokens until expires.
// The key must be an asymmetric public key with a kid that names no other
// temporary key. It is removed, and the removal logged, when it expires;
// a token it signed is refused from that moment even if the removal runs
// late.
func (s *KeySource) AddTemporaryKey(k TemporaryKey) error {
	pub := k.Key
	if !pub.IsPublic() {
		return fmt.Errorf("%w: it is a private key", ErrTemporaryKeyInvalid)
	}
	if pub.KeyID == "" || !pub.Valid() || !isAsymmetricKey(pub.Key) || (pub.Use != "" && pub.Use != "sig") {
		return ErrTemporaryKeyInvalid
	}
	if !strings.HasPrefix(pub.KeyID, TemporaryKeyIDPrefix) {
		return fmt.Errorf("%w: its kid must start with %q", ErrTemporaryKeyInvalid, TemporaryKeyIDPrefix)
	}
	if k.Subject == "" {
		return fmt.Errorf("%w: no subject", ErrTemporaryKeyInvalid)
	}
	if s.issuerHasKid(pub.KeyID) {
		return ErrTemporaryKeyShadows
	}
	now := s.cfg.Now()
	if !k.Expires.After(now) {
		return fmt.Errorf("%w: it has already expired", ErrTemporaryKeyInvalid)
	}
	t := &s.temp
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.keys == nil {
		t.keys = map[string]*temporaryEntry{}
	}
	t.pruneLocked(now)
	if _, dup := t.keys[pub.KeyID]; dup {
		return ErrTemporaryKeyExists
	}
	if len(t.keys) >= MaxTemporaryKeys {
		return fmt.Errorf("%w: %d temporary keys are already installed", ErrTemporaryKeyInvalid, len(t.keys))
	}
	e := &temporaryEntry{TemporaryKey: k}
	kid := pub.KeyID
	e.timer = time.AfterFunc(k.Expires.Sub(now), func() { s.expireTemporaryKey(kid, e) })
	t.keys[kid] = e
	s.cfg.Logger.Warn("jwtauth: temporary verification key installed; tokens it signed are accepted until it expires",
		"kid", kid, "alg", pub.Algorithm, "sub", k.Subject, "expires", k.Expires.UTC().Format(time.RFC3339), "note", k.Note)
	return nil
}

// RemoveTemporaryKey removes the temporary key kid before it expires.
func (s *KeySource) RemoveTemporaryKey(kid, why string) error {
	t := &s.temp
	t.mu.Lock()
	e, ok := t.keys[kid]
	if ok {
		e.timer.Stop()
		delete(t.keys, kid)
	}
	t.mu.Unlock()
	if !ok {
		return ErrTemporaryKeyUnknown
	}
	s.cfg.Logger.Info("jwtauth: temporary verification key removed", "kid", kid, "reason", why, "note", e.Note)
	return nil
}

// DropTemporaryKeys removes every temporary key and returns how many there
// were.
func (s *KeySource) DropTemporaryKeys(why string) int {
	t := &s.temp
	t.mu.Lock()
	dropped := t.keys
	t.keys = nil
	t.mu.Unlock()
	for kid, e := range dropped {
		e.timer.Stop()
		s.cfg.Logger.Info("jwtauth: temporary verification key removed", "kid", kid, "reason", why, "note", e.Note)
	}
	return len(dropped)
}

// issuerHasKid reports whether the cached issuer key set holds kid.
func (s *KeySource) issuerHasKid(kid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.keys {
		if k.KeyID == kid {
			return true
		}
	}
	return false
}

// expireTemporaryKey removes e when it is still the entry for kid.
func (s *KeySource) expireTemporaryKey(kid string, e *temporaryEntry) {
	t := &s.temp
	t.mu.Lock()
	cur, ok := t.keys[kid]
	if ok && cur == e {
		delete(t.keys, kid)
	}
	t.mu.Unlock()
	if ok && cur == e {
		s.cfg.Logger.Info("jwtauth: temporary verification key expired and removed", "kid", kid, "note", e.Note)
	}
}

// pruneLocked drops expired entries whose timers have not run yet.
func (t *temporaryKeys) pruneLocked(now time.Time) {
	for kid, e := range t.keys {
		if !now.Before(e.Expires) {
			e.timer.Stop()
			delete(t.keys, kid)
		}
	}
}

// TemporaryKeys lists the temporary keys that have not expired, by kid.
func (s *KeySource) TemporaryKeys() []TemporaryKey {
	now := s.cfg.Now()
	t := &s.temp
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []TemporaryKey
	for _, e := range t.keys {
		if now.Before(e.Expires) {
			out = append(out, e.TemporaryKey)
		}
	}
	slices.SortFunc(out, func(a, b TemporaryKey) int {
		switch {
		case a.Key.KeyID < b.Key.KeyID:
			return -1
		case a.Key.KeyID > b.Key.KeyID:
			return 1
		}
		return 0
	})
	return out
}

// temporaryCandidate returns the unexpired temporary key named kid when
// it can verify alg. A kid the issuer's cached key set also holds is the
// issuer's: the temporary key is not used.
func (s *KeySource) temporaryCandidate(kid, alg string) (TemporaryKey, bool) {
	if !strings.HasPrefix(kid, TemporaryKeyIDPrefix) || s.issuerHasKid(kid) {
		return TemporaryKey{}, false
	}
	now := s.cfg.Now()
	t := &s.temp
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.keys[kid]
	if !ok || !now.Before(e.Expires) {
		return TemporaryKey{}, false
	}
	k := e.Key
	if (k.Algorithm != "" && k.Algorithm != alg) || !keyFitsAlg(k.Key, alg) {
		return TemporaryKey{}, false
	}
	return e.TemporaryKey, true
}
