// Command glo30-plan computes an offline geometric candidate-chunk inventory
// for the 25 m GLO-30 layer from public object listing metadata.
package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/solomonsealed/icechunk-utm/internal/glo30catalog"
	"github.com/solomonsealed/icechunk-utm/space"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("glo30-plan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("catalog", "", "key-sorted GLO-30 metadata JSONL")
	wanted := fs.String("sha256", "", "expected SHA-256 of the exact catalog file")
	chunks := fs.String("chunks", strconv.Itoa(space.ChunkCells), "comma-separated chunk cell sides (1000, 500, 250)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *path == "" || fs.NArg() != 0 {
		return fmt.Errorf("usage: glo30-plan -catalog FILE [-sha256 HEX] [-chunks 1000,250]")
	}
	if *wanted != "" {
		digest, err := hex.DecodeString(*wanted)
		if err != nil || len(digest) != 32 {
			return fmt.Errorf("invalid SHA-256")
		}
	}
	var sizes []uint64
	for _, v := range strings.Split(*chunks, ",") {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil || (n != 1000 && n != 500 && n != 250) || slices.Contains(sizes, n) {
			return fmt.Errorf("invalid or duplicate chunk size %q", v)
		}
		sizes = append(sizes, n)
	}
	f, err := os.Open(*path)
	if err != nil {
		return err
	}
	defer f.Close()
	c, err := glo30catalog.Read(f)
	if err != nil {
		return err
	}
	if *wanted != "" && !strings.EqualFold(c.SHA256, *wanted) {
		return fmt.Errorf("catalog SHA-256 %s, want %s", c.SHA256, *wanted)
	}
	r, err := estimate(c, sizes)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}
