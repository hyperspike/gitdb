package keys

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
)

// KMS is OrgKEKs on AWS KMS: one symmetric key per org, found by the alias
// alias/<prefix><org id>. A tenant that brings its own key creates the alias on its key; for
// other orgs GitDB creates key and alias on the first backup. KMS rotates key material
// behind one key id, so every wrap reports version 1; the encryption context carries the
// associated data.
type KMS struct {
	c      *kms.Client
	prefix string
}

// NewKMS returns KMS in region with the default AWS credential chain.
func NewKMS(ctx context.Context, region, prefix string) (*KMS, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("keys: kms config: %w", err)
	}
	return NewKMSClient(kms.NewFromConfig(cfg), prefix), nil
}

// NewKMSClient returns KMS on c, for tests against a fake endpoint.
func NewKMSClient(c *kms.Client, prefix string) *KMS {
	if prefix == "" {
		prefix = "gitdb-org-"
	}
	return &KMS{c: c, prefix: prefix}
}

func (k *KMS) alias(org int64) string { return "alias/" + k.prefix + strconv.FormatInt(org, 10) }

// For implements OrgKEKs.
func (k *KMS) For(ctx context.Context, org int64, create bool) (KEK, error) {
	alias := k.alias(org)
	_, err := k.c.DescribeKey(ctx, &kms.DescribeKeyInput{KeyId: &alias})
	var nf *types.NotFoundException
	if errors.As(err, &nf) {
		if !create {
			return nil, fmt.Errorf("%w: org %d", ErrNoKEK, org)
		}
		out, err := k.c.CreateKey(ctx, &kms.CreateKeyInput{Description: aws.String("GitDB backups, org " + strconv.FormatInt(org, 10)),
			Tags: []types.Tag{{TagKey: aws.String("gitdb-org"), TagValue: aws.String(strconv.FormatInt(org, 10))}}})
		if err != nil {
			return nil, fmt.Errorf("keys: kms create key: %w", err)
		}
		if _, err := k.c.CreateAlias(ctx, &kms.CreateAliasInput{AliasName: &alias, TargetKeyId: out.KeyMetadata.KeyId}); err != nil {
			return nil, fmt.Errorf("keys: kms create alias: %w", err)
		}
	} else if err != nil {
		return nil, fmt.Errorf("keys: kms describe %s: %w", alias, err)
	}
	return &kmsKEK{k: k, alias: alias}, nil
}

// Rotate implements OrgKEKs: new key material behind the same key id.
func (k *KMS) Rotate(ctx context.Context, org int64) error {
	alias := k.alias(org)
	_, err := k.c.RotateKeyOnDemand(ctx, &kms.RotateKeyOnDemandInput{KeyId: &alias})
	return err
}

// Destroy implements OrgKEKs: the key is scheduled for deletion after KMS's shortest pending
// window (7 days, the documented erasure lag), and its alias is removed at once.
func (k *KMS) Destroy(ctx context.Context, org int64) error {
	alias := k.alias(org)
	d, err := k.c.DescribeKey(ctx, &kms.DescribeKeyInput{KeyId: &alias})
	var nf *types.NotFoundException
	if errors.As(err, &nf) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := k.c.DeleteAlias(ctx, &kms.DeleteAliasInput{AliasName: &alias}); err != nil {
		return err
	}
	_, err = k.c.ScheduleKeyDeletion(ctx, &kms.ScheduleKeyDeletionInput{KeyId: d.KeyMetadata.KeyId, PendingWindowInDays: aws.Int32(7)})
	return err
}

type kmsKEK struct {
	k     *KMS
	alias string
}

func (k *kmsKEK) Ref() string { return "kms:" + k.alias }

func encCtx(aad []byte) map[string]string {
	return map[string]string{"gitdb-aad": base64.StdEncoding.EncodeToString(aad)}
}

func (k *kmsKEK) Wrap(ctx context.Context, plaintext, aad []byte) ([]byte, int, error) {
	out, err := k.k.c.Encrypt(ctx, &kms.EncryptInput{KeyId: &k.alias, Plaintext: plaintext, EncryptionContext: encCtx(aad)})
	if err != nil {
		return nil, 0, fmt.Errorf("keys: kms encrypt: %w", err)
	}
	return out.CiphertextBlob, 1, nil
}

func (k *kmsKEK) Unwrap(ctx context.Context, wrapped, aad []byte, version int) ([]byte, error) {
	if version != 1 {
		return nil, fmt.Errorf("%w: v%d of %s", ErrUnknownVersion, version, k.alias)
	}
	out, err := k.k.c.Decrypt(ctx, &kms.DecryptInput{KeyId: &k.alias, CiphertextBlob: wrapped, EncryptionContext: encCtx(aad)})
	var nf *types.NotFoundException
	var dis *types.KMSInvalidStateException
	if errors.As(err, &nf) || errors.As(err, &dis) {
		return nil, fmt.Errorf("%w: %s: %v", ErrUnknownVersion, k.alias, err)
	}
	if err != nil {
		return nil, fmt.Errorf("keys: kms decrypt: %w", err)
	}
	return out.Plaintext, nil
}
