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
		return fmt.Errorf("usage: glo30-ingest plan|run [flags]")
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
		fs.Int64Var(&caps.InputBytes, "max-input-bytes", 0, "maximum total compressed input bytes")
		fs.IntVar(&caps.Chunks, "max-chunks", 0, "maximum native and conservative overview candidates")
		fs.Int64Var(&caps.OutputBytes, "max-repo-bytes", 0, "maximum repository file bytes, including replacement reservation")
		fs.IntVar(&caps.Objects, "max-repo-objects", 0, "maximum repository files, including replacement reservation")
		fs.DurationVar(&caps.Timeout, "timeout", 0, "deadline per plan or execution attempt")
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
		data, err = json.MarshalIndent(p, "", "  ")
		if err != nil {
			return err
		}
		data = append(data, '\n')
		if len(data) > maxPlan || int64(len(data)) > caps.OutputBytes || caps.Objects < 3 {
			return fmt.Errorf("repository cap or plan size limit cannot hold the approved plan and bookkeeping")
		}
		_, err = out.Write(data)
		return err
	case "run":
		path := fs.String("plan", "", "approved plan JSON from glo30-ingest plan")
		sha := fs.String("plan-sha256", "", "approved SHA-256 of the exact plan")
		repo := fs.String("repo", "", "new or matching owned local repository directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 || *assets == "" || *path == "" || *repo == "" {
			return fmt.Errorf("run needs -assets, -plan, -plan-sha256 and -repo")
		}
		data, err := readLocked(*path, *sha, maxPlan)
		if err != nil {
			return err
		}
		var p ingestPlan
		if err := decodeJSON(data, &p); err != nil {
			return err
		}
		if p.Version != planVersion {
			return fmt.Errorf("unsupported ingest plan version %q", p.Version)
		}
		if err := p.Limits.validate(); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, p.Limits.Timeout)
		defer cancel()
		src, err := openSource(ctx, *assets, p.Manifest, p.Limits)
		if err != nil {
			return err
		}
		res, err := executeLocal(ctx, *repo, &p, data, src)
		if res != nil {
			if encErr := enc.Encode(res); encErr != nil {
				return errors.Join(err, encErr)
			}
		}
		return err
	default:
		return fmt.Errorf("unknown command %q; want plan or run", args[0])
	}
}
