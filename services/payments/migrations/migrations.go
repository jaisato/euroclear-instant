// Package migrations embeds the SQL schema migrations for the payments
// database and applies them with goose.
package migrations

import (
	"context"
	"embed"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

// migrationAdvisoryLockID serialises concurrent startup migrations across
// payments-api, payments-worker, and batch services sharing the ledger database.
const migrationAdvisoryLockID int64 = 7324198201

//go:embed *.sql
var sqlFiles embed.FS

// Up applies all pending SQL migrations to pool under a PostgreSQL session advisory lock.
func Up(ctx context.Context, pool *pgxpool.Pool) error {
	return run(ctx, pool, func(ctx context.Context, p *goose.Provider) error {
		_, err := p.Up(ctx)
		return err
	})
}

// DownTo rolls back migrations down to targetVersion (0 reverts everything).
func DownTo(ctx context.Context, pool *pgxpool.Pool, targetVersion int64) error {
	return run(ctx, pool, func(ctx context.Context, p *goose.Provider) error {
		_, err := p.DownTo(ctx, targetVersion)
		return err
	})
}

func run(ctx context.Context, pool *pgxpool.Pool, fn func(context.Context, *goose.Provider) error) error {
	if pool == nil {
		return fmt.Errorf("migrations: pool is nil")
	}
	lockConn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("migrations: acquire lock connection: %w", err)
	}
	defer lockConn.Release()

	if _, err := lockConn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationAdvisoryLockID); err != nil {
		return fmt.Errorf("migrations: acquire advisory lock: %w", err)
	}
	defer func() {
		_, _ = lockConn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", migrationAdvisoryLockID)
	}()

	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()

	provider, err := goose.NewProvider(goose.DialectPostgres, db, sqlFiles)
	if err != nil {
		return fmt.Errorf("migrations: init goose provider: %w", err)
	}
	if err := fn(ctx, provider); err != nil {
		return fmt.Errorf("migrations: apply: %w", err)
	}
	return nil
}
