// Package dbtest gives tests an isolated, migrated Postgres schema.
//
// Schemas are pooled per test binary: a schema a test released is emptied and handed to the next test instead of
// being created and migrated again. The package's TestMain must call Run, which drops every pooled schema at exit.
package dbtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mononendev/gtd-review/internal/db"
)

var pool struct {
	mu      sync.Mutex
	url     string
	admin   *pgxpool.Pool
	free    []string
	created []string
	running bool
}

// Run runs the tests of a package that uses New. Call it from TestMain: os.Exit(dbtest.Run(m)).
// Without GTD_REVIEW_TEST_PG it only runs the tests (New then skips or fails them).
func Run(m *testing.M) int {
	url := os.Getenv("GTD_REVIEW_TEST_PG")
	if url == "" {
		return m.Run()
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dbtest:", err)
		return 1
	}
	pool.mu.Lock()
	pool.url, pool.admin, pool.running = url, admin, true
	pool.mu.Unlock()

	code := m.Run()

	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, s := range pool.created {
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{s}.Sanitize()+" CASCADE"); err != nil {
			fmt.Fprintf(os.Stderr, "dbtest: drop schema %s: %v\n", s, err)
		}
	}
	pool.created, pool.free, pool.running = nil, nil, false
	admin.Close()
	return code
}

// New returns a pool on a migrated schema with no rows, taken from the binary's schema pool. The schema goes back
// to the pool at cleanup, after the returned pool is closed. Without GTD_REVIEW_TEST_PG the test is skipped, or
// fails when GTD_REVIEW_REQUIRE_PG=1.
//
// Emptying a schema sets session_replication_role, so the test database user must be a superuser (CI and make db
// use postgres).
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	requireURL(t)
	ctx := context.Background()
	pool.mu.Lock()
	if !pool.running {
		pool.mu.Unlock()
		t.Fatal("dbtest: the package's TestMain must call dbtest.Run")
	}
	var schema string
	if n := len(pool.free); n > 0 {
		schema = pool.free[n-1]
		pool.free = pool.free[:n-1]
	}
	admin := pool.admin
	pool.mu.Unlock()

	if schema != "" {
		if err := reset(ctx, admin, schema); err != nil {
			t.Fatal(err)
		}
	} else {
		schema = newSchemaName(t)
		if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
			t.Fatal(err)
		}
		pool.mu.Lock()
		pool.created = append(pool.created, schema)
		pool.mu.Unlock()
		mp := open(t, schema)
		err := db.Migrate(ctx, mp)
		mp.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := open(t, schema)
	t.Cleanup(func() {
		p.Close()
		pool.mu.Lock()
		pool.free = append(pool.free, schema)
		pool.mu.Unlock()
	})
	return p
}

// NewFresh creates schema t_<random> on GTD_REVIEW_TEST_PG, migrates it, and drops it at cleanup. Use it for tests
// that change DDL or run migrations by hand; such a schema never goes back to the pool.
func NewFresh(t testing.TB) *pgxpool.Pool {
	t.Helper()
	url := requireURL(t)
	ctx := context.Background()
	schema := newSchemaName(t)
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	p := open(t, schema)
	t.Cleanup(func() {
		p.Close()
		admin.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE") //nolint:errcheck
		admin.Close()
	})
	if err := db.Migrate(ctx, p); err != nil {
		t.Fatal(err)
	}
	return p
}

func requireURL(t testing.TB) string {
	t.Helper()
	url := os.Getenv("GTD_REVIEW_TEST_PG")
	if url == "" {
		if os.Getenv("GTD_REVIEW_REQUIRE_PG") == "1" {
			t.Fatal("GTD_REVIEW_TEST_PG is required")
		}
		t.Skip("GTD_REVIEW_TEST_PG not set")
	}
	return url
}

func newSchemaName(t testing.TB) string {
	t.Helper()
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return "t_" + hex.EncodeToString(b[:])
}

// open returns a pool whose search_path is schema.
func open(t testing.TB, schema string) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("GTD_REVIEW_TEST_PG"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// reset deletes every row of schema except the migration records and restarts its sequences.
func reset(ctx context.Context, admin *pgxpool.Pool, schema string) error {
	tx, err := admin.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "SET LOCAL session_replication_role = replica"); err != nil {
		return fmt.Errorf("dbtest: reset %s: %w", schema, err)
	}
	tables, err := names(ctx, tx,
		`select tablename from pg_tables where schemaname = $1 and tablename <> 'schema_migrations'`, schema)
	if err != nil {
		return err
	}
	for _, name := range tables {
		if _, err := tx.Exec(ctx, "DELETE FROM "+pgx.Identifier{schema, name}.Sanitize()); err != nil {
			return fmt.Errorf("dbtest: reset %s.%s: %w", schema, name, err)
		}
	}
	seqs, err := names(ctx, tx,
		`select sequence_name from information_schema.sequences where sequence_schema = $1`, schema)
	if err != nil {
		return err
	}
	for _, name := range seqs {
		if _, err := tx.Exec(ctx, "ALTER SEQUENCE "+pgx.Identifier{schema, name}.Sanitize()+" RESTART"); err != nil {
			return fmt.Errorf("dbtest: reset %s.%s: %w", schema, name, err)
		}
	}
	return tx.Commit(ctx)
}

func names(ctx context.Context, tx pgx.Tx, sql, schema string) ([]string, error) {
	rows, err := tx.Query(ctx, sql, schema)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
