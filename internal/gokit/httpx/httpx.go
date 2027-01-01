// Package httpx builds http.Clients that always have a timeout and sane
// transport limits. A bare &http.Client{} waits forever on a stuck server.
package httpx

import (
	"net/http"
	"time"
)

// Option changes a client built by New.
type Option func(*http.Client, *http.Transport)

// New returns a client whose whole request (connect to body read) ends after
// timeout. A zero or negative timeout is a bug in the caller, so it panics
// rather than hand back a client that can hang.
func New(timeout time.Duration, opts ...Option) *http.Client {
	if timeout <= 0 {
		panic("httpx: timeout must be positive")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 4
	tr.ResponseHeaderTimeout = timeout
	c := &http.Client{Timeout: timeout, Transport: tr}
	for _, o := range opts {
		o(c, tr)
	}
	return c
}

// NoRedirect makes the client return a 3xx response as the answer instead of following it.
func NoRedirect() Option {
	return func(c *http.Client, _ *http.Transport) {
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
}

// NoProxy ignores HTTP(S)_PROXY for this client.
func NoProxy() Option {
	return func(_ *http.Client, tr *http.Transport) { tr.Proxy = nil }
}

// MaxIdlePerHost sets how many idle connections to keep per host.
func MaxIdlePerHost(n int) Option {
	return func(_ *http.Client, tr *http.Transport) { tr.MaxIdleConnsPerHost = n }
}

// UserAgent builds the name a program sends to a shared service: "<program>/<job>", e.g. "service/brief".
// a local meter groups every Ollama call by this string, so a job that sends Go's default
// ("Go-http-client/1.1") shows up there as UNNAMED. Characters outside [A-Za-z0-9._-] become "-".
// An empty job gives just the program.
func UserAgent(program, job string) string {
	if job == "" {
		return cleanUA(program)
	}
	return cleanUA(program) + "/" + cleanUA(job)
}

// Tag sets the User-Agent on req to "<program>/<job>". It replaces whatever is there.
func Tag(req *http.Request, program, job string) {
	req.Header.Set("User-Agent", UserAgent(program, job))
}

// WithUserAgent makes every request the client sends carry "<program>/<job>" unless the request set its own.
func WithUserAgent(program, job string) Option {
	ua := UserAgent(program, job)
	return func(c *http.Client, tr *http.Transport) {
		base := c.Transport
		if base == nil {
			base = tr
		}
		c.Transport = uaTransport{base: base, ua: ua}
	}
}

type uaTransport struct {
	base http.RoundTripper
	ua   string
}

func (t uaTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("User-Agent") != "" {
		return t.base.RoundTrip(r)
	}
	r2 := r.Clone(r.Context())
	r2.Header.Set("User-Agent", t.ua)
	return t.base.RoundTrip(r2)
}

func cleanUA(s string) string {
	b := []byte(s)
	for i, c := range b {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			b[i] = '-'
		}
	}
	return string(b)
}
