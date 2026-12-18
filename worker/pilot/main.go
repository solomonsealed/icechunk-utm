//go:build js && wasm

// The fixed Kvalsund pilot uses a request-budgeted R2 binding supplied by
// worker.mjs; no general-purpose storage or geographic query is exposed.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall/js"
	"time"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/cfworker"
	"github.com/solomonsealed/icechunk-go/storage"
	"github.com/solomonsealed/icechunk-utm/internal/copernicuspilot"
)

func main() {
	debug.SetMemoryLimit(48 << 20)
	cfworker.Serve(handle)
}

func handle(ctx context.Context, r *cfworker.Request) (*cfworker.Response, error) {
	deadline, err := strconv.ParseInt(r.Env.Var("DEADLINE"), 10, 64)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithDeadline(ctx, time.UnixMilli(deadline))
	defer cancel()
	retries := storage.Retries{MaxTries: 2, InitialBackoff: 2 * time.Second, MaxBackoff: 2 * time.Second}
	ctx = storage.WithRetries(ctx, retries)
	opts := &icechunk.Options{CacheBytes: 8 << 20, MaxMetadataSize: 8 << 20, Concurrency: 1,
		StorageSettings: icechunk.StorageSettings{Retries: retries}}
	st := cfworker.NewR2(r.Env.Binding("BUCKET"), r.Env.Var("PREFIX"))
	var report any
	switch {
	case r.Method == "POST" && r.URL.Path == "/ingest":
		crop := copyInput(r.Env.Binding("CROP"))
		counts := func() copernicuspilot.Counts {
			c := r.Env.Binding("COUNTS")
			return copernicuspilot.Counts{Gets: int64(c.Get("b").Int()), Puts: int64(c.Get("puts").Int()),
				ReadBytes: int64(c.Get("download").Int()), WrittenBytes: int64(c.Get("upload").Int())}
		}
		report, err = copernicuspilot.Ingest(ctx, st, opts, crop, counts)
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/read/"):
		// This tag is immutable, and writes finished before the read matrix.
		// Reuse its repo info only within this one request.
		opts.RepoInfoTTL = 5 * time.Second
		report, err = copernicuspilot.Read(ctx, st, opts, copyInput(r.Env.Binding("REFERENCE")))
	default:
		return nil, fmt.Errorf("unknown pilot operation")
	}
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(report)
	if err != nil {
		return nil, err
	}
	return &cfworker.Response{Status: 200, Header: map[string]string{"content-type": "application/json"}, Body: body}, nil
}

func copyInput(v js.Value) []byte {
	data := make([]byte, v.Get("byteLength").Int())
	js.CopyBytesToGo(data, v)
	return data
}
