// Package coghttp opens remote COG raster sources pinned to a catalog object
// identity. It keeps the HTTP client outside the common source package.
package coghttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/solomonsealed/geozarr-go/cogsrc"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/zarr-go/httpstore"
)

// Object identifies a single catalog entry. URL is the HTTPS object URL,
// Size is its exact positive byte length, and ETag is its strong entity tag
// (as an opaque catalog value, with or without the enclosing HTTP quotes).
// The ETag is an HTTP identity validator. Record content checksums separately.
type Object struct {
	URL  string
	ETag string
	Size int64
}

// Open returns the COG's full-resolution raster. Supply RasterOptions with
// a Frame describing the source (including the vertical datum for heights)
// and, for multiband rasters, the zero-based band in At["band"]. The other
// options have the same meaning as in source.NewRaster.
//
// Every read uses a finite byte range, with If-Match on the catalog ETag.
// Only correctly identified range responses for the pinned size are accepted.
// Redirects and servers that ignore Range are refused. A small COG may fit
// entirely in the TIFF reader's initial range. The caller's HTTP transport
// and timeout are used; a nil client uses http.DefaultClient. The supplied
// client is not modified. The resulting raster supports concurrent reads.
func Open(ctx context.Context, object Object, client *http.Client, opts *source.RasterOptions) (*source.Raster, error) {
	if opts == nil || opts.Frame == nil {
		return nil, errors.New("coghttp: an explicit raster frame is required")
	}
	u, err := url.Parse(object.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.HasSuffix(u.EscapedPath(), "/") || u.Path == "" {
		return nil, errors.New("coghttp: an HTTPS object URL without user information is required")
	}
	tag, err := quoteETag(object.ETag)
	if err != nil {
		return nil, err
	}
	if object.Size <= 0 {
		return nil, errors.New("coghttp: a positive catalog object size is required")
	}
	if client == nil {
		client = http.DefaultClient
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	checked := &http.Client{
		Transport: &pinnedTransport{base: transport, tag: tag, size: object.Size},
		Timeout:   client.Timeout,
	}
	st, key, err := httpstore.NewObject(object.URL, checked)
	if err != nil {
		return nil, errors.New("coghttp: invalid object URL")
	}
	st.Header.Set("If-Match", tag)
	st.Header.Set("Accept-Encoding", "identity")
	ds, err := cogsrc.Open(ctx, st, key, nil)
	if err != nil {
		return nil, err
	}
	if band, selected := opts.At["band"]; selected {
		v := ds.Variable(cogsrc.DataName)
		bands := uint64(1)
		for i, dim := range v.Dims {
			if dim == "band" {
				bands = v.Shape[i]
			}
		}
		if band >= bands {
			return nil, errors.New("coghttp: selected band is outside the image")
		}
	}
	return source.NewRaster(ctx, ds, cogsrc.DataName, opts)
}

// Entity-tag grammar permits opaque bytes including punctuation, but no
// embedded quotes, spaces or control characters. In particular an omitted
// tag, a weak tag or a bare wildcard cannot pin an object.
func quoteETag(tag string) (string, error) {
	if len(tag) >= 2 && tag[0] == '"' && tag[len(tag)-1] == '"' {
		tag = tag[1 : len(tag)-1]
	} else if tag == "" || tag == "*" {
		return "", errors.New("coghttp: a strong catalog ETag is required")
	}
	for i := range len(tag) {
		if tag[i] <= ' ' || tag[i] == '"' || tag[i] == 0x7f {
			return "", errors.New("coghttp: invalid or weak catalog ETag")
		}
	}
	return `"` + tag + `"`, nil
}

// pinnedTransport checks responses before httpstore can consume their bodies.
// httpstore still handles the actual read and its normal EOF/RangeError rules.
// All fields are immutable once the raster is opened.
type pinnedTransport struct {
	base http.RoundTripper
	tag  string
	size int64
}

func (t *pinnedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	interval, ok := strings.CutPrefix(req.Header.Get("Range"), "bytes=")
	first, last, valid := bounds(interval)
	if req.Method != http.MethodGet || !ok || !valid || req.Header.Get("If-Match") != t.tag {
		return nil, errors.New("coghttp: expected a finite identity-pinned range GET")
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, ioError(req.Context(), err)
	}
	if resp == nil {
		return nil, errors.New("coghttp: remote range returned no response")
	}
	if resp.Body == nil {
		resp.Body = http.NoBody
	}
	if err := t.checkResponse(resp, first, last); err != nil {
		resp.Body.Close()
		return nil, err
	}
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		// The existing httpstore code interprets Content-Range to return a
		// RangeError. Nothing from the error body is needed for that.
		resp.Body.Close()
		resp.Body = http.NoBody
		resp.ContentLength = 0
		return resp, nil
	}
	// Permit one extra byte so that httpstore can detect oversized responses
	// even when the server does not specify a Content-Length. Abort reading
	// after that bound instead of absorbing an arbitrary response body.
	n := min(last, t.size-1) - first + 1
	if n < math.MaxInt64 {
		n++
	}
	resp.Body = &rangeBody{ctx: req.Context(), Reader: io.LimitReader(resp.Body, n), Closer: resp.Body}
	return resp, nil
}

func (t *pinnedTransport) checkResponse(resp *http.Response, first, last int64) error {
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		// Do not read or include an error body, which may echo a signed URL.
		return fmt.Errorf("coghttp: expected a partial response, received HTTP %d", resp.StatusCode)
	}
	if !singleHeader(resp.Header, "ETag", t.tag) {
		return errors.New("coghttp: response ETag differs from the catalog or is absent")
	}
	ranges := resp.Header.Values("Content-Range")
	if len(ranges) != 1 {
		return errors.New("coghttp: expected one Content-Range header")
	}
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		if first < t.size || ranges[0] != fmt.Sprintf("bytes */%d", t.size) {
			return errors.New("coghttp: unexpected unsatisfied range or object size")
		}
		return nil
	}
	interval, total, ok := strings.Cut(ranges[0], "/")
	interval, unitOK := strings.CutPrefix(interval, "bytes ")
	start, end, boundsOK := bounds(interval)
	size, err := strconv.ParseInt(total, 10, 64)
	if !ok || !unitOK || !boundsOK || err != nil || size != t.size ||
		start != first || end != min(last, t.size-1) {
		return errors.New("coghttp: Content-Range differs from the requested range or catalog size")
	}
	n := end - start + 1
	if resp.ContentLength >= 0 && resp.ContentLength != n {
		return errors.New("coghttp: Content-Length differs from Content-Range")
	}
	coding := resp.Header.Values("Content-Encoding")
	if resp.Uncompressed || len(coding) > 0 && (len(coding) != 1 || !strings.EqualFold(coding[0], "identity")) {
		return errors.New("coghttp: encoded range response")
	}
	return nil
}

func singleHeader(h http.Header, name, value string) bool {
	v := h.Values(name)
	return len(v) == 1 && v[0] == value
}

func bounds(interval string) (first, last int64, ok bool) {
	a, b, ok := strings.Cut(interval, "-")
	first, err1 := strconv.ParseInt(a, 10, 64)
	last, err2 := strconv.ParseInt(b, 10, 64)
	return first, last, ok && err1 == nil && err2 == nil && first >= 0 && last >= first
}

// Keep cancellation and EOF semantics without leaking custom transport or
// body errors that may include a URL or credentials.
func ioError(ctx context.Context, err error) error {
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err == nil, err == io.EOF, err == io.ErrUnexpectedEOF:
		return err
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		return errors.New("coghttp: remote range I/O failed")
	}
}

type rangeBody struct {
	ctx context.Context
	io.Reader
	io.Closer
}

func (b *rangeBody) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := b.Reader.Read(p)
	return n, ioError(b.ctx, err)
}
