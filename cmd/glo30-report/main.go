// Command glo30-report verifies a completed local GLO-30 repository at two
// immutable snapshots and reports its actual referenced and retained sizes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "glo30-report:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("glo30-report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("repo", "", "completed local Icechunk repository directory")
	native := fs.String("native", "", "immutable native tag or snapshot ID (tag: or snapshot: optional)")
	final := fs.String("final", "", "immutable final overview tag or snapshot ID")
	catalogSHA := fs.String("catalog-sha256", "", "expected SHA-256 of the complete original source catalog")
	partial := fs.Bool("allow-partial", false, "report a bounded rehearsal with fewer than 62 declared zones")
	metadataOnly := fs.Bool("metadata-only", false, "skip the small pinned sample reads")
	var source sourceOptions
	fs.StringVar(&source.Catalog, "catalog", "", "locked original catalog JSONL for direct source comparison")
	fs.StringVar(&source.Downloads, "downloads", "", "locked finalized downloads JSONL")
	fs.StringVar(&source.Tiles, "tiles", "", "local downloaded TIFF root")
	fs.Uint64Var(&source.VerifyBytes, "source-verify-bytes", 0, "maximum TIFF bytes reserved for SHA-256 verification")
	fs.Uint64Var(&source.RangeReads, "source-range-reads", 0, "maximum local TIFF range requests")
	fs.Uint64Var(&source.RangeBytes, "source-range-bytes", 0, "maximum local TIFF range bytes reserved")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *path == "" || *native == "" || *final == "" {
		return fmt.Errorf("usage: glo30-report -repo DIR -native TAG_OR_ID -final TAG_OR_ID [-catalog-sha256 SHA] [-allow-partial] [-metadata-only]")
	}
	var comparison *sourceOptions
	if source.requested() {
		if err := source.validate(); err != nil {
			return err
		}
		source.ExpectedCatalog = *catalogSHA
		comparison = &source
	}
	r, err := inspect(ctx, *path, *native, *final, *metadataOnly, comparison)
	if err != nil {
		return err
	}
	if *catalogSHA != "" && (!validSHA(*catalogSHA) || r.Lock.FullCatalog == nil || r.Lock.FullCatalog.CatalogSHA != *catalogSHA) {
		return fmt.Errorf("locked catalog does not match -catalog-sha256")
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(r); err != nil {
		return err
	}
	if !*partial && (!r.FullGrid || !r.History.OverviewComplete || r.Lock.FullCatalog == nil) {
		return fmt.Errorf("expected a completed full-catalog 62-zone run (use -allow-partial for a rehearsal)")
	}
	return nil
}
