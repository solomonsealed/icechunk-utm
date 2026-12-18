package glo30

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestRequestSlotsIncludeBodies(t *testing.T) {
	var calls atomic.Int64
	transport := &limitedTransport{slots: make(chan struct{}, 1), base: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 206, Body: io.NopCloser(strings.NewReader("data"))}, nil
	})}
	req, _ := http.NewRequestWithContext(t.Context(), "GET", "https://example.invalid/tile", nil)
	first, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Body.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := transport.RoundTrip(req.Clone(ctx)); !errors.Is(err, context.DeadlineExceeded) || calls.Load() != 1 {
		t.Fatalf("request passed a held body slot: %v, %d", err, calls.Load())
	}
	if err := first.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if err := first.Body.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := transport.RoundTrip(req)
	if err != nil || calls.Load() != 2 {
		t.Fatalf("slot was not released: %v, %d", err, calls.Load())
	}
	second.Body.Close()
}
