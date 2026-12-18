package glo30

import (
	"io"
	"net/http"
	"sync"
)

// limitedTransport holds a slot for the entire response body lifetime, so
// concurrent reads of several rasters cannot exceed the router's I/O limit.
// The pinned COG transport closes rejected responses before consuming them.
type limitedTransport struct {
	base  http.RoundTripper
	slots chan struct{}
}

func (t *limitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	select {
	case t.slots <- struct{}{}:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	release := func() { <-t.slots }
	if err := req.Context().Err(); err != nil {
		release()
		return nil, err
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		release()
		return resp, err
	}
	resp.Body = &leasedBody{ReadCloser: resp.Body, release: release}
	return resp, nil
}

type leasedBody struct {
	io.ReadCloser
	release func()
	once    sync.Once
	err     error
}

func (b *leasedBody) Close() error {
	b.once.Do(func() {
		defer b.release()
		b.err = b.ReadCloser.Close()
	})
	return b.err
}
