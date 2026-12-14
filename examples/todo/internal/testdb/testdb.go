// Package testdb opens the example's databases for tests the way main's
// openDatabase does: SQLite through modernc.org/sqlite and Postgres through
// pgx. SQLite always runs. Postgres runs when GORFAST_TEST_POSTGRES_DSN is set.
// It applies no migrations: tests call storage.Apply, as main does.
package testdb

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/dialect/sqlitedialect"
	_ "modernc.org/sqlite"
)

// PostgresDSNEnv names the environment variable holding a Postgres DSN.
// Without it the Postgres subtests skip rather than fail.
const PostgresDSNEnv = "GORFAST_TEST_POSTGRES_DSN"

// Each runs fn once per available dialect, as a subtest named for the dialect.
func Each(t *testing.T, fn func(t *testing.T, db *bun.DB)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		fn(t, openSQLite(t))
	})

	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv(PostgresDSNEnv)
		if dsn == "" {
			t.Skipf("%s not set, skipping Postgres", PostgresDSNEnv)
		}
		fn(t, openPostgres(t, dsn))
	})
}

// openSQLite opens a temporary SQLite file with openDatabase's options.
func openSQLite(t *testing.T) *bun.DB {
	t.Helper()

	sqldb, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "test.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("opening sqlite: %v", err)
	}
	sqldb.SetMaxOpenConns(1)
	db := bun.NewDB(sqldb, sqlitedialect.New())
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// openPostgres gives each test its own schema, set as the search_path, so
// tests never collide and cleanup is a single DROP.
func openPostgres(t *testing.T, dsn string) *bun.DB {
	t.Helper()

	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("opening postgres: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	h := fnv.New32a()
	_, _ = h.Write([]byte(t.Name()))
	schema := fmt.Sprintf("todo_test_%d_%d", os.Getpid(), h.Sum32())
	ctx := t.Context()
	for _, stmt := range []string{"DROP SCHEMA IF EXISTS " + schema + " CASCADE", "CREATE SCHEMA " + schema} {
		if _, err := admin.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("creating schema: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.WithoutCancel(ctx), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	})

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parsing %s: %v", PostgresDSNEnv, err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	sqldb, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatalf("opening postgres: %v", err)
	}
	sqldb.SetMaxOpenConns(10)
	db := bun.NewDB(sqldb, pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	return db
}
