package config

import (
	"net/netip"
	"strings"
	"time"
)

// HTTP bounds what one request may cost the server.
type HTTP struct {
	// MaxRequestBytes (IRI_MAX_REQUEST_BYTES, default 1048576) bounds a
	// JSON request body. An upload's body is bounded by
	// IRI_TASK_UPLOAD_SIZE_LIMIT instead.
	MaxRequestBytes int64
	// ReadTimeout (IRI_HTTP_READ_TIMEOUT, seconds, default 300) bounds
	// reading a whole request, body included: an upload at the default
	// 5 MiB limit needs about 18 KB/s.
	ReadTimeout time.Duration
	// WriteTimeout (IRI_HTTP_WRITE_TIMEOUT, seconds, default 300) bounds a
	// request from the end of its headers to the end of its response: the
	// operation itself (a submit or a task's result fetched from the
	// schedd's spool, which can take tens of seconds on a busy schedd)
	// and writing the answer, at most a download task's base64 result.
	WriteTimeout time.Duration
	// IdleTimeout (IRI_HTTP_IDLE_TIMEOUT, seconds, default 120) is how
	// long a kept-alive connection waits for its next request.
	IdleTimeout time.Duration
}

// ReadHeaderTimeout bounds reading a request's headers.
const ReadHeaderTimeout = 30 * time.Second

func (r *reader) http() HTTP {
	return HTTP{
		MaxRequestBytes: r.positive("IRI_MAX_REQUEST_BYTES", 1<<20),
		ReadTimeout:     time.Duration(r.positive("IRI_HTTP_READ_TIMEOUT", 300)) * time.Second,
		WriteTimeout:    time.Duration(r.positive("IRI_HTTP_WRITE_TIMEOUT", 300)) * time.Second,
		IdleTimeout:     time.Duration(r.positive("IRI_HTTP_IDLE_TIMEOUT", 120)) * time.Second,
	}
}

// prefixes reads a list knob of IP addresses and CIDR networks. An address
// is a network of that one address.
func (r *reader) prefixes(knob string) []netip.Prefix {
	var out []netip.Prefix
	for _, v := range strings.FieldsFunc(r.str(knob, ""), func(c rune) bool { return c == ',' || c == ' ' || c == '\t' }) {
		if p, err := netip.ParsePrefix(v); err == nil {
			if p != p.Masked() {
				r.errf(knob, "%q has bits set past its prefix length; write %s", v, p.Masked())
				continue
			}
			out = append(out, p)
			continue
		}
		a, err := netip.ParseAddr(v)
		if err != nil || a.Zone() != "" {
			r.errf(knob, "%q is not an IP address or a CIDR network", v)
			continue
		}
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out
}
