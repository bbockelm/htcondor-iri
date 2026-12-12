package config

import (
	"errors"
	"testing"
	"time"
)

func TestHTTPKnobs(t *testing.T) {
	c, err := FromParams(minimal())
	if err != nil {
		t.Fatal(err)
	}
	if want := (HTTP{MaxRequestBytes: 1 << 20, ReadTimeout: 5 * time.Minute, WriteTimeout: 5 * time.Minute, IdleTimeout: 2 * time.Minute}); c.HTTP != want {
		t.Errorf("defaults %+v, want %+v", c.HTTP, want)
	}
	c, err = FromParams(with(minimal(), "IRI_MAX_REQUEST_BYTES", "4096", "IRI_HTTP_READ_TIMEOUT", "10",
		"IRI_HTTP_WRITE_TIMEOUT", "20", "IRI_HTTP_IDLE_TIMEOUT", "30"))
	if err != nil {
		t.Fatal(err)
	}
	if want := (HTTP{MaxRequestBytes: 4096, ReadTimeout: 10 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second}); c.HTTP != want {
		t.Errorf("set %+v, want %+v", c.HTTP, want)
	}
	_, err = FromParams(with(minimal(), "IRI_MAX_REQUEST_BYTES", "0", "IRI_HTTP_WRITE_TIMEOUT", "soon"))
	var ce *Error
	if !errors.As(err, &ce) || len(ce.Problems) != 2 {
		t.Errorf("err = %v, want two problems", err)
	}
}
