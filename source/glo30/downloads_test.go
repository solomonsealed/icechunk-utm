package glo30

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func rawDownloads(t *testing.T, records []downloadRecord) []byte {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for _, row := range records {
		if err := enc.Encode(row); err != nil {
			t.Fatal(err)
		}
	}
	return b.Bytes()
}

func downloadsFor(t *testing.T, c *Catalog, data map[string][]byte) *Downloads {
	t.Helper()
	rows := make([]downloadRecord, len(c.tiles))
	for i, tile := range c.tiles {
		body, ok := data[tile.Key]
		if !ok || int64(len(body)) != tile.Size {
			t.Fatalf("fixture lacks exact downloaded bytes for %q", tile.Key)
		}
		rows[i] = downloadRecord{Key: tile.Key, Size: tile.Size, ETag: tile.ETag, SHA256: fmt.Sprintf("%x", sha256.Sum256(body))}
	}
	raw := rawDownloads(t, rows)
	d, err := ReadDownloads(bytes.NewReader(raw), fmt.Sprintf("%x", sha256.Sum256(raw)), c)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDownloadsManifest(t *testing.T) {
	c := testCatalog(t, testRecord(-86, 0), testRecord(-86, 2))
	var rows []downloadRecord
	for _, tile := range c.tiles {
		rows = append(rows, downloadRecord{Key: tile.Key, Size: tile.Size, ETag: tile.ETag, SHA256: strings.Repeat("ab", 32)})
	}
	raw := rawDownloads(t, rows)
	sha := fmt.Sprintf("%x", sha256.Sum256(raw))
	d, err := ReadDownloads(bytes.NewReader(raw), sha, c)
	if err != nil || d.SHA256() != sha || d.CatalogSHA256() != c.SHA256() || d.Len() != c.Len() || d.SourceBytes() != c.SourceBytes() {
		t.Fatalf("wrong manifest identity/count: %+v, %v", d, err)
	}
	for _, wrong := range []string{"", "broken", strings.Repeat("00", 32)} {
		if _, err := ReadDownloads(bytes.NewReader(raw), wrong, c); err == nil {
			t.Fatalf("wrong manifest digest %q accepted", wrong)
		}
	}
	for _, tc := range []struct {
		name string
		edit func([]downloadRecord) []downloadRecord
	}{
		{"missing", func(r []downloadRecord) []downloadRecord { return r[:1] }},
		{"extra", func(r []downloadRecord) []downloadRecord { return append(r, r[0]) }},
		{"duplicate", func(r []downloadRecord) []downloadRecord { r[1] = r[0]; return r }},
		{"unsorted", func(r []downloadRecord) []downloadRecord { r[0], r[1] = r[1], r[0]; return r }},
		{"wrong key", func(r []downloadRecord) []downloadRecord { r[0].Key = "../other.tif"; return r }},
		{"changed etag", func(r []downloadRecord) []downloadRecord { r[0].ETag = "other"; return r }},
		{"changed size", func(r []downloadRecord) []downloadRecord { r[0].Size++; return r }},
		{"no checksum", func(r []downloadRecord) []downloadRecord { r[0].SHA256 = ""; return r }},
		{"invalid checksum", func(r []downloadRecord) []downloadRecord { r[0].SHA256 = strings.Repeat("xz", 32); return r }},
		{"noncanonical checksum", func(r []downloadRecord) []downloadRecord { r[0].SHA256 = strings.Repeat("AB", 32); return r }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := rawDownloads(t, tc.edit(slices.Clone(rows)))
			if _, err := ReadDownloads(bytes.NewReader(bad), fmt.Sprintf("%x", sha256.Sum256(bad)), c); err == nil {
				t.Fatal("invalid downloads manifest accepted")
			}
		})
	}
	for _, bad := range []string{
		strings.Replace(string(raw), `"size":`, `"unexpected":0,"size":`, 1),
		strings.Replace(string(raw), "}\n", "} {}\n", 1),
	} {
		if _, err := ReadDownloads(strings.NewReader(bad), fmt.Sprintf("%x", sha256.Sum256([]byte(bad))), c); err == nil {
			t.Fatal("ambiguous manifest data accepted")
		}
	}
	other := testCatalog(t, testRecord(-86, 0), testRecord(-86, 3))
	if _, err := ReadDownloads(bytes.NewReader(raw), sha, other); err == nil {
		t.Fatal("manifest for another catalog accepted")
	}
}
