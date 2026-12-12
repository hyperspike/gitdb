// Package objstore is GitDB's object storage (design §9): an S3-compatible bucket for repo
// backups and, later, cold-repo archives. Keys are immutable and contain the generation;
// nothing is overwritten in place (§9.1).
package objstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// Store is what GitDB needs from object storage. Nodes get credentials that can only put
// (§9.1); reads are for restore and verification, deletes for the reconciler.
type Store interface {
	// Put uploads r to key in parts, each with a SHA-256 checksum the store verifies, and
	// returns the SHA-256 and size of everything uploaded. A failed Put leaves no object.
	Put(ctx context.Context, key string, r io.Reader) (sum [32]byte, size int64, err error)
	// Get opens key for reading.
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// List returns the keys under prefix, in order.
	List(ctx context.Context, prefix string) ([]string, error)
	// Delete removes key. With versioning and object lock the data stays until retention ends.
	Delete(ctx context.Context, key string) error
}

// Presigner makes short-lived GET URLs, so a node can download a bundle without holding read
// credentials (design §9.1).
type Presigner interface {
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
}

// ErrNotFound means the key doesn't exist.
var ErrNotFound = errors.New("objstore: not found")

// Config is an S3 endpoint and bucket.
type Config struct {
	Endpoint  string // e.g. http://s3:7070; empty means AWS
	Region    string // default us-east-1
	Bucket    string
	AccessKey string
	SecretKey string
	// PartSize is the multipart part size; 0 means 16 MiB. S3 allows 10,000 parts, so the
	// default covers 156 GiB, past the 2 GiB pack limit with room for bundles of large repos.
	PartSize int64
}

// S3 is a Store on an S3-compatible service.
type S3 struct {
	c      *s3.Client
	bucket string
	part   int64
}

// NewS3 returns a Store for cfg.
func NewS3(cfg Config) (*S3, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("objstore: no bucket")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	opts := s3.Options{Region: cfg.Region, UsePathStyle: cfg.Endpoint != "",
		// The checksums are ours (per part, SHA-256); don't add CRC32 trailers that some
		// S3-compatible stores don't accept.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired}
	if cfg.AccessKey != "" {
		opts.Credentials = credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, "")
	}
	if cfg.Endpoint != "" {
		opts.BaseEndpoint = aws.String(cfg.Endpoint)
	}
	part := cfg.PartSize
	if part <= 0 {
		part = 16 << 20
	}
	if part < 5<<20 {
		return nil, errors.New("objstore: part size below the S3 minimum of 5 MiB")
	}
	return &S3{c: s3.New(opts), bucket: cfg.Bucket, part: part}, nil
}

// Put implements Store.
func (s *S3) Put(ctx context.Context, key string, r io.Reader) ([32]byte, int64, error) {
	whole := sha256.New()
	buf := make([]byte, s.part)
	n, err := io.ReadFull(r, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return [32]byte{}, 0, err
	}
	if n < len(buf) { // fits in one part: a single PutObject
		whole.Write(buf[:n])
		sum := sha256.Sum256(buf[:n])
		_, err := s.c.PutObject(ctx, &s3.PutObjectInput{Bucket: &s.bucket, Key: &key, Body: bytes.NewReader(buf[:n]),
			ContentLength: aws.Int64(int64(n)), ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(sum[:]))})
		if err != nil {
			return [32]byte{}, 0, fmt.Errorf("objstore: put %s: %w", key, denied(err))
		}
		return [32]byte(whole.Sum(nil)), int64(n), nil
	}
	up, err := s.c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &s.bucket, Key: &key,
		ChecksumAlgorithm: types.ChecksumAlgorithmSha256})
	if err != nil {
		return [32]byte{}, 0, fmt.Errorf("objstore: start upload %s: %w", key, denied(err))
	}
	abort := func(err error) ([32]byte, int64, error) {
		// A context of its own: the caller's may be what failed.
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30e9)
		defer cancel()
		_, _ = s.c.AbortMultipartUpload(actx, &s3.AbortMultipartUploadInput{Bucket: &s.bucket, Key: &key, UploadId: up.UploadId})
		return [32]byte{}, 0, err
	}
	var parts []types.CompletedPart
	var size int64
	for num := int32(1); n > 0; num++ {
		data := buf[:n]
		whole.Write(data)
		size += int64(n)
		sum := sha256.Sum256(data)
		cs := base64.StdEncoding.EncodeToString(sum[:])
		out, err := s.c.UploadPart(ctx, &s3.UploadPartInput{Bucket: &s.bucket, Key: &key, UploadId: up.UploadId,
			PartNumber: aws.Int32(num), Body: bytes.NewReader(data), ContentLength: aws.Int64(int64(n)),
			ChecksumAlgorithm: types.ChecksumAlgorithmSha256, ChecksumSHA256: aws.String(cs)})
		if err != nil {
			return abort(fmt.Errorf("objstore: upload %s part %d: %w", key, num, denied(err)))
		}
		parts = append(parts, types.CompletedPart{PartNumber: aws.Int32(num), ETag: out.ETag, ChecksumSHA256: aws.String(cs)})
		if n < len(buf) {
			break
		}
		n, err = io.ReadFull(r, buf)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return abort(err)
		}
	}
	if _, err := s.c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: &s.bucket, Key: &key,
		UploadId: up.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}}); err != nil {
		return abort(fmt.Errorf("objstore: complete %s: %w", key, denied(err)))
	}
	return [32]byte(whole.Sum(nil)), size, nil
}

// Get implements Store.
func (s *S3) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	out, err := s.c.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return nil, wrap(key, err)
	}
	return out.Body, nil
}

// List implements Store.
func (s *S3) List(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	p := s3.NewListObjectsV2Paginator(s.c, &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &prefix})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("objstore: list %s: %w", prefix, denied(err))
		}
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys, nil
}

// Delete implements Store.
func (s *S3) Delete(ctx context.Context, key string) error {
	_, err := s.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
	return wrap(key, err)
}

// PresignGet implements Presigner.
func (s *S3) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	req, err := s3.NewPresignClient(s.c).PresignGetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key},
		s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("objstore: presign %s: %w", key, err)
	}
	return req.URL, nil
}

// EnsureBucket creates the bucket if it doesn't exist (compose and tests; production buckets
// are made by the operator with versioning and object lock, §9.1).
func (s *S3) EnsureBucket(ctx context.Context) error {
	_, err := s.c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &s.bucket})
	var owned *types.BucketAlreadyOwnedByYou
	var exists *types.BucketAlreadyExists
	if err == nil || errors.As(err, &owned) || errors.As(err, &exists) {
		return nil
	}
	return fmt.Errorf("objstore: create bucket %s: %w", s.bucket, err)
}

func wrap(key string, err error) error {
	if err == nil {
		return nil
	}
	var nf *types.NoSuchKey
	var api smithy.APIError
	if errors.As(err, &nf) || (errors.As(err, &api) && (api.ErrorCode() == "NotFound" || api.ErrorCode() == "NoSuchKey")) {
		return fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	var re interface{ HTTPStatusCode() int }
	if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound {
		return fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	return fmt.Errorf("objstore: %s: %w", strings.TrimSpace(key), denied(err))
}

// denied marks an AccessDenied (or any 403) as ErrDenied.
func denied(err error) error {
	var api smithy.APIError
	var re interface{ HTTPStatusCode() int }
	if (errors.As(err, &api) && api.ErrorCode() == "AccessDenied") || (errors.As(err, &re) && re.HTTPStatusCode() == http.StatusForbidden) {
		return fmt.Errorf("%w: %w", ErrDenied, err)
	}
	return err
}
