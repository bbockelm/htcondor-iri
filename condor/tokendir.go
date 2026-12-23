package condor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/cedar/security"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/droppriv"
)

// TokenDir is the server's own IDTOKEN, issued by an administrator of the
// schedd's host (condor_token_create) and installed in a token directory
// on the server's host, one token per line of its files as HTCondor's
// tools read them. Of the tokens there, the one naming Subject is used;
// with several, the one from Issuer, then the latest to expire.
//
// The directory is read again when its modification time changes, at
// least once a RecheckInterval, and when the token in use has expired, so
// a replaced token is used without a restart. It is safe for concurrent
// use.
type TokenDir struct {
	// Dir is the token directory.
	Dir string
	// Subject is the identity the token must name (sub), e.g.
	// htcondor-iri@example.org.
	Subject string
	// Issuer, when set, is preferred among several tokens (TRUST_DOMAIN).
	Issuer string
	// RecheckInterval bounds how long a read is used; default 1 minute.
	RecheckInterval time.Duration
	// ReadDir and ReadFile read the directory and its files; nil reads
	// them as root (droppriv), as HTCondor's daemons read token
	// directories.
	ReadDir  func(string) ([]os.DirEntry, error)
	ReadFile func(string) ([]byte, error)
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu     sync.Mutex
	tok    string
	exp    time.Time // zero: no expiry
	dirMod time.Time
	readAt time.Time
}

// ErrNoServiceToken means the token directory holds no usable token for
// the server's account.
var ErrNoServiceToken = errors.New("no IDTOKEN for the server's account")

// DefaultRecheckInterval is TokenDir.RecheckInterval's default.
const DefaultRecheckInterval = time.Minute

// TokenDirFromConfig is the TokenDir HTCondor's daemons read: SEC_TOKEN_DIRECTORY,
// or SEC_TOKEN_SYSTEM_DIRECTORY when that is unset. subject is
// <IRI_SERVICE_USER>@<UID_DOMAIN>; TRUST_DOMAIN is the preferred issuer.
func TokenDirFromConfig(cfg *config.Config, serviceUser string) (*TokenDir, error) {
	get := func(k string) string { v, _ := cfg.Get(k); return strings.TrimSpace(v) }
	dir := get("SEC_TOKEN_DIRECTORY")
	if dir == "" {
		dir = get("SEC_TOKEN_SYSTEM_DIRECTORY")
	}
	if dir == "" {
		return nil, errors.New("condor: neither SEC_TOKEN_DIRECTORY nor SEC_TOKEN_SYSTEM_DIRECTORY names the directory of the server's IDTOKEN")
	}
	uid := get("UID_DOMAIN")
	if uid == "" {
		return nil, errors.New("condor: UID_DOMAIN is not set: the server's IDTOKEN names <IRI_SERVICE_USER>@<UID_DOMAIN>")
	}
	return &TokenDir{Dir: dir, Subject: serviceUser + "@" + uid, Issuer: get("TRUST_DOMAIN")}, nil
}

// Token returns the server's IDTOKEN.
func (d *TokenDir) Token(context.Context) (string, error) {
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	recheck := d.RecheckInterval
	if recheck <= 0 {
		recheck = DefaultRecheckInterval
	}
	n := now()
	var mod time.Time
	if st, err := os.Stat(d.Dir); err == nil {
		mod = st.ModTime()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	fresh := d.tok != "" && mod.Equal(d.dirMod) && n.Sub(d.readAt) < recheck && (d.exp.IsZero() || n.Before(d.exp))
	if fresh {
		return d.tok, nil
	}
	tok, exp, err := d.read(n)
	if err != nil {
		var unreadable *dirError
		if errors.As(err, &unreadable) && d.tok != "" && (d.exp.IsZero() || n.Before(d.exp)) {
			// The directory cannot be listed now; the token read before
			// is still valid. Try again after the interval.
			d.readAt = n
			return d.tok, nil
		}
		d.tok, d.exp = "", time.Time{}
		return "", err
	}
	d.tok, d.exp, d.dirMod, d.readAt = tok, exp, mod, n
	return tok, nil
}

// dirError is a directory that cannot be listed.
type dirError struct{ err error }

func (e *dirError) Error() string { return e.err.Error() }
func (e *dirError) Unwrap() error { return e.err }

// tokenInfo is what a token's unverified claims say.
type tokenInfo struct {
	tok      string
	iss      string
	exp, iat int64
}

// read reads every file of the directory and picks the token.
func (d *TokenDir) read(now time.Time) (string, time.Time, error) {
	readDir, readFile := d.ReadDir, d.ReadFile
	if readDir == nil {
		readDir = readDirAsRoot
	}
	if readFile == nil {
		readFile = droppriv.ReadFileAsRoot
	}
	entries, err := readDir(d.Dir)
	if err != nil {
		return "", time.Time{}, &dirError{fmt.Errorf("condor: reading the token directory %s: %w", d.Dir, err)}
	}
	var found []tokenInfo
	read := 0
	for _, e := range entries {
		// Hidden entries are skipped (a Kubernetes secret volume keeps its
		// data under ..data); a subdirectory fails to read and is skipped.
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		b, err := readFile(filepath.Join(d.Dir, e.Name()))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(bytes.NewReader(b))
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			read++
			sub, info, ok := claims(line)
			if !ok || sub != d.Subject || (info.exp != 0 && now.Unix() >= info.exp) {
				continue
			}
			found = append(found, info)
		}
	}
	if len(found) == 0 {
		return "", time.Time{}, fmt.Errorf("%w: %s holds %d tokens, none for %s that has not expired; "+
			"an administrator of the schedd's host issues one with condor_token_create -identity %s",
			ErrNoServiceToken, d.Dir, read, d.Subject, d.Subject)
	}
	slices.SortStableFunc(found, func(a, b tokenInfo) int {
		if (a.iss == d.Issuer) != (b.iss == d.Issuer) && d.Issuer != "" {
			if a.iss == d.Issuer {
				return -1
			}
			return 1
		}
		if ea, eb := expiry(a.exp), expiry(b.exp); ea != eb {
			if ea > eb {
				return -1
			}
			return 1
		}
		switch {
		case a.iat > b.iat:
			return -1
		case a.iat < b.iat:
			return 1
		}
		return 0
	})
	best := found[0]
	var exp time.Time
	if best.exp != 0 {
		exp = time.Unix(best.exp, 0)
	}
	return best.tok, exp, nil
}

// expiry orders a token's exp, a token without one last to expire.
func expiry(exp int64) int64 {
	if exp == 0 {
		return 1<<63 - 1
	}
	return exp
}

// claims reads a JWT's sub, iss, exp and iat without verifying it: the
// schedd verifies the token; this only picks among the files' tokens.
func claims(tok string) (string, tokenInfo, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", tokenInfo{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", tokenInfo{}, false
	}
	var c struct {
		Sub string `json:"sub"`
		Iss string `json:"iss"`
		Exp int64  `json:"exp"`
		Iat int64  `json:"iat"`
	}
	if json.Unmarshal(b, &c) != nil {
		return "", tokenInfo{}, false
	}
	return c.Sub, tokenInfo{tok: tok, iss: c.Iss, exp: c.Exp, iat: c.Iat}, true
}

// readDirAsRoot lists dir as root: a system token directory is root's
// alone.
func readDirAsRoot(dir string) ([]os.DirEntry, error) {
	f, err := droppriv.OpenAsRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.ReadDir(-1)
}

// ServiceTokenOnly is Credentials holding the server's own token alone:
// it acts as no user. The commands use it in the REMOTE topology with
// IRI_USER_CREDENTIALS = htcondor-api, where only the server holds the
// users' grants.
type ServiceTokenOnly struct {
	Source *TokenDir
}

// ErrNoUserCredentials is ServiceTokenOnly refusing to act as a user.
var ErrNoUserCredentials = errors.New("condor: with IRI_USER_CREDENTIALS = htcondor-api only the running server acts as users")

// UserToken implements Credentials: it always fails.
func (ServiceTokenOnly) UserToken(context.Context, string) (string, error) {
	return "", ErrNoUserCredentials
}

// ServiceToken implements Credentials.
func (s ServiceTokenOnly) ServiceToken(ctx context.Context) (string, error) {
	return s.Source.Token(ctx)
}

// AuthMethods implements MethodRestricter: an IDTOKEN.
func (ServiceTokenOnly) AuthMethods() []security.AuthMethod {
	return []security.AuthMethod{security.AuthToken}
}
