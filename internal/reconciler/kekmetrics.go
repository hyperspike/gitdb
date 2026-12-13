package reconciler

import (
	"context"
	"errors"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/hyperspike/gitdb/internal/keys"
)

// countingKEKs counts the KEK store's failures by operation (design §13: KEK wrap/unwrap
// errors). An org with no KEK yet, asked without create, is not a failure.
type countingKEKs struct {
	keys.OrgKEKs
	errs *prometheus.CounterVec
}

func (c countingKEKs) count(op string, err error) error {
	if err != nil && !errors.Is(err, keys.ErrNoKEK) {
		c.errs.WithLabelValues(op).Inc()
	}
	return err
}

func (c countingKEKs) For(ctx context.Context, org int64, create bool) (keys.KEK, error) {
	k, err := c.OrgKEKs.For(ctx, org, create)
	if err != nil {
		return nil, c.count("get", err)
	}
	return countingKEK{KEK: k, c: c}, nil
}

func (c countingKEKs) Rotate(ctx context.Context, org int64) error {
	return c.count("rotate", c.OrgKEKs.Rotate(ctx, org))
}

func (c countingKEKs) Destroy(ctx context.Context, org int64) error {
	return c.count("destroy", c.OrgKEKs.Destroy(ctx, org))
}

type countingKEK struct {
	keys.KEK
	c countingKEKs
}

func (k countingKEK) Wrap(ctx context.Context, plaintext, aad []byte) ([]byte, int, error) {
	w, v, err := k.KEK.Wrap(ctx, plaintext, aad)
	return w, v, k.c.count("wrap", err)
}

func (k countingKEK) Unwrap(ctx context.Context, wrapped, aad []byte, version int) ([]byte, error) {
	p, err := k.KEK.Unwrap(ctx, wrapped, aad, version)
	return p, k.c.count("unwrap", err)
}
