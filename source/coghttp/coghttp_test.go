package coghttp

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
	"github.com/solomonsealed/icechunk-utm/warp"
	zarr "github.com/solomonsealed/zarr-go"
	"github.com/solomonsealed/zarr-go/httpstore"
)

const catalogETag = `"catalog:revision,2"`
const signature = "private-test-signature"

type fixture struct{}

func (fixture) Levels() []cog.Size { return nil }

func fixtureValue(band, row, col int) float32 {
	if band == 1 && row == 96 && col == 96 {
		return float32(math.NaN())
	}
	return float32(band*100000 + row*128 + col)
}

func (fixture) Read(_ context.Context, _ int, w geotiff.Window) (*zarr.NDArray, error) {
	data := make([]byte, 2*w.Width*w.Height*4)
	for b := range 2 {
		for y := range w.Height {
			for x := range w.Width {
				i := ((b*w.Height+y)*w.Width + x) * 4
				binary.LittleEndian.PutUint32(data[i:], math.Float32bits(fixtureValue(b, w.Row+y, w.Col+x)))
			}
		}
	}
	return &zarr.NDArray{Shape: []uint64{2, uint64(w.Height), uint64(w.Width)}, DataType: zarr.MustDataType("float32"), Data: data}, nil
}

func fixtureCOG(t *testing.T, size int) ([]byte, space.Window) {
	t.Helper()
	l := space.Layout{Zone: 32, Level: space.M25}
	row, col, ok := l.CellOf(500012.5, 5099987.5)
	if !ok {
		t.Fatal("invalid fixture location")
	}
	w := space.Window{Zone: l.Zone, Level: l.Level, Row: row, Col: col, Rows: uint64(size), Cols: uint64(size)}
	p := filepath.Join(t.TempDir(), "tile.tif")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	spec := cog.Spec{
		Width: size, Height: size, Bands: 2, BlockSize: 32, DataType: "float32", EPSG: 32632,
		Compress: cog.None, NoData: math.NaN(), Overviews: cog.Overviews{Mode: cog.OverviewsNone},
		Transform: [6]float64{l.XEdge(col), 25, 0, l.YEdge(row), 0, -25},
	}
	writeErr := cog.Write(t.Context(), cog.NewFileOutput(f), spec, fixture{})
	if err := f.Close(); err != nil || writeErr != nil {
		t.Fatalf("write fixture: %v; close: %v", writeErr, err)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return data, w
}

func rasterOptions() *source.RasterOptions {
	return &source.RasterOptions{
		Frame: &space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"},
		At:    map[string]uint64{"band": 1},
	}
}

func taggedContent(w http.ResponseWriter, r *http.Request, data []byte) {
	w.Header().Set("ETag", catalogETag)
	http.ServeContent(w, r, "tile.tif", time.Time{}, bytes.NewReader(data))
}

func TestOpenAndFill(t *testing.T) {
	data, whole := fixtureCOG(t, 128)
	var requests, requestedBytes atomic.Int64
	var changed atomic.Bool
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.EscapedPath() != "/tiles/a%20b.tif" || r.URL.RawQuery != "sig="+signature ||
			r.Header.Get("If-Match") != catalogETag || r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("request does not carry exact URL and identity headers")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		interval, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes=")
		first, last, valid := bounds(interval)
		if !ok || !valid || last-first+1 >= int64(len(data)) {
			t.Error("expected a bounded range smaller than the COG")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests.Add(1)
		requestedBytes.Add(last - first + 1)
		if changed.Load() {
			w.Header().Set("ETag", `"new-revision"`)
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		taggedContent(w, r, data)
	}))
	defer s.Close()
	obj := Object{URL: s.URL + "/tiles/a%20b.tif?sig=" + signature, ETag: "catalog:revision,2", Size: int64(len(data))}
	r, err := Open(t.Context(), obj, s.Client(), rasterOptions())
	if err != nil {
		t.Fatal(err)
	}
	openRequests := requests.Load()
	if r.Frame() != *rasterOptions().Frame || r.Grid().Rows != 128 || r.Grid().Cols != 128 {
		t.Fatal("unexpected raster metadata")
	}
	t.Run("parallel windows", func(t *testing.T) {
		for _, xy := range [][2]uint64{{96, 96}, {64, 96}, {96, 64}} {
			t.Run(fmt.Sprint(xy), func(t *testing.T) {
				t.Parallel()
				w := whole
				w.Row += xy[0]
				w.Col += xy[1]
				w.Rows, w.Cols = 4, 4
				got, valid := make([]float64, w.Len()), make([]bool, w.Len())
				if err := r.Fill(t.Context(), w, got, valid); err != nil {
					t.Fatal(err)
				}
				for i, value := range got {
					want := float64(fixtureValue(1, int(xy[0])+i/4, int(xy[1])+i%4))
					if valid[i] != !math.IsNaN(want) || valid[i] && value != want {
						t.Errorf("cell %d = %g/%t, want %g", i, value, valid[i], want)
					}
				}
			})
		}
	})
	if requests.Load() <= openRequests || requestedBytes.Load() >= int64(len(data)) {
		t.Fatalf("open + fill issued %d range requests for %d bytes of %d", requests.Load(), requestedBytes.Load(), len(data))
	}
	t.Logf("three windows: %d range GETs, %d requested bytes of %d-byte COG", requests.Load(), requestedBytes.Load(), len(data))
	changed.Store(true)
	w := whole
	w.Row += 64
	w.Col += 32
	w.Rows, w.Cols = 4, 4
	if err := r.Fill(t.Context(), w, make([]float64, w.Len()), make([]bool, w.Len())); err == nil || !strings.Contains(err.Error(), "412") {
		t.Fatalf("Fill after remote replacement = %v, want precondition failure", err)
	}
}

func TestShortEOFPrefetch(t *testing.T) {
	data, _ := fixtureCOG(t, 16)
	var requests atomic.Int64
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		taggedContent(w, r, data)
	}))
	defer s.Close()
	if len(data) >= 16<<10 {
		t.Fatal("small fixture must exercise the reader's clipped prefix range")
	}
	obj := Object{URL: s.URL + "/tile.tif", ETag: catalogETag, Size: int64(len(data))}
	if _, err := Open(t.Context(), obj, s.Client(), rasterOptions()); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatalf("expected initial clipped range and EOF retry, got %d requests", requests.Load())
	}
	for _, at := range []map[string]uint64{nil, {"band": 2}} {
		opts := rasterOptions()
		opts.At = at
		if _, err := Open(t.Context(), obj, s.Client(), opts); err == nil {
			t.Errorf("accepted invalid band selection %v", at)
		}
	}
}

func TestRejectBadRangeResponses(t *testing.T) {
	data := bytes.Repeat([]byte{0}, 32<<10)
	for _, tc := range []struct {
		name     string
		status   int
		etag     string
		content  string
		length   string
		bodySize int
	}{
		{"missing object", 404, "", "", "", 0},
		{"gone object", 410, "", "", "", 0},
		{"precondition", 412, "", "", "", 0},
		{"ignored range", 200, catalogETag, "", "", 0},
		{"redirect", 302, "", "", "", 0},
		{"absent ETag", 206, "", "bytes 0-16383/32768", "", 16384},
		{"changed ETag", 206, `"other"`, "bytes 0-16383/32768", "", 16384},
		{"weak ETag", 206, "W/" + catalogETag, "bytes 0-16383/32768", "", 16384},
		{"missing Content-Range", 206, catalogETag, "", "", 16384},
		{"changed size", 206, catalogETag, "bytes 0-16383/32769", "", 16384},
		{"unknown size", 206, catalogETag, "bytes 0-16383/*", "", 16384},
		{"wrong start", 206, catalogETag, "bytes 1-16384/32768", "", 16384},
		{"short advertised range", 206, catalogETag, "bytes 0-16382/32768", "", 16383},
		{"wrong length", 206, catalogETag, "bytes 0-16383/32768", "16383", 16383},
		{"short chunked body", 206, catalogETag, "bytes 0-16383/32768", "", 16383},
		{"long chunked body", 206, catalogETag, "bytes 0-16383/32768", "", 16385},
		{"unexpected EOF", 416, catalogETag, "bytes */32768", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int64
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if tc.etag != "" {
					w.Header().Set("ETag", tc.etag)
				}
				if tc.content != "" {
					w.Header().Set("Content-Range", tc.content)
				}
				if tc.length != "" {
					w.Header().Set("Content-Length", tc.length)
				}
				w.Header().Set("Location", "/redirect?token="+signature)
				w.WriteHeader(tc.status)
				if tc.bodySize > 0 {
					// Force chunked transfer when the length is not given.
					w.(http.Flusher).Flush()
					_, _ = w.Write(data[:tc.bodySize])
				} else {
					_, _ = w.Write([]byte(signature))
				}
			}))
			defer s.Close()
			obj := Object{URL: s.URL + "/tile.tif?sig=" + signature, ETag: catalogETag, Size: int64(len(data))}
			if _, err := Open(t.Context(), obj, s.Client(), rasterOptions()); err == nil || strings.Contains(err.Error(), signature) || errors.Is(err, geotiff.ErrNotTIFF) {
				t.Fatalf("Open accepted or disclosed the invalid response: %v", err)
			}
			if requests.Load() != 1 {
				t.Fatalf("invalid response produced %d requests", requests.Load())
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type observedBody struct {
	read   int64
	closed bool
	reader io.Reader
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.read += int64(n)
	return n, err
}
func (b *observedBody) Close() error { b.closed = true; return nil }

func TestReadBoundsAndErrorRedaction(t *testing.T) {
	obj := Object{URL: "https://example.invalid/tile.tif?sig=" + signature, ETag: catalogETag, Size: 1 << 30}
	for _, status := range []int{200, 404, 412, 206} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			body := &observedBody{reader: bytes.NewReader(make([]byte, 1<<20))}
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: status, Body: body, ContentLength: -1, Header: http.Header{
					"Etag": {catalogETag}, "Content-Range": {"bytes 0-16383/1073741824"},
				}}, nil
			})}
			if _, err := Open(t.Context(), obj, client, rasterOptions()); err == nil {
				t.Fatal("accepted invalid body")
			}
			want := int64(0)
			if status == 206 {
				want = 16385
			}
			if body.read != want || !body.closed {
				t.Fatalf("body read %d, closed %t, want %d and closed", body.read, body.closed, want)
			}
		})
	}
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("transport produced unredacted URL %s", req.URL)
	})}
	if _, err := Open(t.Context(), obj, client, rasterOptions()); err == nil || strings.Contains(err.Error(), signature) {
		t.Fatalf("transport error was not safely returned: %v", err)
	}
}

func TestInvalidIdentity(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid object identity caused a request")
		return nil, nil
	})}
	for _, obj := range []Object{
		{URL: "http://example.invalid/tile.tif", ETag: "a", Size: 100},
		{URL: "https://person:" + signature + "@example.invalid/tile.tif", ETag: "a", Size: 100},
		{URL: "https://example.invalid/", ETag: "a", Size: 100},
		{URL: "https://example.invalid/tile.tif", ETag: "", Size: 100},
		{URL: "https://example.invalid/tile.tif", ETag: "*", Size: 100},
		{URL: "https://example.invalid/tile.tif", ETag: `W/"a"`, Size: 100},
		{URL: "https://example.invalid/tile.tif", ETag: "a\r\nInjected: header", Size: 100},
		{URL: "https://example.invalid/tile.tif", ETag: `"a","b"`, Size: 100},
		{URL: "https://example.invalid/tile.tif", ETag: "a", Size: 0},
	} {
		if _, err := Open(t.Context(), obj, client, rasterOptions()); err == nil || strings.Contains(err.Error(), signature) {
			t.Fatalf("invalid identity accepted or disclosed: %v", err)
		}
	}
	if _, err := Open(t.Context(), Object{URL: "https://example.invalid/tile.tif", ETag: "a", Size: 100}, client, nil); err == nil {
		t.Fatal("missing frame accepted")
	}
}

func TestUnsatisfiedRange(t *testing.T) {
	transport := &pinnedTransport{tag: catalogETag, size: 32, base: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 416, Body: http.NoBody, Header: http.Header{
			"Etag": {catalogETag}, "Content-Range": {"bytes */32"},
		}}, nil
	})}
	st, key, err := httpstore.NewObject("https://example.invalid/tile.tif", &http.Client{Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	st.Header.Set("If-Match", catalogETag)
	_, _, err = st.Get(t.Context(), key, zarr.ByteRange{Offset: 32, Length: 5})
	var rangeErr *zarr.RangeError
	if !errors.As(err, &rangeErr) || rangeErr.Size != 32 {
		t.Fatalf("pinned unsatisfiable range = %v, want typed EOF range error", err)
	}
}

func TestCancellation(t *testing.T) {
	started := make(chan struct{})
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", catalogETag)
		w.Header().Set("Content-Range", "bytes 0-16383/32768")
		w.WriteHeader(http.StatusPartialContent)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer s.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := Open(ctx, Object{URL: s.URL + "/tile.tif", ETag: catalogETag, Size: 32768}, s.Client(), rasterOptions())
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("range request did not start")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled read = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled read did not stop")
	}
}

type cancelEOFReader struct{ cancel context.CancelFunc }

func (r cancelEOFReader) Read([]byte) (int, error) {
	r.cancel()
	return 0, io.EOF
}

func TestCanceledRangeEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// A transport may finish its partial body with an ordinary EOF when
	// cancellation closes the server's connection. Preserve cancellation
	// rather than letting httpstore treat the empty body as a short range.
	body := &rangeBody{ctx: ctx, Reader: bytes.NewReader(nil)}
	if _, err := body.Read(make([]byte, 1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled EOF = %v, want context.Canceled", err)
	}
	during, stopRead := context.WithCancel(t.Context())
	defer stopRead()
	body = &rangeBody{ctx: during, Reader: cancelEOFReader{cancel: stopRead}}
	if _, err := body.Read(make([]byte, 1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("EOF during cancellation = %v, want context.Canceled", err)
	}
	deadline, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	body = &rangeBody{ctx: deadline, Reader: bytes.NewReader(nil)}
	if _, err := body.Read(make([]byte, 1)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired EOF = %v, want context.DeadlineExceeded", err)
	}
	body = &rangeBody{ctx: t.Context(), Reader: bytes.NewReader(nil)}
	if _, err := body.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("ordinary EOF = %v, want io.EOF", err)
	}
}

// TestPublicCopernicusPinned exercises the actual tile recorded in the public
// inventory and a small part of the recorded GDAL result. The test transport
// enforces a total requested-byte ceiling and a finite request count.
func TestPublicCopernicusPinned(t *testing.T) {
	if os.Getenv("UTM_LIVE") == "" {
		t.Skip("set UTM_LIVE=1 to read a pinned public Copernicus DEM window")
	}
	obj := Object{
		URL:  "https://copernicus-dem-30m.s3.amazonaws.com/Copernicus_DSM_COG_10_N70_00_E023_00_DEM/Copernicus_DSM_COG_10_N70_00_E023_00_DEM.tif",
		ETag: "32c7951a03959fd25f80fb37096d3a55",
		Size: 9174937,
	}
	var bytesRequested, gets atomic.Int64
	client := &http.Client{Timeout: 30 * time.Second, Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		span, ok := strings.CutPrefix(req.Header.Get("Range"), "bytes=")
		first, last, valid := bounds(span)
		if !ok || !valid || gets.Add(1) > 32 || bytesRequested.Add(last-first+1) > 2<<20 {
			return nil, errors.New("live test range budget exceeded")
		}
		return http.DefaultTransport.RoundTrip(req)
	})}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	opts := rasterOptions()
	opts.At = nil
	opts.Kernel = warp.Bilinear
	r, err := Open(ctx, obj, client, opts)
	if err != nil {
		t.Fatal(err)
	}
	l := space.Layout{Zone: 35, Level: space.M25}
	row, col, ok := l.CellOf(385150+12.5, 7825725-12.5)
	if !ok {
		t.Fatal("invalid fixture window")
	}
	w := space.Window{Zone: l.Zone, Level: l.Level, Row: row, Col: col, Rows: 16, Cols: 16}
	got, valid := make([]float64, w.Len()), make([]bool, w.Len())
	if err := r.Fill(ctx, w, got, valid); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("../../consistency/testdata/copernicus_N70_E023_35.bin")
	if err != nil {
		t.Fatal(err)
	}
	var maxDiff float64
	var n int
	for i, v := range got {
		j := ((i/16)*100 + i%16) * 4
		x := float64(math.Float32frombits(binary.LittleEndian.Uint32(want[j:])))
		if valid[i] != !math.IsNaN(x) {
			t.Fatalf("cell %d validity differs", i)
		}
		if valid[i] {
			n++
			maxDiff = max(maxDiff, math.Abs(v-x))
		}
	}
	if n != w.Len() || !(maxDiff <= 0.05) {
		t.Fatalf("compared %d valid cells with maximum difference %g m", n, maxDiff)
	}
	t.Logf("%d cells match GDAL within %.6f m, %d range GETs requested %d of %d bytes", n, maxDiff, gets.Load(), bytesRequested.Load(), obj.Size)
}
