package webui

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"sync"
	"time"

	"github.com/bbockelm/htcondor-iri/principal"
)

// Cookie names. The __Host- prefix makes the browser refuse them unless
// they are Secure, have Path=/ and no Domain, so no other host can set
// or overwrite them.
const (
	sessionCookie = "__Host-iri_session"
	loginCookie   = "__Host-iri_login"
)

// session is one browser login.
type session struct {
	p       principal.Principal
	csrf    string
	expires time.Time
}

// sessions keeps logins in memory, keyed by a hash of the cookie value,
// so a dump of the map holds nothing a browser could present. A restart
// logs everyone out.
type sessions struct {
	mu   sync.Mutex
	m    map[[32]byte]*session
	now  func() time.Time
	life time.Duration
}

func newSessions(life time.Duration, now func() time.Time) *sessions {
	return &sessions{m: map[[32]byte]*session{}, now: now, life: life}
}

// create stores a session for p and returns the cookie value.
func (s *sessions) create(p principal.Principal) (id string, sess *session) {
	id = randomToken()
	sess = &session{p: p, csrf: randomToken(), expires: s.now().Add(s.life)}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, v := range s.m {
		if now.After(v.expires) {
			delete(s.m, k)
		}
	}
	s.m[sha256.Sum256([]byte(id))] = sess
	return id, sess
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
	if !ok {
		return nil, false
	}
	if s.now().After(sess.expires) {
		delete(s.m, key)
		return nil, false
	}
	return sess, true
}

// remove ends the session the request's cookie names.
func (s *sessions) remove(r *http.Request) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, sha256.Sum256([]byte(c.Value)))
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
