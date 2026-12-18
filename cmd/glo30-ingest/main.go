// Command glo30-ingest drives a bounded, local GLO-30 ingest. It first
// emits a plan for a verified finite inventory, then runs or resumes that
// exact approved plan in its own Icechunk directory.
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

	"github.com/solomonsealed/icechunk-utm/source/glo30"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "glo30-ingest:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: glo30-ingest plan|catalog-plan|run [flags]")
	}
	fs := flag.NewFlagSet("glo30-ingest "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	assets := fs.String("assets", "", "directory containing the locked local COGs")
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	switch args[0] {
	case "plan":
		manifest := fs.String("manifest", "", "local-cog-mosaic-v1 inventory JSON")
		sha := fs.String("manifest-sha256", "", "expected SHA-256 of the exact inventory")
		var caps limits
		bindLimits(fs, &caps, "maximum total compressed input bytes")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 || *assets == "" || *manifest == "" {
			return fmt.Errorf("plan needs -assets, -manifest, -manifest-sha256 and all caps")
		}
		if err := caps.validate(); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, caps.Timeout)
		defer cancel()
		data, err := readLocked(*manifest, *sha, maxManifest)
		if err != nil {
			return err
		}
		var m localManifest
		if err := decodeJSON(data, &m); err != nil {
			return err
		}
		src, err := openSource(ctx, *assets, m, caps)
		if err != nil {
			return err
		}
		p, err := buildPlan(ctx, src, m, *sha, caps)
		if err != nil {
			return err
		}
		return writePlan(out, p)
	case "catalog-plan":
		catalog := fs.String("catalog", "", "locked public GLO-30 catalog JSONL")
		sha := fs.String("catalog-sha256", "", "expected SHA-256 of the exact catalog")
		bbox := fs.String("bbox", "", "sample box west,south,east,north (at most one degree per axis)")
		var caps limits
		bindLimits(fs, &caps, "maximum catalog JSONL bytes")
		var c catalogPlan
		fs.Uint64Var(&c.ChunkCells, "chunk-cells", 0, "native chunk side: 250, 500 or 1000")
		fs.IntVar(&c.Remote.Requests, "max-remote-requests", 0, "maximum attempted remote range requests per execution")
		fs.Int64Var(&c.Remote.ReservedBytes, "max-remote-bytes", 0, "maximum reserved range body bytes per execution, including one sentinel byte per read")
		fs.IntVar(&c.Remote.Concurrency, "max-remote-concurrency", 0, "maximum concurrent remote responses")
		fs.IntVar(&c.Remote.Tiles, "max-tiles-per-window", 0, "maximum routed tile identities per candidate chunk")
		fs.IntVar(&c.Remote.CacheTiles, "cache-tiles", 0, "maximum cached tile metadata entries")
		fs.DurationVar(&c.Remote.RequestTime, "request-timeout", 0, "positive timeout per range read")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 || *assets != "" || *catalog == "" {
			return fmt.Errorf("catalog-plan needs -catalog, -catalog-sha256, -bbox, -chunk-cells and all caps")
		}
		if err := caps.validate(); err != nil {
			return err
		}
		box, err := parseSample(*bbox)
		if err != nil {
			return err
		}
		c.Box, c.SHA256, c.Endpoint = box, *sha, glo30.PublicEndpoint
		ctx, cancel := context.WithTimeout(ctx, caps.Timeout)
		defer cancel()
		transport := publicTransport()
		defer transport.CloseIdleConnections()
		src, actual, _, err := newCatalogSource(ctx, *catalog, c, caps, transport)
		if err != nil {
			return err
		}
		p, err := buildCatalogPlan(ctx, src, actual, caps)
		if err != nil {
			return err
		}
		return writePlan(out, p)
	case "run":
		catalog := fs.String("catalog", "", "locked catalog JSONL for a catalog sample plan")
		path := fs.String("plan", "", "approved plan JSON from glo30-ingest plan or catalog-plan")
		sha := fs.String("plan-sha256", "", "approved SHA-256 of the exact plan")
		repo := fs.String("repo", "", "new or matching owned local repository directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 || (*assets == "") == (*catalog == "") || *path == "" || *repo == "" {
			return fmt.Errorf("run needs exactly one of -assets or -catalog, plus -plan, -plan-sha256 and -repo")
		}
		data, err := readLocked(*path, *sha, maxPlan)
		if err != nil {
			return err
		}
		var p ingestPlan
		if err := decodeJSON(data, &p); err != nil {
			return err
		}
		if err := p.Limits.validate(); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, p.Limits.Timeout)
		defer cancel()
		var res *runResult
		switch {
		case p.Version == planVersion && p.Manifest != nil && p.Catalog == nil && *assets != "":
			src, openErr := openSource(ctx, *assets, *p.Manifest, p.Limits)
			if openErr != nil {
				return openErr
			}
			res, err = executeLocal(ctx, *repo, &p, data, src)
		case p.Version == catalogPlanVersion && p.Catalog != nil && p.Manifest == nil && *catalog != "":
			if p.Catalog.Endpoint != glo30.PublicEndpoint {
				return fmt.Errorf("catalog plan endpoint must be the public GLO-30 object directory")
			}
			transport := publicTransport()
			defer transport.CloseIdleConnections()
			res, err = runCatalog(ctx, *repo, *catalog, &p, data, transport)
		default:
			return fmt.Errorf("approved plan and supplied input mode disagree")
		}
		if res != nil {
			if encErr := enc.Encode(res); encErr != nil {
				return errors.Join(err, encErr)
			}
		}
		return err
	default:
		return fmt.Errorf("unknown command %q; want plan, catalog-plan or run", args[0])
	}
}

func bindLimits(fs *flag.FlagSet, caps *limits, inputHelp string) {
	fs.Int64Var(&caps.InputBytes, "max-input-bytes", 0, inputHelp)
	fs.IntVar(&caps.Chunks, "max-chunks", 0, "maximum native and conservative overview candidates")
	fs.Int64Var(&caps.OutputBytes, "max-repo-bytes", 0, "maximum repository file bytes, including replacement reservation")
	fs.IntVar(&caps.Objects, "max-repo-objects", 0, "maximum repository files, including replacement reservation")
	fs.DurationVar(&caps.Timeout, "timeout", 0, "deadline per plan or execution attempt")
}

func writePlan(out io.Writer, p *ingestPlan) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > maxPlan || int64(len(data)) > p.Limits.OutputBytes || p.Limits.Objects < 3 {
		return fmt.Errorf("repository cap or plan size limit cannot hold the approved plan and bookkeeping")
	}
	_, err = out.Write(data)
	return err
}
