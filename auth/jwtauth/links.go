package jwtauth

import (
	"context"
	"errors"
	"fmt"

	"github.com/bbockelm/htcondor-iri/principal"
)

// Links looks up the local account an external identity is linked to.
type Links interface {
	// LinkedUser returns the account (issuer, subject) is linked to, and
	// whether it is linked. An error means the links cannot be read.
	LinkedUser(ctx context.Context, issuer, subject string) (string, bool, error)
}

// ErrLinkedAccount: the account a link names is refused.
var ErrLinkedAccount = errors.New("the linked account is refused")

// LinkedUser asks links for (issuer, subject). A links store that cannot
// be read is an error wrapping principal.ErrUnavailable; an account check
// refuses is ErrLinkedAccount.
func LinkedUser(ctx context.Context, links Links, issuer, subject string, check func(string) error) (string, bool, error) {
	user, ok, err := links.LinkedUser(ctx, issuer, subject)
	if err != nil {
		return "", false, fmt.Errorf("%w: %w", principal.ErrUnavailable, err)
	}
	if !ok {
		return "", false, nil
	}
	if check != nil {
		if err := check(user); err != nil {
			return "", false, fmt.Errorf("%w: %w", ErrLinkedAccount, err)
		}
	}
	return user, true, nil
}
