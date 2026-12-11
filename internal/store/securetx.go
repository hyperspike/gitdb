package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// TxBeginner starts transactions; *pgxpool.Pool and *pgx.Conn satisfy it.
type TxBeginner interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// SecureTx runs fn in a READ COMMITTED transaction whose first statement sets the org context
// transaction-locally (design §11.7). It is the only way GitDB sets gitdb.org_id: the setting
// ends with the transaction, so a pooled connection never carries one org's context into
// another request. fn's error, or a commit error, is returned; the transaction is rolled back
// on any error or panic.
func SecureTx(ctx context.Context, db TxBeginner, orgID int64, fn func(pgx.Tx) error) (err error) {
	if orgID <= 0 {
		return fmt.Errorf("securetx: invalid org id %d", orgID)
	}
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, rollback(ctx, tx))
		}
	}()
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			panic(p)
		}
	}()

	if _, err = tx.Exec(ctx, "SELECT set_config('gitdb.org_id', $1, true)", strconv.FormatInt(orgID, 10)); err != nil {
		return fmt.Errorf("securetx: set org context: %w", err)
	}
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func rollback(ctx context.Context, tx pgx.Tx) error {
	if err := tx.Rollback(context.WithoutCancel(ctx)); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		return err
	}
	return nil
}
