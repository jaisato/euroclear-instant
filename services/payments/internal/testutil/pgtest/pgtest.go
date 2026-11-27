// Package pgtest provisions ephemeral PostgreSQL 18 databases via
// testcontainers-go for integration tests.
package pgtest

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/jaisato/euroclear-instant/services/payments/migrations"
)

const image = "postgres:18-alpine"

// Instance holds a shared PostgreSQL container for a test package.
type Instance struct {
	container *tcpostgres.PostgresContainer
	adminDSN  string
	baseDSN   func(dbName string) string
}

var (
	sharedMu  sync.Mutex
	sharedRef *Instance
)

// Start launches a PostgreSQL 18 testcontainer. Call Terminate in TestMain.
func Start(ctx context.Context) (*Instance, error) {
	ctr, err := tcpostgres.Run(ctx, image,
		tcpostgres.WithDatabase("postgres"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("pgtest: start container: %w", err)
	}

	host, err := ctr.Host(ctx)
	if err != nil {
		_ = ctr.Terminate(ctx)
		return nil, fmt.Errorf("pgtest: host: %w", err)
	}
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		_ = ctr.Terminate(ctx)
		return nil, fmt.Errorf("pgtest: port: %w", err)
	}

	dsn := func(db string) string {
		return fmt.Sprintf("postgres://postgres:postgres@%s:%s/%s?sslmode=disable", host, port.Port(), db)
	}
	return &Instance{
		container: ctr,
		adminDSN:  dsn("postgres"),
		baseDSN:   dsn,
	}, nil
}

// Terminate stops and removes the container.
func (i *Instance) Terminate(ctx context.Context) error {
	if i == nil || i.container == nil {
		return nil
	}
	return i.container.Terminate(ctx)
}

// Shared returns a process-wide Instance started lazily on first use.
func Shared(t *testing.T) *Instance {
	t.Helper()
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if sharedRef == nil {
		inst, err := Start(context.Background())
		if err != nil {
			t.Fatalf("start shared postgres: %v", err)
		}
		sharedRef = inst
	}
	return sharedRef
}

// CleanupShared terminates the shared instance; invoke from TestMain if used.
func CleanupShared() {
	sharedMu.Lock()
	inst := sharedRef
	sharedRef = nil
	sharedMu.Unlock()
	if inst != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = inst.Terminate(ctx)
	}
}

// NewDatabase creates an isolated database inside the container, optionally
// runs all migrations, and returns a connected pgxpool.Pool that closes when
// the test ends.
func (i *Instance) NewDatabase(t *testing.T, migrate bool) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()

	admin, err := pgx.Connect(ctx, i.adminDSN)
	if err != nil {
		t.Fatalf("pgtest: connect admin: %v", err)
	}
	defer func() { _ = admin.Close(ctx) }()

	dbName := "test_" + uuid.NewString()[:8] + "_" + uuid.NewString()[9:13]
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+dbName); err != nil {
		t.Fatalf("pgtest: create database %s: %v", dbName, err)
	}

	pool, err := pgxpool.New(ctx, i.baseDSN(dbName))
	if err != nil {
		t.Fatalf("pgtest: connect %s: %v", dbName, err)
	}
	t.Cleanup(func() {
		pool.Close()
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if a, aErr := pgx.Connect(cleanupCtx, i.adminDSN); aErr == nil {
			_, _ = a.Exec(cleanupCtx, "DROP DATABASE IF EXISTS "+dbName+" WITH (FORCE)")
			_ = a.Close(cleanupCtx)
		}
	})

	if migrate {
		if err := migrations.Up(ctx, pool); err != nil {
			t.Fatalf("pgtest: migrate %s: %v", dbName, err)
		}
	}
	return pool
}
