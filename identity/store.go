package identity

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

// DB is the part of htcondordb the store uses; store.Mirror and
// store.Memory implement it.
type DB interface {
	// Query returns the ads of table matching constraint, at most limit
	// (0: all). A table that does not exist yet has no rows.
	Query(ctx context.Context, table, constraint string, limit int) ([]string, error)
	// Write stores puts and removes deletes in one transaction on table.
	Write(ctx context.Context, table string, puts map[string]string, deletes []string) error
	// ReplaceIf writes text under key in one transaction when match
	// accepts the ad stored there now; a concurrent change to key makes
	// it write nothing and answer false.
	ReplaceIf(ctx context.Context, table, key string, match func(old string, exists bool) bool, text string) (bool, error)
	// DeleteIf removes the ad under key in one transaction when match
	// accepts it; false when it removed nothing.
	DeleteIf(ctx context.Context, table, key string, match func(old string) bool) (bool, error)
}

// Errors.
var (
	// ErrUnavailable: htcondordb cannot be read or written now.
	ErrUnavailable = errors.New("the identity links cannot be read now")
	// ErrTaken: the identity is linked to another account.
	ErrTaken = errors.New("the identity is linked to another account")
	// ErrNotFound: no such link.
	ErrNotFound = errors.New("no such link")
)

// DefaultCacheTTL is IRI_LINK_CACHE_TTL's default.
const DefaultCacheTTL = 30 * time.Second

// maxCache bounds the lookup cache; a full cache is emptied.
const maxCache = 10000

// maxRows bounds one table read.
const maxRows = 100000

// putAttempts bounds the retries of a write that met a concurrent one.
const putAttempts = 5

// Store reads and writes the links table. Lookups are cached for its TTL
// in this process; its own writes drop their entries. It is safe for
// concurrent use.
type Store struct {
	db  DB
	ttl time.Duration
	now func() time.Time

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	link Link
	ok   bool
	at   time.Time
}

// NewStore returns a Store over db. ttl 0 is DefaultCacheTTL; negative
// caches nothing. now nil is time.Now.
func NewStore(db DB, ttl time.Duration, now func() time.Time) *Store {
	if ttl == 0 {
		ttl = DefaultCacheTTL
	}
	if now == nil {
		now = time.Now
	}
	return &Store{db: db, ttl: ttl, now: now, cache: map[string]cached{}}
}

func unavailable(err error) error { return fmt.Errorf("%w: %w", ErrUnavailable, err) }

func quote(s string) string { return classad.Quote(s) }

// Lookup returns the link of (issuer, subject), compared exactly.
func (s *Store) Lookup(ctx context.Context, issuer, subject string) (Link, bool, error) {
	key := Key(issuer, subject)
	now := s.now()
	s.mu.Lock()
	c, hit := s.cache[key]
	s.mu.Unlock()
	if hit && s.ttl > 0 && now.Sub(c.at) < s.ttl {
		return c.link, c.ok, nil
	}
	l, ok, err := s.read(ctx, issuer, subject)
	if err != nil {
		return Link{}, false, err
	}
	if s.ttl > 0 {
		s.mu.Lock()
		if len(s.cache) >= maxCache {
			clear(s.cache)
		}
		s.cache[key] = cached{link: l, ok: ok, at: now}
		s.mu.Unlock()
	}
	return l, ok, nil
}

// read reads the link of (issuer, subject) from the table.
func (s *Store) read(ctx context.Context, issuer, subject string) (Link, bool, error) {
	rows, err := s.db.Query(ctx, Table, fmt.Sprintf("%s =?= %s && %s =?= %s", attrIssuer, quote(issuer), attrSubject, quote(subject)), 2)
	if err != nil {
		return Link{}, false, unavailable(err)
	}
	for _, r := range rows {
		l, err := decode(r)
		if err == nil && l.Issuer == issuer && l.Subject == subject {
			return l, true, nil
		}
	}
	return Link{}, false, nil
}

// forget drops key from the cache.
func (s *Store) forget(key string) {
	s.mu.Lock()
	delete(s.cache, key)
	s.mu.Unlock()
}

// Get returns the link with id.
func (s *Store) Get(ctx context.Context, id string) (Link, error) {
	if id == "" {
		return Link{}, ErrNotFound
	}
	rows, err := s.db.Query(ctx, Table, fmt.Sprintf("%s =?= %s", attrLinkID, quote(id)), 2)
	if err != nil {
		return Link{}, unavailable(err)
	}
	for _, r := range rows {
		if l, err := decode(r); err == nil && l.ID == id {
			return l, nil
		}
	}
	return Link{}, ErrNotFound
}

// Filter narrows List; empty fields match everything.
type Filter struct {
	User   string
	Issuer string
	Via    string
}

// List returns the links matching f, by account, then issuer, then
// subject.
func (s *Store) List(ctx context.Context, f Filter) ([]Link, error) {
	var conds []string
	add := func(attr, v string) {
		if v != "" {
			conds = append(conds, fmt.Sprintf("%s =?= %s", attr, quote(v)))
		}
	}
	add(attrMyType, adType)
	add(attrUser, f.User)
	add(attrIssuer, f.Issuer)
	add(attrVia, f.Via)
	rows, err := s.db.Query(ctx, Table, strings.Join(conds, " && "), maxRows)
	if err != nil {
		return nil, unavailable(err)
	}
	out := make([]Link, 0, len(rows))
	for _, r := range rows {
		l, err := decode(r)
		if err != nil {
			continue
		}
		if (f.User != "" && l.User != f.User) || (f.Issuer != "" && l.Issuer != f.Issuer) || (f.Via != "" && l.Via != f.Via) {
			continue
		}
		out = append(out, l)
	}
	slices.SortFunc(out, func(a, b Link) int {
		return strings.Compare(a.User+"\x00"+a.Issuer+"\x00"+a.Subject, b.User+"\x00"+b.Issuer+"\x00"+b.Subject)
	})
	return out, nil
}

// Put writes l under its key, first link wins: when the key holds no
// link, l is created (with a new ID); when it holds a link to the same
// account, that link is refreshed (its ID and LinkedAt are kept, the
// rest is l's; a provisioned link keeps everything but VerifiedAt); when it holds a link to another account nothing is
// written and the error is ErrTaken. The check and the write are one
// transaction,
// so of two processes linking one identity to different accounts only
// one succeeds. It returns the stored link and whether it was new.
func (s *Store) Put(ctx context.Context, l Link) (Link, bool, error) {
	key := l.Key()
	defer s.forget(key)
	for range putAttempts {
		rows, err := s.db.Query(ctx, Table, fmt.Sprintf("%s =?= %s && %s =?= %s", attrIssuer, quote(l.Issuer), attrSubject, quote(l.Subject)), 2)
		if err != nil {
			return Link{}, false, unavailable(err)
		}
		var oldText string
		var old Link
		exists := false
		for _, r := range rows {
			if o, err := decode(r); err == nil && o.Issuer == l.Issuer && o.Subject == l.Subject {
				oldText, old, exists = r, o, true
				break
			}
		}
		next := l
		if exists {
			if old.User != l.User {
				return old, false, ErrTaken
			}
			next.ID, next.LinkedAt = old.ID, old.LinkedAt
			if old.Via == ViaProvisioned && l.Via != ViaProvisioned {
				// A provisioned link stays under the provisioning
				// system's control: a user's or an administrator's
				// proof of it refreshes only when it was proved.
				verified := next.VerifiedAt
				next = old
				next.VerifiedAt = verified
			}
		} else {
			next.ID = newID()
		}
		wrote, err := s.db.ReplaceIf(ctx, Table, key, func(cur string, curExists bool) bool {
			if !exists {
				return !curExists
			}
			if !curExists {
				return false
			}
			c, err := decode(cur)
			return err == nil && sameLink(c, old) && cur != "" && oldText != ""
		}, encode(next))
		if err != nil {
			return Link{}, false, unavailable(err)
		}
		if wrote {
			return next, !exists, nil
		}
		// Another write reached the key first: read it again.
	}
	return Link{}, false, unavailable(errors.New("the link was changed concurrently too many times"))
}

// sameLink reports whether a and b are the same stored row.
func sameLink(a, b Link) bool {
	return a.ID == b.ID && a.User == b.User && a.VerifiedAt.Equal(b.VerifiedAt) && a.Via == b.Via
}

// Delete removes l: the row under l's key, only while it is still the
// link l names (its LinkId). A row another write replaced since is kept,
// and the error is ErrNotFound.
func (s *Store) Delete(ctx context.Context, l Link) error {
	key := l.Key()
	defer s.forget(key)
	removed, err := s.db.DeleteIf(ctx, Table, key, func(old string) bool {
		o, err := decode(old)
		return err == nil && o.ID == l.ID
	})
	if err != nil {
		return unavailable(err)
	}
	if !removed {
		return ErrNotFound
	}
	return nil
}

// Forget drops every cached lookup (a reconfig, or a test).
func (s *Store) Forget() {
	s.mu.Lock()
	clear(s.cache)
	s.mu.Unlock()
}

// LinkedUser returns the account (issuer, subject) is linked to.
func (s *Store) LinkedUser(ctx context.Context, issuer, subject string) (string, bool, error) {
	l, ok, err := s.Lookup(ctx, issuer, subject)
	if err != nil || !ok {
		return "", false, err
	}
	return l.User, true, nil
}
