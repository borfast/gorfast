---
name: running-background-jobs
description: Use when a Go app built with gorfast must do work outside the request, such as sending email, invitations or reminders, retrying a failed call to another service, or running an hourly or daily task, on Postgres or SQLite. Also use when adding, reviewing or debugging River (riverqueue) jobs, workers, retries, MaxAttempts, JobCancel, periodic jobs, or a job queue that must survive a restart.
---

# Running Background Jobs

## Overview

Use [River](https://riverqueue.com) v0.51.2 directly. River keeps jobs in
tables in the app's own database, so a job survives a restart and can be added
in the same transaction as the data it belongs to. Gorfast has no jobs package:
the app writes a small `internal/jobs` package, and the references give all of
it, tested on Postgres and SQLite.

**Core rules:** a job's arguments hold only IDs; every job is safe to run
twice; and when a job fails for good, the app's own tables record it.

## When to Use

- Sending email (invitations, account mail, payment reminders) after a request
- Any work that must still happen if the app restarts
- Retrying a call to another service
- Hourly or daily tasks, such as deleting expired rows

Skip it for work the response must wait for.

## Delivery is at least once

River marks a job done after its worker returns. If the app stops after the
work but before that mark, the job runs again. So every worker first checks
whether its work is already done (for email: the recipient is already `sent`).

One gap cannot be closed: the mail server accepts the email, then the app stops
before `MarkSent`. The next try sends it again. A rare duplicate email is
accepted; a lost one is not.

Where only one copy of a job should be waiting at a time, set `UniqueOpts` in
the job's `InsertOpts` (for example `river.UniqueOpts{ByArgs: true}`). That
stops a second copy from being added. It does not make running twice safe.

## Add the job in the same transaction

Inside `data.Runner.Run`, `bind` gets a `bun.IDB` that is a `bun.Tx`. Its `Tx`
field is the `*sql.Tx` that River's `InsertTx` needs. The app defines a small
`Jobs` interface, builds it in `bind` with `NewJobs(client, tx)`, and puts it in
its repositories struct. Services call `Jobs.SendEmail(ctx, recipientID)` and
never see River or Bun. If the transaction rolls back, the job is never added.

Never use `client.Insert` (no transaction) for a job that follows a write. If
the app stops between the commit and the insert, the job is lost; if the insert
comes first and the write rolls back, the job runs for a row that does not exist.

The reference `Jobs` has only `SendEmail`. Add `SendInvitation` the same way:
a method on the interface and on `riverJobs` that inserts `SendInvitationArgs`.

## Arguments hold IDs only

River stores arguments as plain-text JSON and keeps them after the job ends:

| Job state | Kept by default |
|---|---|
| `completed` | 24 hours |
| `cancelled` | 24 hours |
| `discarded` | 7 days |

So arguments never hold an email address, subject, body, name or secret. The
email lives in an app table (`email_recipients`) and the worker loads it by ID.
From `internal/jobs/email.go` (`references/email-worker.md`):

```go
// SendEmailArgs holds only the recipient's ID. River keeps args as plain JSON,
// so the address, subject and text stay in the app's tables.
type SendEmailArgs struct {
	RecipientID uuid.UUID
}

func (SendEmailArgs) Kind() string { return "send_email" }

// InsertOpts allows 12 tries: the last is about 11 hours after the first.
// An email later than that is no use, and River's default of 25 tries takes 3 weeks.
func (SendEmailArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 12}
}
```

An invitation link token is a secret, so it is made inside the job: each try
makes a new token, stores only its SHA-256 hash, and puts the token in the
email. Only the newest link works. The reference leaves out two things a real
app adds: an expiry on the token, and deleting it when the invitation is
accepted.

## Retry rules

River's default is 25 tries. After the n-th failure it waits about n⁴ seconds,
so the last try comes about 3 weeks after the first. That is too long for email.

| What happened | Worker returns | Result |
|---|---|---|
| Sent | the result of `MarkSent` | `completed` |
| Already `sent` when loaded | `nil` | `completed`, nothing sent |
| Network error, timeout, SMTP 4xx, any 5xx except 550, 551, 553 | the error | River tries again later |
| SMTP 550, 551 or 553 | `MarkFailed`, then `river.JobCancel(err)` | `cancelled` now; the app shows `failed` |
| Any error on the last try | the error, joined with `MarkFailed` | `discarded`; the app shows `failed` |
| `ctx` ended (shutdown or timeout) | the error, no `MarkFailed` | River runs it again; the sweep covers the last try |

**12 tries for email** (`MaxAttempts: 12`). The last try is about 11 hours
after the first (the waits after failures 1 to 11 add up to about 40,000
seconds). An email 11 hours late is still useful; one that comes days later is
not. Pick the number from how long the job's result stays useful, not by habit.

**Only 550, 551 and 553 are permanent.** They reject one recipient (no such
mailbox, user not local, bad address). Other 5xx replies, such as 530
(STARTTLS required), 535 (wrong password) or 554 (relay refused), usually mean
the app's own SMTP setup is wrong. If those cancelled the job, one wrong
password would fail every queued email at once. Retried, they give the operator
about 11 hours to fix the setup, and each email still fails on its last try.

**Decide from the real error.** `IsPermanent` uses `errors.As` to find the
`*textproto.Error` that `net/smtp` returns, and reads its code. It never parses
error text, and it does not depend on callers wrapping a sentinel error. A
`Sender` for an HTTP email API must return errors that `IsPermanent` (or your
own version of it) can classify the same way. The stored reason is
`err.Error()`, which for a `textproto.Error` quotes the text: `550 "no such user"`.

## A final failure is recorded by the app

River's `discarded` state is for debugging. People and the app cannot see it.
So the worker writes `failed` and the reason to the app's own row
(`email_recipients.status`) when it cancels and on the last try. `MarkFailed`
changes only a row still `queued`, so a second call does nothing and it never
overwrites `sent`.

**The sweep** records failures the worker never saw. If the app crashes during
the last try, River discards the job later without running the worker again.
`SweepJob` runs every hour and once at start. It lists every `discarded` and
`cancelled` job of each email kind and calls `MarkFailed`. It sees each job
many times within the 7 days River keeps it. When you add an email kind, add it
to the sweep's `Kinds(...)`.

Cases to know:

- **`MarkSent` fails after a send.** On an early try, the job retries and sends
  again (an accepted duplicate). On the last try, the job is discarded and the
  sweep marks a delivered email `failed`.
- **A "resend" feature.** If it queues a new job for the same recipient row,
  the old discarded job (kept 7 days) makes the sweep mark the recipient
  `failed` while the new job waits. Resend with a new recipient row, or delete
  the old job first.
- **A timeout on the last try.** The worker returns without `MarkFailed`;
  the sweep records it within an hour.

## One worker per kind

River allows one worker per kind: `river.AddWorker` panics on a second. Each
email type has its own args type and kind (`send_email`, `send_invitation`),
and each worker calls the shared `deliver` function, so every kind follows the
same retry rules. A client that has workers refuses to insert a kind it has no
worker for.

## Databases

Both drivers use `*sql.Tx`, so the app has one client type,
`*river.Client[*sql.Tx]`, for both databases.

**Postgres.** Open the `*sql.DB` with pgx's `database/sql` driver
(`sql.Open("pgx", url)`, importing `github.com/jackc/pgx/v5/stdlib`) and give it
to Bun with `pgdialect`. Never use Bun's `pgdriver` with River. It puts query
arguments into the SQL text, and it reads an apostrophe in a SQL `--` comment
as the start of a string. River's SQL has such comments, so its leader election
fails, and no retries, periodic jobs or clean-up ever run. The job itself may
still run once, so it looks fine at first.

- `riverdatabasesql.New(db.DB)` polls for new jobs, because `database/sql` has
  no LISTEN/NOTIFY. For instant pickup, use
  `riverdatabasesql.NewWithPgxListener(db.DB, pool)` with a separate
  `*pgxpool.Pool`.
- Known cost: pgx caches a prepared statement for each query text, and Bun puts
  arguments into the text, so almost every query is new. Adding
  `default_query_exec_mode=exec` to the URL turns the cache off.

**SQLite.** Keep `SetMaxOpenConns(1)`. River shares the same `*sql.DB` through
`riversqlite.New(db.DB)`. Measured: the app's writes stayed under about 60 ms
while River completed jobs. With one connection, a second query started while a
transaction holds the connection waits for ever. So the worker reads and
writes through the `*bun.DB`, never inside a transaction held across the send.

## Start and stop

Start-up order: the app's migrations, then River's (`jobs.Migrate`, safe to run
every time), then register workers, create the client, and start it with
`client.Start(context.WithoutCancel(ctx))`. Never pass the signal context: when
the context given to `Start` is cancelled, River stops at once and cancels the
jobs that are running.

Shutdown order:

1. `srv.Shutdown`: no new requests, so no new jobs.
2. `jobs.Stop` with a time limit: running jobs may finish. After the limit
   they are cancelled and go back to `available`, and that try does not count
   toward `MaxAttempts`.
3. Close the database.

Add a deferred `client.Stop` so an early return also stops River before the
database closes. A second `Stop` does nothing.

## Testing notes

- Test workers on real SQLite and Postgres. `rivertest.Worker` runs one job
  inside the test's transaction, with no started client.
- After the first temporary failure the job is `available`, not `retryable`:
  River stores a retry due within 5 seconds as `available`. Later retries are
  `retryable`.
- Postgres returns args as `jsonb`, with spaces. Compact the JSON before
  comparing.

## Implementation

- **`references/setup.md`**: dependencies, opening the database, the `jobs`
  package core (`Migrate`, `NewClient`, `Stop`), and wiring start and shutdown
  into `run`.
- **`references/enqueue.md`**: the `Jobs` interface, `bind`, and adding a job
  from a service.
- **`references/email-worker.md`**: the email args, worker and retry rules,
  the recipients table, invitations, and the sweep.
- **`references/testing.md`**: the full test suite for both databases.

## Common Mistakes

| Mistake | Fix |
|---|---|
| To, subject or body in job args | Args hold the recipient ID; the email lives in an app table |
| `MaxAttempts` with no reason, or River's 25 | 12 for email: last try about 11 hours after the first |
| Final failure seen only as River's `discarded` state | `MarkFailed` on cancel and on the last try |
| No sweep | `SweepJob` every hour, listing every email kind |
| Permanent only if the caller wraps a sentinel error | `IsPermanent` reads the SMTP code from the real error |
| Every 5xx treated as permanent | Only 550, 551, 553; the rest retry |
| `client.Insert` after the commit | `InsertTx` through `Jobs`, built in `bind` |
| `client.Start(ctx)` with the signal context | `client.Start(context.WithoutCancel(ctx))` |
| Bun's `pgdriver` on Postgres | pgx's `database/sql` driver |
| Two workers for one kind | Each email type gets its own kind |

## Checklist

- [ ] Postgres opened with pgx's `stdlib` driver; SQLite with `SetMaxOpenConns(1)`
- [ ] `jobs.Migrate` runs at start-up, after the app's migrations
- [ ] `client.Start(context.WithoutCancel(ctx))`
- [ ] Shutdown: HTTP, then `jobs.Stop` with a time limit, then the database
- [ ] Jobs added with `InsertTx` in the same transaction as their data
- [ ] Args hold IDs only: no address, text, name or secret
- [ ] `MaxAttempts` set from how long the result stays useful (12 for email)
- [ ] Permanent errors decided from the real error: SMTP 550, 551, 553 only
- [ ] Final failure written to the app's own row, on cancel and on the last try
- [ ] `MarkFailed` changes only rows still `queued`
- [ ] Every worker checks whether its work is done before doing it
- [ ] `UniqueOpts` where only one copy should wait
- [ ] Sweep registered as a periodic job, listing every email kind
- [ ] One args type and kind per email type
- [ ] Tests run on both databases
