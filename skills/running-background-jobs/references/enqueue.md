# Adding a job in the same transaction

Complete code for adding jobs through `data.Runner`, as described in SKILL.md.
Built and tested against River v0.51.2 on Postgres and SQLite.

## The Jobs interface

Services see only `Jobs`. `NewJobs` builds it from the transaction that
`data.Runner` passes to `bind`, so every job is added with `InsertTx` in that
transaction. A rollback removes the job too.

`internal/jobs/enqueue.go`:

```go
package jobs

import (
	"context"
	"database/sql"
	"uuid"

	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

// Jobs adds background jobs. Services get it from their repositories, so the
// job is added in the service's transaction and never sees River or Bun.
type Jobs interface {
	SendEmail(ctx context.Context, recipientID uuid.UUID) error
}

// NewJobs returns the Jobs for tx. Call it in the data.Runner's bind function,
// so a rollback removes the jobs too.
func NewJobs(c *river.Client[*sql.Tx], tx bun.IDB) (Jobs, error) {
	sqlTx, err := SQLTx(tx)
	if err != nil {
		return nil, err
	}
	return riverJobs{client: c, tx: sqlTx}, nil
}

type riverJobs struct {
	client *river.Client[*sql.Tx]
	tx     *sql.Tx
}

func (j riverJobs) SendEmail(ctx context.Context, recipientID uuid.UUID) error {
	_, err := j.client.InsertTx(ctx, j.tx, SendEmailArgs{RecipientID: recipientID}, nil)
	return err
}
```

`SendEmail` takes the recipient's ID, never the address or the text. The
`email_recipients` row holds those (see `references/email-worker.md`).

To queue invitations through `data.Runner`, add `SendInvitation(ctx,
recipientID)` to `Jobs`, and a method on `riverJobs` that inserts
`SendInvitationArgs{RecipientID: recipientID}` with `InsertTx`, as `SendEmail`
does.

## Building Jobs in bind

The app's repositories struct holds `Jobs` beside its other repositories, and
`bind` builds it for each transaction. In the tests the struct is called
`repos` and holds only `Jobs`; a real app adds its other repositories.

From `internal/jobs/enqueue_test.go` (`references/testing.md`):

```go
// repos is what bind builds for each transaction, as an app's repositories struct.
type repos struct {
	Jobs jobs.Jobs
}

func runner(db *bun.DB, client *river.Client[*sql.Tx]) *data.BunRunner[repos] {
	return data.NewBunRunner(db, func(tx bun.IDB) (repos, error) {
		j, err := jobs.NewJobs(client, tx)
		if err != nil {
			return repos{}, err
		}
		return repos{Jobs: j}, nil
	})
}
```

## Adding a job from a service

The service writes its rows and calls `Jobs` inside the same `Run`. In a real
service, the same function first inserts the `email_recipients` row through its
repository, then calls `SendEmail` with that row's ID. From
`internal/jobs/enqueue_test.go`:

```go
		err := runner(db, client).Run(t.Context(), func(ctx context.Context, r repos) (error, error) {
			return nil, r.Jobs.SendEmail(ctx, id)
		})
```

The function passed to `Run` returns `(outcome, err error)`: both are errors.
A non-nil `err` rolls back and `Run` returns it; otherwise `Run` commits and
returns the commit error, or else `outcome` (see `data/runner.go`). So
`(outcome, nil)` keeps writes that must survive an expected failure, and
`(nil, err)` rolls back. `TestNewJobsRollsBack` in `references/testing.md` proves
that a rollback leaves no job, on both databases.

## Only one copy waiting

Where a second copy of a job must not be added, set `UniqueOpts` in the args
type's `InsertOpts`, beside `MaxAttempts`. With
`UniqueOpts: river.UniqueOpts{ByArgs: true}`, River skips the insert while a
job of the same kind with the same args is waiting, running, or completed and
still kept (24 hours by default). It fits a job whose args name the thing
itself, such as a report job whose args hold a `UnitID`: a second request for
the same unit's report adds nothing while the first is kept. It does not fit `SendEmailArgs`, whose `RecipientID` is a
new row each time. For "at most one per period", add `ByPeriod` (for example
24 hours) to a job whose args hold a stable ID, such as the person's. `UniqueOpts` stops a second insert; the worker must still
be safe to run twice.
