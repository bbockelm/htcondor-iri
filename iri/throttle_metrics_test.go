package iri

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
)

// TestThrottleMetricsPath: a refused bearer token on /metrics spends the
// address's auth-failure bucket, as on the API.
func TestThrottleMetricsPath(t *testing.T) {
	refuse := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	h := Throttle(refuse, ratelimit.NewIncoming(ratelimit.IncomingConfig{
		Client:      ratelimit.Rate{PerSecond: 100, Burst: 100},
		AuthFailure: ratelimit.Rate{PerSecond: 0.001, Burst: 2},
	}), ThrottleOptions{Logger: slog.New(slog.DiscardHandler)})
	codes := []int{}
	for range 3 {
		req := httptest.NewRequest(http.MethodGet, MetricsPath, nil)
		req.RemoteAddr = "192.0.2.9:1"
		req.Header.Set("Authorization", "Bearer wrong")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		codes = append(codes, rec.Code)
	}
	if codes[0] != 401 || codes[1] != 401 || codes[2] != http.StatusTooManyRequests {
		t.Errorf("codes %v, want 401 401 429", codes)
	}
}
