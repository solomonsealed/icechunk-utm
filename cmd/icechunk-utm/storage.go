package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/solomonsealed/icechunk-go/storage"
	ichttp "github.com/solomonsealed/icechunk-go/storage/httpstore"
	zarr "github.com/solomonsealed/zarr-go"
	zhttp "github.com/solomonsealed/zarr-go/httpstore"
)

// openStorage returns the storage of an Icechunk repository at a location.
func openStorage(loc string) (storage.Storage, error) {
	scheme, rest, ok := strings.Cut(loc, "://")
	switch {
	case !ok:
		return storage.NewLocal(loc), nil
	case scheme == "file":
		return storage.NewLocal(rest), nil
	case scheme == "http" || scheme == "https":
		return ichttp.New(loc, nil), nil
	}
	b, err := parseBucket(scheme, rest)
	if err != nil {
		return nil, err
	}
	cfg := storage.S3Config{
		Bucket: b.name, Prefix: b.prefix, Endpoint: b.endpoint, Region: b.region,
		AccessKeyID: b.keyID, SecretAccessKey: b.secret, SessionToken: b.token,
	}
	var opts *ichttp.Options
	if cfg.AccessKeyID == "" {
		// S3 answers 403 for a missing key to a caller that may not list.
		cfg.Anonymous = true
		opts = &ichttp.Options{NotFoundStatus: []int{403}}
	}
	return ichttp.NewS3(cfg, opts), nil
}

// openStore returns a Zarr store at a location, for reading.
func openStore(loc string) (zarr.Store, error) {
	scheme, rest, ok := strings.Cut(loc, "://")
	switch {
	case !ok:
		return zarr.NewLocalStoreReadOnly(loc), nil
	case scheme == "file":
		return zarr.NewLocalStoreReadOnly(rest), nil
	case scheme == "http" || scheme == "https":
		return zhttp.New(loc, nil)
	}
	b, err := parseBucket(scheme, rest)
	if err != nil {
		return nil, err
	}
	return zhttp.NewS3(zhttp.S3Config{
		Bucket: b.name, Prefix: b.prefix, Endpoint: b.endpoint, Region: b.region, Anonymous: b.keyID == "",
		AccessKeyID: b.keyID, SecretAccessKey: b.secret, SessionToken: b.token,
	}, nil), nil
}

// A bucket is a prefix of an S3-compatible bucket, with the endpoint and keys
// the environment gives.
type bucket struct {
	name, prefix, endpoint, region string
	keyID, secret, token           string
}

func parseBucket(scheme, rest string) (*bucket, error) {
	env := os.Getenv
	b := &bucket{keyID: env("AWS_ACCESS_KEY_ID"), secret: env("AWS_SECRET_ACCESS_KEY"), token: env("AWS_SESSION_TOKEN")}
	b.name, b.prefix, _ = strings.Cut(rest, "/")
	switch scheme {
	case "s3":
		b.endpoint, b.region = env("AWS_ENDPOINT_URL"), env("AWS_REGION")
	case "gs":
		b.endpoint, b.region = "https://storage.googleapis.com", "auto"
	case "r2":
		account := env("R2_ACCOUNT_ID")
		if account == "" {
			return nil, errors.New("r2:// needs R2_ACCOUNT_ID, and R2 keys in AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY")
		}
		b.endpoint, b.region = "https://"+account+".r2.cloudflarestorage.com", "auto"
	default:
		return nil, fmt.Errorf("unsupported scheme %q: use a path, or file, http, https, s3, gs or r2", scheme)
	}
	if b.name == "" {
		return nil, fmt.Errorf("%s://%s names no bucket", scheme, rest)
	}
	return b, nil
}
