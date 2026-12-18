package glo30

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Downloads identifies a completed local copy of the entire locked catalog.
// Its manifest records the verified SHA-256 of each downloaded TIFF. Keep
// both original JSONL files and their exact digests in the ingest lock.
type Downloads struct {
	sha, catalogSHA string
	bytes           uint64
	files           map[string][sha256.Size]byte
}

type downloadRecord struct {
	Key    string `json:"key"`
	Size   int64  `json:"size"`
	ETag   string `json:"etag"`
	SHA256 string `json:"sha256"`
}

// ReadDownloads verifies the exact finalized downloads.jsonl bytes and
// requires one record per catalog entry, in the same key order, with the
// original ETag and size and a lowercase SHA-256 of the downloaded file.
// This checks manifest completeness and agreement without reading TIFF data.
func ReadDownloads(r io.Reader, expectedSHA256 string, catalog *Catalog) (*Downloads, error) {
	if catalog == nil || catalog.Len() == 0 {
		return nil, fmt.Errorf("glo30: a validated nonempty catalog is required")
	}
	if hash, err := hex.DecodeString(expectedSHA256); err != nil || len(hash) != sha256.Size {
		return nil, fmt.Errorf("glo30: expected a downloads manifest SHA-256")
	}
	h := sha256.New()
	scanner := bufio.NewScanner(io.TeeReader(r, h))
	scanner.Buffer(make([]byte, 4096), 1<<20)
	out := &Downloads{catalogSHA: catalog.SHA256(), bytes: catalog.SourceBytes(), files: make(map[string][sha256.Size]byte, catalog.Len())}
	for i := 0; scanner.Scan(); i++ {
		if i >= catalog.Len() {
			return nil, fmt.Errorf("glo30: downloads manifest has extra records")
		}
		dec := json.NewDecoder(bytes.NewReader(scanner.Bytes()))
		dec.DisallowUnknownFields()
		var d downloadRecord
		if err := dec.Decode(&d); err != nil {
			return nil, fmt.Errorf("glo30: downloads line %d: %w", i+1, err)
		}
		if err := dec.Decode(new(any)); err != io.EOF {
			return nil, fmt.Errorf("glo30: downloads line %d has trailing JSON", i+1)
		}
		t := catalog.tiles[i]
		if d.Key != t.Key || d.Size != t.Size || d.ETag != t.ETag {
			return nil, fmt.Errorf("glo30: downloads line %d differs from catalog tile %q", i+1, t.Key)
		}
		sum, err := hex.DecodeString(d.SHA256)
		if err != nil || len(sum) != sha256.Size || d.SHA256 != strings.ToLower(d.SHA256) {
			return nil, fmt.Errorf("glo30: invalid downloaded file SHA-256 for %q", d.Key)
		}
		out.files[d.Key] = [sha256.Size]byte(sum)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(out.files) != catalog.Len() {
		return nil, fmt.Errorf("glo30: downloads manifest has %d of %d catalog tiles", len(out.files), catalog.Len())
	}
	out.sha = fmt.Sprintf("%x", h.Sum(nil))
	if !strings.EqualFold(out.sha, expectedSHA256) {
		return nil, fmt.Errorf("glo30: downloads SHA-256 %s, want %s", out.sha, expectedSHA256)
	}
	return out, nil
}

// SHA256 returns the exact downloads manifest digest.
func (d *Downloads) SHA256() string { return d.sha }

// CatalogSHA256 returns the catalog digest with which the manifest agrees.
func (d *Downloads) CatalogSHA256() string { return d.catalogSHA }

// Len returns the number of downloaded tiles in the manifest.
func (d *Downloads) Len() int { return len(d.files) }

// SourceBytes returns the sum of the downloaded sizes.
func (d *Downloads) SourceBytes() uint64 { return d.bytes }
