package webui

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/atomicfile"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Cookie names. The __Host- prefix makes the browser refuse them unless
// they are Secure, have Path=/ and no Domain, so no other host can set
// or overwrite them.
const (
	sessionCookie = "__Host-iri_session"
	loginCookie   = "__Host-iri_login"
)

// SessionCookie is the session cookie's name, and SessionPrefix the
// path prefix of the routes that look the session up: requests there
// with the cookie are rate-limited as the session's account
// (iri.ThrottleOptions).
const (
	SessionCookie = sessionCookie
	SessionPrefix = "/web/api/"
)

// Session limits.
const (
	// maxSessionsPerUser bounds one account's logins; a new one ends that
	// account's oldest.
	maxSessionsPerUser = 20
	// purgeInterval is how often expired sessions are dropped.
	purgeInterval = time.Minute
	// sessionFileVersion is the format of the session file.
	sessionFileVersion = 1
)

// session is one browser login.
type session struct {
	p       principal.Principal
	csrf    string
	created time.Time
	expires time.Time
	// sid names the session in its session tokens: a hash of its key,
	// which is itself a hash of the cookie.
	sid string
	// mapClaims are the login's claims the mapping service is sent
	// (MAPPING_CLAIMS), sent again when the login is mapped again.
	mapClaims map[string]any
	// mapped is when the login's identity last mapped to p.LocalUser;
	// zero for a session loaded from the file. Guarded by sessions.mu.
	mapped time.Time
}

type sessionKey = [32]byte

// sessions keeps logins in memory, keyed by a hash of the cookie value,
// and, with a file, saves them there so they outlive a restart. Neither
// holds anything a browser could present: the file has the hashes, not
// the cookie values.
type sessions struct {
	mu     sync.Mutex
	m      map[sessionKey]*session
	byUser map[string][]sessionKey // oldest first
	bySID  map[string]sessionKey   // by session token sid
	now    func() time.Time
	life   time.Duration
	file   string // "" keeps sessions in memory only
	log    *slog.Logger
	stop   chan struct{}
	done   chan struct{}
}

func newSessions(life time.Duration, now func() time.Time, file string, log *slog.Logger) *sessions {
	s := &sessions{
		m: map[sessionKey]*session{}, byUser: map[string][]sessionKey{}, bySID: map[string]sessionKey{},
		now: now, life: life, file: file, log: log,
	}
	if file != "" {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			log.Warn("web sessions: cannot create the session file's directory", "file", file, "error", err)
		}
		s.load()
	}
	return s
}

// start purges expired sessions every purgeInterval until close.
func (s *sessions) start() {
	s.stop, s.done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(s.done)
		t := time.NewTicker(purgeInterval)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-t.C:
				s.purge()
			}
		}
	}()
}

func (s *sessions) close() {
	if s.stop != nil {
		close(s.stop)
		<-s.done
		s.stop = nil
	}
}

// create stores a session for p and returns the cookie value. When p's
// account already has maxSessionsPerUser sessions, its oldest ends.
func (s *sessions) create(p principal.Principal, mapClaims map[string]any) (id string, sess *session) {
	id = randomToken()
	now := s.now()
	sess = &session{p: p, mapClaims: mapClaims, csrf: randomToken(), created: now, expires: now.Add(s.life), mapped: now}
	key := sha256.Sum256([]byte(id))
	s.mu.Lock()
	defer s.mu.Unlock()
	var evicted []sessionKey
	for keys := s.byUser[p.LocalUser]; len(keys) >= maxSessionsPerUser; keys = s.byUser[p.LocalUser] {
		evicted = append(evicted, keys[0])
		s.drop(keys[0])
	}
	s.add(key, sess)
	s.save(map[sessionKey]*session{key: sess}, evicted)
	return id, sess
}

// add and drop keep m and byUser together; the caller holds mu.
func (s *sessions) add(key sessionKey, sess *session) {
	sum := sha256.Sum256(key[:])
	sess.sid = hex.EncodeToString(sum[:16])
	s.m[key] = sess
	s.bySID[sess.sid] = key
	s.byUser[sess.p.LocalUser] = append(s.byUser[sess.p.LocalUser], key)
}

func (s *sessions) drop(key sessionKey) {
	sess, ok := s.m[key]
	if !ok {
		return
	}
	delete(s.m, key)
	delete(s.bySID, sess.sid)
	user := sess.p.LocalUser
	keys := slices.DeleteFunc(s.byUser[user], func(k sessionKey) bool { return k == key })
	if len(keys) == 0 {
		delete(s.byUser, user)
	} else {
		s.byUser[user] = keys
	}
}

// get returns the live session the request's cookie names.
func (s *sessions) get(r *http.Request) (*session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil, false
	}
	key := sha256.Sum256([]byte(c.Value))
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.m[key]
	if !ok || !s.now().Before(sess.expires) {
		return nil, false
	}
	return sess, true
}

// bySid returns the live session sid names.
func (s *sessions) bySid(sid string) (*session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key, ok := s.bySID[sid]
	if !ok {
		return nil, false
	}
	sess := s.m[key]
	if sess == nil || !s.now().Before(sess.expires) {
		return nil, false
	}
	return sess, true
}

// mappedSince is when sess's identity last mapped to its account.
func (s *sessions) mappedSince(sess *session) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sess.mapped
}

// remapped records that sess's identity maps to its account now.
func (s *sessions) remapped(sess *session, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess.mapped = now
}

// end ends sess.
func (s *sessions) end(sess *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key, ok := s.bySID[sess.sid]; ok {
		s.drop(key)
		s.save(nil, []sessionKey{key})
	}
}

// revokeUser ends every session of user and returns how many there were.
func (s *sessions) revokeUser(user string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := slices.Clone(s.byUser[user])
	for _, k := range keys {
		s.drop(k)
	}
	if len(keys) > 0 {
		s.save(nil, keys)
	}
	return len(keys)
}

// remove ends the session the request's cookie names.
func (s *sessions) remove(r *http.Request) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return
	}
	key := sha256.Sum256([]byte(c.Value))
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[key]; ok {
		s.drop(key)
		s.save(nil, []sessionKey{key})
	}
}

// count is the number of sessions that have not expired.
func (s *sessions) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	n := 0
	for _, v := range s.m {
		if now.Before(v.expires) {
			n++
		}
	}
	return n
}

// purge drops expired sessions.
func (s *sessions) purge() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var gone []sessionKey
	for k, v := range s.m {
		if !now.Before(v.expires) {
			gone = append(gone, k)
		}
	}
	for _, k := range gone {
		s.drop(k)
	}
	if len(gone) > 0 {
		s.save(nil, gone)
	}
}

// sessionFile is the saved form of the sessions.
type sessionFile struct {
	Version  int             `json:"version"`
	Sessions []sessionRecord `json:"sessions"`
}

type sessionRecord struct {
	// IDHash is the SHA-256 of the cookie value, hex.
	IDHash   string `json:"id_sha256"`
	User     string `json:"user"`
	Provider string `json:"provider"`
	Issuer   string `json:"issuer,omitempty"`
	Subject  string `json:"subject,omitempty"`
	CSRF     string `json:"csrf"`
	Created  int64  `json:"created"`
	Expires  int64  `json:"expires"`
	// MappingClaims are the login's claims the mapping service is sent.
	MappingClaims map[string]any `json:"mapping_claims,omitempty"`
}

// load reads the file, keeping the sessions that have not expired. A
// file that cannot be read is logged and left for the next save to
// replace.
func (s *sessions) load() {
	raw, err := os.ReadFile(s.file)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var f sessionFile
	if err == nil {
		err = json.Unmarshal(raw, &f)
	}
	if err == nil && f.Version != sessionFileVersion {
		err = fmt.Errorf("format version %d, want %d", f.Version, sessionFileVersion)
	}
	if err != nil {
		s.log.Warn("web sessions: cannot read the session file; starting with none", "file", s.file, "error", err)
		return
	}
	now := s.now()
	for _, r := range f.Sessions {
		key, ok := r.key()
		exp := time.Unix(r.Expires, 0)
		if !ok || r.User == "" || !now.Before(exp) {
			continue
		}
		s.add(key, &session{
			p:         principal.Principal{LocalUser: r.User, Provider: r.Provider, Issuer: r.Issuer, Subject: r.Subject},
			mapClaims: r.MappingClaims,
			csrf:      r.CSRF, created: time.Unix(r.Created, 0), expires: exp,
		})
	}
	for user, keys := range s.byUser {
		slices.SortFunc(keys, func(a, b sessionKey) int { return s.m[a].created.Compare(s.m[b].created) })
		for len(keys) > maxSessionsPerUser {
			s.drop(keys[0])
			keys = s.byUser[user]
		}
	}
}

func (r sessionRecord) key() (sessionKey, bool) {
	var k sessionKey
	b, err := hex.DecodeString(r.IDHash)
	if err != nil || len(b) != len(k) {
		return k, false
	}
	copy(k[:], b)
	return k, true
}

// save applies a change to the file under its lock: the added sessions
// and the removed keys, and drops what has expired. It changes the
// file's own content rather than writing this process's map, so another
// process using the same file keeps its sessions. A failure is logged;
// the sessions still work until a restart.
func (s *sessions) save(added map[sessionKey]*session, removed []sessionKey) {
	if s.file == "" {
		return
	}
	if err := s.apply(added, removed); err != nil {
		s.log.Warn("web sessions: cannot save the session file; logins made now end at a restart", "file", s.file, "error", err)
	}
}

func (s *sessions) apply(added map[sessionKey]*session, removed []sessionKey) error {
	unlock, err := atomicfile.Lock(s.file)
	if err != nil {
		return err
	}
	defer unlock()
	var f sessionFile
	if raw, err := os.ReadFile(s.file); err == nil {
		if json.Unmarshal(raw, &f) != nil || f.Version != sessionFileVersion {
			f = sessionFile{}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	gone := map[string]bool{}
	for _, k := range removed {
		gone[hex.EncodeToString(k[:])] = true
	}
	now := s.now().Unix()
	out := make([]sessionRecord, 0, len(f.Sessions)+len(added))
	for _, r := range f.Sessions {
		if !gone[r.IDHash] && r.Expires > now {
			out = append(out, r)
		}
	}
	for k, v := range added {
		out = append(out, sessionRecord{
			IDHash: hex.EncodeToString(k[:]), User: v.p.LocalUser, Provider: v.p.Provider,
			Issuer: v.p.Issuer, Subject: v.p.Subject, CSRF: v.csrf,
			Created: v.created.Unix(), Expires: v.expires.Unix(), MappingClaims: v.mapClaims,
		})
	}
	raw, err := json.MarshalIndent(sessionFile{Version: sessionFileVersion, Sessions: out}, "", "\t")
	if err != nil {
		return err
	}
	return atomicfile.Write(s.file, append(raw, '\n'))
}

// chown gives the session file, its lock file and their directory to uid
// and gid, so the server still writes them after it gives up root.
func (s *sessions) chown(uid, gid int) error {
	if s.file == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.file), 0o700); err != nil {
		return err
	}
	// Create both files now, as root, so they exist to be given away.
	if err := s.apply(nil, nil); err != nil {
		return err
	}
	for _, p := range []string{filepath.Dir(s.file), s.file, s.file + ".lock"} {
		if err := os.Lchown(p, uid, gid); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// randomToken is 256 random bits, base64url without padding.
func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	return base64.RawURLEncoding.EncodeToString(b)
}

// setCookie sets an HttpOnly, Secure, SameSite=Lax cookie for the whole
// host. maxAge 0 deletes it.
func setCookie(w http.ResponseWriter, name, value string, maxAge time.Duration) {
	c := &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(maxAge / time.Second),
	}
	if maxAge <= 0 {
		c.Value = ""
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}
