// Package directory answers whether a local account may act: the account
// directory (the schedd's user records, or the AP's SCIM directory) and
// the per-request suspension check over it.
package directory

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// Record is what a directory says about one account.
type Record struct {
	// Present: the directory has a record of the account.
	Present bool
	// Disabled: the record says the account is disabled.
	Disabled bool
	// Reason is the record's DisableReason.
	Reason string
}

// Backend is an account directory.
type Backend interface {
	// Name names the directory for logs ("schedd", "scim").
	Name() string
	// Bulk reports whether Disabled lists every disabled account; when
	// false, accounts are looked up one at a time.
	Bulk() bool
	// Disabled returns every disabled account with its reason.
	Disabled(ctx context.Context) (map[string]string, error)
	// Lookup returns the record of user.
	Lookup(ctx context.Context, user string) (Record, error)
}

// Errors.
var (
	// ErrUnavailable: the account's standing cannot be confirmed (the
	// directory has not answered within the staleness bound).
	ErrUnavailable = errors.New("the account's standing cannot be confirmed now")
	// ErrSuspended: the account is suspended.
	ErrSuspended = errors.New("the account is suspended")
)

// SuspendedError is a suspended account, with the record's reason.
type SuspendedError struct {
	User, Reason string
	// Absent: refused because the directory has no record of the
	// account (IRI_ACCOUNT_DIRECTORY_REQUIRED).
	Absent bool
}

func (e *SuspendedError) Error() string {
	if e.Absent {
		return fmt.Sprintf("the account %s has no record in the account directory", e.User)
	}
	if e.Reason == "" {
		return fmt.Sprintf("the account %s is suspended", e.User)
	}
	return fmt.Sprintf("the account %s is suspended: %s", e.User, e.Reason)
}

func (e *SuspendedError) Unwrap() error { return ErrSuspended }

// Defaults.
const (
	DefaultTTL      = 30 * time.Second
	DefaultMaxStale = 120 * time.Second
	// StartWait is how long Start waits for the first answer.
	StartWait = 5 * time.Second
	// refusalEvery bounds the refusal records of one account.
	refusalEvery = time.Minute
	// idleAfter drops an account looked up one at a time that no request
	// asked about for this long.
	idleAfter = time.Hour
	// maxAccounts bounds the per-account cache.
	maxAccounts = 100000
	// requestRefresh bounds a read of the directory a request waits for.
	requestRefresh = 5 * time.Second
)

// Change is an account becoming suspended or active again, seen by the
// checker.
type Change struct {
	User      string
	Suspended bool
	Reason    string
	// Initial: seen at the first answer after start, not a change.
	Initial bool
}

// Options configures a Checker.
type Options struct {
	Backend Backend
	// TTL is how long an answer is used (default DefaultTTL).
	TTL time.Duration
	// MaxStale is how long an answer is used while the directory cannot
	// be reached (default DefaultMaxStale).
	MaxStale time.Duration
	// Required refuses an account the directory has no record of.
	Required bool
	// OnChange is called, outside any lock, for each account the checker
	// sees become suspended or active.
	OnChange func(Change)
	Now      func() time.Time
	Logger   *slog.Logger
}

// Checker answers whether accounts may act, from answers cached for TTL
// and refreshed in the background. It fails closed: past MaxStale
// without an answer, and before the first one, Check returns
// ErrUnavailable. It is safe for concurrent use.
type Checker struct {
	o     Options
	group singleflight.Group

	mu sync.Mutex
	// Bulk mode: every disabled account, as of bulkAt (zero: never read).
	disabled map[string]string
	bulkAt   time.Time
	// Per-account answers (non-bulk backends; presence when Required).
	accounts map[string]*entry
	refused  map[string]time.Time
}

type entry struct {
	rec   Record
	at    time.Time // zero: never answered
	asked time.Time // last request about the account
}

// New returns a Checker; Start begins its refreshes.
func New(o Options) (*Checker, error) {
	if o.Backend == nil {
		return nil, errors.New("directory: a backend is required")
	}
	if o.TTL <= 0 {
		o.TTL = DefaultTTL
	}
	if o.MaxStale <= 0 {
		o.MaxStale = DefaultMaxStale
	}
	if o.MaxStale < o.TTL {
		o.MaxStale = o.TTL
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Checker{o: o, accounts: map[string]*entry{}, refused: map[string]time.Time{}}, nil
}

// Backend returns the directory the checker reads.
func (c *Checker) Backend() Backend { return c.o.Backend }

// TTL is how long an answer is used.
func (c *Checker) TTL() time.Duration { return c.o.TTL }

// Start waits up to StartWait for the first answer, then refreshes every
// TTL until ctx ends, in the background.
func (c *Checker) Start(ctx context.Context) {
	first, cancel := context.WithTimeout(ctx, StartWait)
	if err := c.Refresh(first); err != nil {
		c.o.Logger.Warn("account directory: no answer yet; requests that need an account's standing answer 503 until there is one",
			"directory", c.o.Backend.Name(), "error", err)
	}
	cancel()
	go c.loop(ctx)
}

func (c *Checker) loop(ctx context.Context) {
	t := time.NewTicker(c.o.TTL)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := c.Refresh(ctx); err != nil && ctx.Err() == nil {
				c.o.Logger.Warn("account directory: refresh failed", "directory", c.o.Backend.Name(), "error", err)
			}
		}
	}
}

// Refresh reads the directory now: every disabled account in bulk mode,
// and each account looked up one at a time that a request asked about
// in the last hour.
func (c *Checker) Refresh(ctx context.Context) error {
	var errs []error
	if c.o.Backend.Bulk() {
		if err := c.refreshBulk(ctx); err != nil && !errors.Is(err, ErrPerAccount) {
			errs = append(errs, err)
		}
	}
	if !c.o.Backend.Bulk() || c.o.Required {
		now := c.o.Now()
		c.mu.Lock()
		var users []string
		for u, e := range c.accounts {
			if now.Sub(e.asked) > idleAfter {
				delete(c.accounts, u)
				continue
			}
			users = append(users, u)
		}
		c.mu.Unlock()
		for _, u := range users {
			if _, err := c.lookup(ctx, u); err != nil {
				errs = append(errs, err)
				break
			}
		}
	}
	return errors.Join(errs...)
}

func (c *Checker) refreshBulk(ctx context.Context) error {
	_, err, _ := c.group.Do("\x00bulk", func() (any, error) {
		dis, err := c.o.Backend.Disabled(ctx)
		if err != nil {
			return nil, err
		}
		now := c.o.Now()
		c.mu.Lock()
		old, initial := c.disabled, c.bulkAt.IsZero()
		c.disabled, c.bulkAt = dis, now
		c.mu.Unlock()
		var changes []Change
		for u, r := range dis {
			if _, was := old[u]; !was || initial {
				changes = append(changes, Change{User: u, Suspended: true, Reason: r, Initial: initial})
			}
		}
		for u := range old {
			if _, still := dis[u]; !still {
				changes = append(changes, Change{User: u})
			}
		}
		c.notify(changes)
		return nil, nil
	})
	return err
}

// lookup reads one account's record and records it.
func (c *Checker) lookup(ctx context.Context, user string) (Record, error) {
	v, err, _ := c.group.Do(user, func() (any, error) {
		rec, err := c.o.Backend.Lookup(ctx, user)
		if err != nil {
			return Record{}, err
		}
		now := c.o.Now()
		c.mu.Lock()
		e := c.accounts[user]
		if e == nil {
			if len(c.accounts) >= maxAccounts {
				clear(c.accounts)
			}
			e = &entry{asked: now}
			c.accounts[user] = e
		}
		prev, had := e.rec, !e.at.IsZero()
		e.rec, e.at = rec, now
		c.mu.Unlock()
		if !c.o.Backend.Bulk() {
			switch {
			case rec.Disabled && (!had || !prev.Disabled):
				c.notify([]Change{{User: user, Suspended: true, Reason: rec.Reason, Initial: !had}})
			case !rec.Disabled && had && prev.Disabled:
				c.notify([]Change{{User: user}})
			}
		}
		return rec, nil
	})
	if err != nil {
		return Record{}, err
	}
	return v.(Record), nil
}

func (c *Checker) notify(changes []Change) {
	if c.o.OnChange == nil {
		return
	}
	for _, ch := range changes {
		c.o.OnChange(ch)
	}
}

// Check returns nil when user may act, a *SuspendedError when the
// directory says it may not, and an error wrapping ErrUnavailable when
// no answer within MaxStale is at hand.
func (c *Checker) Check(ctx context.Context, user string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestRefresh)
	defer cancel()
	now := c.o.Now()
	if c.o.Backend.Bulk() {
		c.mu.Lock()
		at := c.bulkAt
		c.mu.Unlock()
		if at.IsZero() || now.Sub(at) >= c.o.TTL {
			if err := c.refreshBulk(ctx); errors.Is(err, ErrPerAccount) {
				return c.checkAccount(ctx, user, now)
			} else if err != nil {
				c.mu.Lock()
				at = c.bulkAt
				c.mu.Unlock()
				if at.IsZero() || now.Sub(at) > c.o.MaxStale {
					if errors.Is(err, ErrAbsentUnchecked) {
						// The accounts the directory has are still
						// answered, one at a time.
						return c.checkAccount(ctx, user, now)
					}
					return fmt.Errorf("%w: %w", ErrUnavailable, err)
				}
				c.o.Logger.Debug("account directory: using an older answer", "directory", c.o.Backend.Name(), "age", now.Sub(at), "error", err)
			}
		}
		c.mu.Lock()
		reason, dis := c.disabled[user]
		c.mu.Unlock()
		if dis {
			return &SuspendedError{User: user, Reason: reason}
		}
		if !c.o.Required {
			return nil
		}
	}
	return c.checkAccount(ctx, user, now)
}

// checkAccount checks user from the per-account cache.
func (c *Checker) checkAccount(ctx context.Context, user string, now time.Time) error {
	rec, err := c.account(ctx, user, now)
	if err != nil {
		return err
	}
	switch {
	case rec.Disabled:
		return &SuspendedError{User: user, Reason: rec.Reason}
	case !rec.Present && c.o.Required:
		return &SuspendedError{User: user, Absent: true}
	}
	return nil
}

// account is user's record from the per-account cache, read again when
// older than TTL, and used up to MaxStale when the directory fails.
func (c *Checker) account(ctx context.Context, user string, now time.Time) (Record, error) {
	c.mu.Lock()
	e := c.accounts[user]
	if e == nil {
		if len(c.accounts) >= maxAccounts {
			clear(c.accounts)
		}
		e = &entry{}
		c.accounts[user] = e
	}
	e.asked = now
	rec, at := e.rec, e.at
	c.mu.Unlock()
	if !at.IsZero() && now.Sub(at) < c.o.TTL {
		return rec, nil
	}
	fresh, err := c.lookup(ctx, user)
	if err == nil {
		return fresh, nil
	}
	if !at.IsZero() && now.Sub(at) <= c.o.MaxStale {
		return rec, nil
	}
	return Record{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
}

// Refusal reports whether a refused request of user should be recorded:
// at most once a minute per account.
func (c *Checker) Refusal(user string) bool {
	now := c.o.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.refused[user]; ok && now.Sub(t) < refusalEvery {
		return false
	}
	if len(c.refused) >= maxAccounts {
		clear(c.refused)
	}
	c.refused[user] = now
	return true
}

// Disabled returns the accounts the checker knows to be suspended.
func (c *Checker) Disabled() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]string{}
	for u, r := range c.disabled {
		out[u] = r
	}
	for u, e := range c.accounts {
		if e.rec.Disabled {
			out[u] = e.rec.Reason
		}
	}
	return out
}
