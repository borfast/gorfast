// Package jobs runs River background jobs on the to-do's database, Postgres or
// SQLite, so a job can be inserted in the same transaction as the work it follows.
package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/riverdriver/riversqlite"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/uptrace/bun"
)

// Migrate runs River's migrations up. Running it again does nothing.
func Migrate(ctx context.Context, db *bun.DB, dialect string) error {
	driver, err := newDriver(db, dialect)
	if err != nil {
		return err
	}
	migrator, err := rivermigrate.New(driver, nil)
	if err != nil {
		return fmt.Errorf("jobs: creating the River migrator: %w", err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return fmt.Errorf("jobs: migrating River: %w", err)
	}
	return nil
}

// NewClient returns a River client over db, using the driver for dialect
// ("postgres" or "sqlite").
func NewClient(db *bun.DB, dialect string, cfg *river.Config) (*river.Client[*sql.Tx], error) {
	driver, err := newDriver(db, dialect)
	if err != nil {
		return nil, err
	}
	return river.NewClient(driver, cfg)
}

// SQLTx returns the *sql.Tx inside a bun.Tx, for River's InsertTx.
func SQLTx(tx bun.IDB) (*sql.Tx, error) {
	btx, ok := tx.(bun.Tx)
	if !ok {
		return nil, fmt.Errorf("jobs: %T is not a bun.Tx", tx)
	}
	return btx.Tx, nil
}

// Stop ends River at shutdown, after the HTTP server and before the database closes.
// Running jobs may finish until ctx ends; then they are cancelled and River runs them again later.
func Stop(ctx context.Context, c *river.Client[*sql.Tx]) error {
	err := c.Stop(ctx)
	if err == nil {
		return nil
	}
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(fmt.Errorf("jobs: stopping River: %w", err), c.StopAndCancel(cancelCtx))
}

func newDriver(db *bun.DB, dialect string) (riverdriver.Driver[*sql.Tx], error) {
	switch dialect {
	case "postgres":
		return riverdatabasesql.New(db.DB), nil
	case "sqlite":
		return riversqlite.New(db.DB), nil
	default:
		return nil, fmt.Errorf("jobs: unknown dialect %q", dialect)
	}
}
