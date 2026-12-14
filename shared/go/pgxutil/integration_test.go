//go:build integration

package pgxutil_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/siavashbnd/jslmport/shared/go/pgxutil"
	"github.com/siavashbnd/jslmport/shared/go/testinfra"
)

// Work done under a context carrying a transaction joins it: it is rolled
// back with the outer transaction, and DB(ctx) sees its uncommitted writes.
func TestWithTxJoinsContextTransaction(t *testing.T) {
	ctx := context.Background()
	pool := testinfra.Postgres(t, `CREATE TABLE t (k text PRIMARY KEY)`)
	count := func(q pgxutil.DBTX) int {
		var n int
		if err := q.QueryRow(ctx, `SELECT count(*) FROM t`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	boom := errors.New("boom")
	err := pgxutil.WithTx(ctx, pool, func(tx pgx.Tx) error {
		inner := pgxutil.ContextWithTx(ctx, tx)
		if err := pgxutil.WithTx(inner, pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(inner, `INSERT INTO t VALUES ('a')`)
			return err
		}); err != nil {
			return err
		}
		if n := count(pgxutil.DB(inner, pool)); n != 1 {
			t.Errorf("DB(ctx) sees %d rows, want the uncommitted 1", n)
		}
		if n := count(pool); n != 0 {
			t.Errorf("pool sees %d rows before commit", n)
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if n := count(pool); n != 0 {
		t.Fatalf("inner write survived the outer rollback: %d rows", n)
	}

	// A failing inner block rolls back only its savepoint.
	err = pgxutil.WithTx(ctx, pool, func(tx pgx.Tx) error {
		inner := pgxutil.ContextWithTx(ctx, tx)
		if _, err := tx.Exec(ctx, `INSERT INTO t VALUES ('b')`); err != nil {
			return err
		}
		ierr := pgxutil.WithTx(inner, pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(inner, `INSERT INTO t VALUES ('b')`) // duplicate
			return err
		})
		if !pgxutil.IsUniqueViolation(ierr) {
			t.Errorf("inner err = %v", ierr)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := count(pool); n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
}
