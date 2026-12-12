package objstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// ErrDenied means the credentials may not do that: a node's write-only credentials reading
// or deleting, or a delete of a version object lock still holds (design §9.1, F23).
var ErrDenied = errors.New("objstore: access denied")

// NodePrefixes are where nodes write: bundles and, from v2, pool archives (design §9.1).
var NodePrefixes = []string{"repos/", "pools/"}

// InitBucket sets the bucket up as design §9.1 asks, once, with the reconciler's (admin)
// credentials: versioning, object lock in compliance mode with retentionDays as the default
// retention, and a bucket policy under which nodePrincipals may only put (and finish or
// abort multipart uploads) under NodePrefixes: no read, list or delete. A missing bucket is
// created with object lock; an existing one gets versioning and the lock configuration, which
// S3 allows on a versioned bucket. The policy replaces any the bucket had.
//
// Principals are as the store names them: IAM ARNs on AWS, access key ids on versitygw.
func (s *S3) InitBucket(ctx context.Context, retentionDays int32, nodePrincipals []string) error {
	if retentionDays <= 0 {
		return errors.New("objstore: object lock needs a retention of at least a day")
	}
	_, err := s.c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &s.bucket, ObjectLockEnabledForBucket: aws.Bool(true)})
	var owned *types.BucketAlreadyOwnedByYou
	var exists *types.BucketAlreadyExists
	if err != nil && !errors.As(err, &owned) && !errors.As(err, &exists) {
		return fmt.Errorf("objstore: create bucket %s: %w", s.bucket, err)
	}
	if _, err := s.c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: &s.bucket,
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
		return fmt.Errorf("objstore: versioning on %s: %w", s.bucket, err)
	}
	if _, err := s.c.PutObjectLockConfiguration(ctx, &s3.PutObjectLockConfigurationInput{Bucket: &s.bucket,
		ObjectLockConfiguration: &types.ObjectLockConfiguration{ObjectLockEnabled: types.ObjectLockEnabledEnabled,
			Rule: &types.ObjectLockRule{DefaultRetention: &types.DefaultRetention{
				Mode: types.ObjectLockRetentionModeCompliance, Days: aws.Int32(retentionDays)}}}}); err != nil {
		return fmt.Errorf("objstore: object lock on %s: %w", s.bucket, err)
	}
	if len(nodePrincipals) == 0 {
		return nil
	}
	resources := make([]string, len(NodePrefixes))
	for i, p := range NodePrefixes {
		resources[i] = fmt.Sprintf("arn:aws:s3:::%s/%s*", s.bucket, p)
	}
	policy, err := json.Marshal(map[string]any{
		"Version": "2012-10-17",
		"Statement": []map[string]any{{
			"Sid":       "GitDBNodesWriteOnly",
			"Effect":    "Allow",
			"Principal": map[string]any{"AWS": nodePrincipals},
			"Action":    []string{"s3:PutObject", "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts"},
			"Resource":  resources,
		}},
	})
	if err != nil {
		return err
	}
	if _, err := s.c.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: &s.bucket, Policy: aws.String(string(policy))}); err != nil {
		return fmt.Errorf("objstore: policy on %s: %w", s.bucket, err)
	}
	return nil
}

// Versions lists the version ids of key, newest first, delete markers left out.
func (s *S3) Versions(ctx context.Context, key string) ([]string, error) {
	out, err := s.c.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: &s.bucket, Prefix: &key})
	if err != nil {
		return nil, wrap(key, err)
	}
	var ids []string
	for _, v := range out.Versions {
		if aws.ToString(v.Key) == key {
			ids = append(ids, aws.ToString(v.VersionId))
		}
	}
	return ids, nil
}

// GetVersion opens one version of key, which a delete marker hides from Get.
func (s *S3) GetVersion(ctx context.Context, key, version string) (io.ReadCloser, error) {
	out, err := s.c.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key, VersionId: &version})
	if err != nil {
		return nil, wrap(key, err)
	}
	return out.Body, nil
}

// DeleteVersion removes one version of key for good, which object lock refuses until the
// version's retention ends.
func (s *S3) DeleteVersion(ctx context.Context, key, version string) error {
	_, err := s.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key, VersionId: &version})
	return wrap(key, err)
}
