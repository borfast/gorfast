# Setup: dependencies, the jobs package, start and stop

Complete code for the setup described in SKILL.md. Every Go block was built and
tested against River v0.51.2 on Postgres and SQLite. Each block names the file
it belongs in.

- [Dependencies](#dependencies)
- [Opening the database](#opening-the-database)
- [The jobs package](#the-jobs-package)
- [Registering workers](#registering-workers)
- [Start and shutdown in run](#start-and-shutdown-in-run)

## Dependencies

```bash
go get github.com/riverqueue/river@v0.51.2 \
	github.com/riverqueue/river/riverdriver@v0.51.2 \
	github.com/riverqueue/river/riverdriver/riverdatabasesql@v0.51.2 \
	github.com/riverqueue/river/riverdriver/riversqlite@v0.51.2 \
	github.com/riverqueue/river/rivertype@v0.51.2
```

Keep every River module at the same version. `rivermigrate` and `rivertest`
are packages in the main `river` module. River already depends on pgx, so the
pgx `database/sql` driver adds nothing new.

Tested with Go 1.27, pgx v5.11.0, Bun v1.2.18 and `modernc.org/sqlite` v1.59.0.
The code imports `uuid` from the standard library, which Go 1.27 has.

River is still at 0.x, so its API can change between minor versions. Read its
changelog before an upgrade, and run the tests on both databases after it.

## Opening the database

Postgres through pgx's `database/sql` driver, never Bun's `pgdriver`.
`pgdriver` puts query arguments into the SQL text, and it reads an apostrophe
in a SQL `--` comment as the start of a string. River's SQL has such comments,
so its leader election fails, and no retries, periodic jobs or clean-up ever
run. The job itself may still run once, so it looks fine at first.

SQLite with one open connection, which River shares through
`riversqlite.New(db.DB)`. Measured with the example app: the app's writes
stayed under about 60 ms while River completed jobs.

Both drivers use `*sql.Tx`, so the app has one client type,
`*river.Client[*sql.Tx]`, for both databases.

The imports, from `examples/todo/main.go` in the gorfast repository:

```go
	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/dialect/sqlitedialect"
	_ "modernc.org/sqlite"
```

The function, from `examples/todo/main.go` in the gorfast repository:

```go
// openDatabase opens PostgreSQL for a postgres:// URL and a SQLite file otherwise.
// It adds no query hook: Bun inlines arguments, so one would log ciphertext.
func openDatabase(url string) (*bun.DB, string, error) {
	if strings.HasPrefix(url, "postgres://") || strings.HasPrefix(url, "postgresql://") {
		// sql.Open does not parse the URL, so check it here. The parse error is
		// dropped: it holds the URL.
		if _, err := pgx.ParseConfig(url); err != nil {
			return nil, "", errors.New("TODO_DATABASE__URL is not a valid PostgreSQL URL")
		}
		sqldb, err := sql.Open("pgx", url)
		if err != nil {
			return nil, "", fmt.Errorf("opening PostgreSQL: %w", err)
		}
		// More than the 4 hashes, which run inside a transaction, so to-do requests
		// still get a connection; bounded, so a flood cannot use up the server's.
		sqldb.SetMaxOpenConns(10)
		return bun.NewDB(sqldb, pgdialect.New()), "postgres", nil
	}
	sqldb, err := sql.Open("sqlite", url+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, "", fmt.Errorf("opening SQLite: %w", err)
	}
	// Sign-in reads before it writes, so a second connection could fail as busy.
	sqldb.SetMaxOpenConns(1)
	return bun.NewDB(sqldb, sqlitedialect.New()), "sqlite", nil
}
```

`pgx.ParseConfig` checks the URL first, because `sql.Open` does not.

A known cost on Postgres: pgx caches a prepared statement for each query text,
and Bun puts arguments into the text, so almost every query is new. Adding
`default_query_exec_mode=exec` to the URL's query string turns the cache off.

For instant pickup on Postgres, build the driver with
`riverdatabasesql.NewWithPgxListener(db.DB, listenerPool)` in place of
`riverdatabasesql.New(db.DB)` in `newDriver` below, where `listenerPool` is a
separate `*pgxpool.Pool` from `github.com/jackc/pgx/v5/pgxpool` on the same URL.
Without it, River polls.

## The jobs package

`Migrate` runs River's migrations. `NewClient` picks the driver for the
dialect. `SQLTx` takes the `*sql.Tx` out of a `bun.Tx` for `InsertTx`. `Stop`
lets running jobs finish until its context ends, then cancels them.

`internal/jobs/setup.go`:

```go
// Package jobs runs the app's background jobs with River, in the app's own
// database, so a job can be added in the same transaction as the work it follows.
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
```

## Registering workers

River allows one worker per kind, so each email type has its own args type and
worker (see `references/email-worker.md`). A client that has workers also
refuses to insert a kind it has no worker for. Both email workers share one
`RecipientStore` over the `*bun.DB`.

From `internal/jobs/invitation_test.go` (`references/testing.md`):

```go
// emailWorkers registers both email workers on one bundle, as an app does.
func emailWorkers(db bun.IDB, sender jobs.Sender) *river.Workers {
	store := jobs.RecipientStore{DB: db}
	workers := river.NewWorkers()
	river.AddWorker(workers, &jobs.SendEmailWorker{Sender: sender, Recipients: store})
	river.AddWorker(workers, &jobs.SendInvitationWorker{
		Sender:      sender,
		Invitations: jobs.InvitationRecipients{RecipientStore: store, LinkBase: linkBase},
	})
	return workers
}
```

`linkBase` is the start of the invitation URL, such as
`https://app.example.com/invitations/accept?token=`; the token is added after it.

Add the sweep's worker to the same `workers`, where `recipients` is
`jobs.RecipientStore{DB: db}`. From `internal/jobs/sweep_test.go`:

```go
		river.AddWorker(workers, &jobs.SweepWorker{Recipients: recipients})
```

and pass `jobs.SweepJob()` in `river.Config.PeriodicJobs`, as the example
passes `jobs.CleanSessionsJob()` below.

## Start and shutdown in run

The example app starts River after its own migrations. It registers one
worker, `CleanSessionsWorker`, and one periodic job, `CleanSessionsJob`. An
app with email registers its email workers and the sweep the same way.

From `examples/todo/main.go` in the gorfast repository:

```go
	if err := jobs.Migrate(ctx, db, dialect); err != nil {
		return fmt.Errorf("migrating River: %w", err)
	}
	workers := river.NewWorkers()
	river.AddWorker(workers, &jobs.CleanSessionsWorker{Sessions: sessions})
	client, err := jobs.NewClient(db, dialect, &river.Config{
		Logger:       logger,
		Queues:       map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 2}},
		Workers:      workers,
		PeriodicJobs: []*river.PeriodicJob{jobs.CleanSessionsJob()},
	})
	if err != nil {
		return fmt.Errorf("creating the job client: %w", err)
	}
	// Not ctx: cancelling it would cancel running jobs. Only client.Stop ends River.
	if err := client.Start(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("starting the job client: %w", err)
	}
	// On an early return, stop River before the deferred db.Close runs.
	// After a normal shutdown this second Stop does nothing.
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = client.Stop(stopCtx)
	}()
```

`Start` gets `context.WithoutCancel(ctx)`: a cancelled `Start` context stops
River at once and cancels running jobs. The deferred `Stop` covers early
returns, so River stops before the deferred `db.Close` runs.

Shutdown, after the signal context ends. From `examples/todo/main.go` in the
gorfast repository:

```go
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutting down: %w", err)
	}
	if err := client.Stop(shutdownCtx); err != nil {
		return fmt.Errorf("stopping the job client: %w", err)
	}
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serving: %w", err)
	}
	return nil
```

The order is HTTP first (no new requests, so no new jobs), then River, then the
database (the deferred `db.Close`). To cancel jobs that are still running when
the time limit ends, call `jobs.Stop(shutdownCtx, client)` in place of
`client.Stop(shutdownCtx)`. A cancelled job goes back to `available` and runs
again after the next start. River does not count that try only when the worker returns the context's
error. `deliver` returns the `Sender`'s own error, and `net/smtp` takes no
context, so with that `Sender` the try counts.
