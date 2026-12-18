package main

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

// Each RoundTrip is charged before forwarding it, including failed reads.
// The maximum range length plus one byte reserves the sentinel the pinned
// transport uses to detect an oversized response. Body bytes are counted
// independently of reservations. HTTP headers and transport framing are
// outside this application-body budget.
type rangeBudget struct {
	base     http.RoundTripper
	endpoint *url.URL
	limits   remoteLimits
	mu       sync.Mutex
	usage    remoteUsage
}

type remoteUsage struct {
	Requests      int   `json:"requests_attempted"`
	ReservedBytes int64 `json:"bytes_reserved"`
	ReadBytes     int64 `json:"body_bytes_read"`
}

func (b *rangeBudget) totals() remoteUsage {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.usage
}

func (b *rangeBudget) reserve(n int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.usage.Requests >= b.limits.Requests || n > b.limits.ReservedBytes-b.usage.ReservedBytes {
		return fmt.Errorf("catalog request or reserved byte cap would be exceeded")
	}
	b.usage.Requests++
	b.usage.ReservedBytes += n
	return nil
}

func (b *rangeBudget) RoundTrip(req *http.Request) (*http.Response, error) {
	prefix := strings.TrimSuffix(b.endpoint.EscapedPath(), "/") + "/"
	tag := req.Header.Get("If-Match")
	if req.Method != http.MethodGet || req.URL.Scheme != b.endpoint.Scheme || req.URL.Host != b.endpoint.Host ||
		!strings.HasPrefix(req.URL.EscapedPath(), prefix) || req.URL.User != nil || req.URL.RawQuery != "" || req.URL.ForceQuery || req.URL.Fragment != "" ||
		req.Header.Get("Authorization") != "" || len(tag) < 3 || tag[0] != '"' || tag[len(tag)-1] != '"' || req.Header.Get("Accept-Encoding") != "identity" {
		return nil, fmt.Errorf("catalog requires an anonymous identity-pinned HTTPS object read")
	}
	span, ok := strings.CutPrefix(req.Header.Get("Range"), "bytes=")
	a, c, split := strings.Cut(span, "-")
	first, e1 := strconv.ParseInt(a, 10, 64)
	last, e2 := strconv.ParseInt(c, 10, 64)
	if !ok || !split || e1 != nil || e2 != nil || first < 0 || last < first || last-first >= math.MaxInt64-1 {
		return nil, fmt.Errorf("catalog requires a finite bounded byte range")
	}
	n := last - first + 2
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if err := b.reserve(n); err != nil {
		return nil, err
	}
	resp, err := b.base.RoundTrip(req)
	if err == nil && resp != nil && resp.Body != nil {
		resp.Body = &meteredBody{Reader: io.LimitReader(resp.Body, n), Closer: resp.Body, budget: b}
	}
	return resp, err
}

type meteredBody struct {
	io.Reader
	io.Closer
	budget *rangeBudget
}

func (r *meteredBody) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.budget.mu.Lock()
	r.budget.usage.ReadBytes += int64(n)
	r.budget.mu.Unlock()
	return n, err
}

// Avoid automatic HTTP/2 stream retries and retries of reused HTTP/1.1
// connections. Every caller-visible GET uses a new connection; range
// reservations therefore cover network attempts as well as failed requests
// handled by the COG reader. The router separately limits active bodies.
func publicTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableKeepAlives = true
	t.DisableCompression = true
	t.Protocols = new(http.Protocols)
	t.Protocols.SetHTTP1(true)
	return t
}
