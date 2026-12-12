package iri

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// TestRequestIDAndAuthRefused: every answer names its request id, the
// access log records it, and each 401 reaches AuthRefused with the id,
// the client address and why.
func TestRequestIDAndAuthRefused(t *testing.T) {
	type refusal struct {
		id, client string
		err        error
	}
	var mu sync.Mutex
	var got []refusal
	e := newEnv(t, func(d *Deps) {
		d.AuthRefused = func(ctx context.Context, err error) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, refusal{RequestID(ctx), ClientAddr(ctx), err})
		}
	})
	ok := e.get("/api/v2/account/whoami", goodToken)
	none := e.get("/api/v2/account/whoami", "")
	bad := e.get("/api/v2/account/whoami", "not-the-token")
	ids := map[string]bool{}
	for _, r := range []response{ok, none, bad} {
		id := r.header.Get(RequestIDHeader)
		if len(id) != 32 || ids[id] {
			t.Errorf("request id %q (seen before: %v)", id, ids[id])
		}
		ids[id] = true
		if !strings.Contains(e.log.String(), "request_id="+id) {
			t.Errorf("access log lacks request_id=%s", id)
		}
	}
	if ok.code != http.StatusOK || none.code != http.StatusUnauthorized || bad.code != http.StatusUnauthorized {
		t.Fatalf("codes %d %d %d", ok.code, none.code, bad.code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("AuthRefused called %d times, want 2: %+v", len(got), got)
	}
	if got[0].id != none.header.Get(RequestIDHeader) || !errors.Is(got[0].err, ErrNoBearerToken) || got[0].client == "" {
		t.Errorf("missing token refusal %+v", got[0])
	}
	if got[1].id != bad.header.Get(RequestIDHeader) || errors.Is(got[1].err, ErrNoBearerToken) || !strings.Contains(got[1].err.Error(), "bad token") {
		t.Errorf("bad token refusal %+v", got[1])
	}
	if RequestID(context.Background()) != "" || ClientAddr(context.Background()) != "" {
		t.Error("request values outside a request")
	}
}
