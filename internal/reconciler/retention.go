package reconciler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/objstore"
)

// ExpireBackups deletes the bundles no restore point inside backup_retention needs: the
// object and its manifest, then the row, so a failure leaves at worst a row whose bundle is
// gone, which the next pass deletes. A deleted repo's bundles go once it has been deleted for
// the retention. Under object lock the store keeps the versions until their retention ends.
func (r *Reconciler) ExpireBackups(ctx context.Context) error {
	if r.cfg.Objects == nil {
		return nil
	}
	keep := r.cfg.BackupRetention
	if keep <= 0 {
		keep = 30 * 24 * time.Hour
	}
	cutoff := r.cfg.Clock.Now().Add(-keep)
	for ctx.Err() == nil {
		expired, err := r.cfg.Store.ExpiredBackups(ctx, cutoff, 500)
		if err != nil || len(expired) == 0 {
			return err
		}
		for _, b := range expired {
			for _, k := range []string{b.Key, node.ManifestKey(b.Key)} {
				if err := r.cfg.Objects.Delete(ctx, k); err != nil && !errors.Is(err, objstore.ErrNotFound) {
					return fmt.Errorf("expire %s: %w", k, err)
				}
			}
			if err := r.cfg.Store.DropBackup(ctx, b); err != nil {
				return err
			}
			r.m.expired.Inc()
		}
	}
	return ctx.Err()
}
