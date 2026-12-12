// Package identity keeps the external identities users link to their
// local accounts (the iri_identity_links table), the rules for making
// and removing links, and the account name checks every mapping applies.
package identity

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// accountRE is a plain local account name: a letter or _, then up to 63
// letters, digits, _, . or -.
var accountRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,63}$`)

// Errors of CheckAccount.
var (
	// ErrBadName: not a plain local account name.
	ErrBadName = errors.New("not a plain local account name")
	// ErrPrivileged: an account no login, link or mapping may act as.
	ErrPrivileged = errors.New("a privileged account")
)

// Reserved are the accounts no login, link or mapping may act as.
type Reserved map[string]bool

// Lookup returns a configuration knob's value and whether it is set.
type Lookup func(name string) (string, bool)

// ReservedFrom returns root, condor, IRI_SERVICE_USER (serviceUser, the
// value the configuration resolved) and every QUEUE_SUPER_USERS entry
// without its @domain. IRI_ADMINS are not reserved.
func ReservedFrom(lookup Lookup, serviceUser string) Reserved {
	out := Reserved{"root": true, "condor": true}
	if serviceUser != "" {
		out[serviceUser] = true
	}
	if lookup == nil {
		return out
	}
	if v, ok := lookup("QUEUE_SUPER_USERS"); ok {
		for _, u := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
			local, _, _ := strings.Cut(u, "@")
			if local != "" {
				out[local] = true
			}
		}
	}
	return out
}

// DefaultServiceUser is IRI_SERVICE_USER's default for the topology.
func DefaultServiceUser(lookup Lookup) string {
	if lookup != nil {
		if v, ok := lookup("IRI_SERVICE_USER"); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		if v, ok := lookup("IRI_TOPOLOGY"); ok && strings.EqualFold(strings.TrimSpace(v), "REMOTE") {
			return "htcondor-iri"
		}
	}
	return "condor"
}

// Names lists the reserved accounts, sorted.
func (r Reserved) Names() []string {
	out := make([]string, 0, len(r))
	for u := range r {
		out = append(out, u)
	}
	slices.Sort(out)
	return out
}

// CheckAccount refuses a name that is not a plain local account name
// (ErrBadName) or is reserved (ErrPrivileged).
func (r Reserved) CheckAccount(name string) error {
	if !accountRE.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrBadName, name)
	}
	if r[name] {
		return fmt.Errorf("%w: %q", ErrPrivileged, name)
	}
	return nil
}

// ValidName reports whether name is a plain local account name.
func ValidName(name string) bool { return accountRE.MatchString(name) }
