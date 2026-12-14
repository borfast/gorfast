---
name: running-background-jobs
description: Use when a Go app built with gorfast must do work outside the request, such as sending email, invitations or reminders, retrying a failed call to another service, or running an hourly or daily task, on Postgres or SQLite. Also use when adding, reviewing or debugging River (riverqueue) jobs, workers, retries, MaxAttempts, JobCancel, periodic jobs, or a job queue that must survive a restart.
---

# Running Background Jobs

## Overview

Use [River](https://riverqueue.com) v0.51.2 directly. River keeps jobs in the
app's own database, so a job survives a restart and can be added in the same
transaction as its data. The app writes a small `internal/jobs` package, given
in full in the references.

**Core rules:** a job's arguments hold only IDs; every job is safe to run
twice; and when a job fails for good, the app's own tables record it.

## When to Use

Sending email after a request, work that must survive a restart, retrying a
call to another service, or hourly and daily tasks. Not for work the response
must wait for.

## Delivery is at least once

If the app stops after a job's work but before River marks it done, the job
runs again. So every worker first checks whether its work is already done (for
email: the recipient is already `sent`).

One gap cannot be closed: the mail server accepts the email, then the app stops
before `MarkSent`. The next try sends it again. A rare duplicate email is
accepted; a lost one is not.

`UniqueOpts` stops a second copy of a job from being added; see
`references/enqueue.md` for which copies it blocks. It does not make running
twice safe.

## Add the job in the same transaction

In `data.Runner`'s `bind`, the `bun.IDB` is a `bun.Tx` whose `Tx` field is the
`*sql.Tx` River's `InsertTx` needs. `bind` builds a small `Jobs` interface from
it (`NewJobs(client, tx)`) and puts it in the repositories struct. Services call
`Jobs.SendEmail(ctx, recipientID)` and never see River or Bun. If the
transaction rolls back, the job is never added. To queue invitations, add
`SendInvitation` the same way (`references/enqueue.md`).

Never use `client.Insert` (no transaction) for a job that follows a write. If
the app stops between the commit and the insert, the job is lost; if the insert
comes first and the write rolls back, the job runs for a row that does not exist.

## Arguments hold IDs only

River stores arguments as plain-text JSON and keeps them after the job ends:

| Job state | Kept by default |
|---|---|
| `completed` | 24 hours |
| `cancelled` | 24 hours |
| `discarded` | 7 days |

So arguments never hold an address, subject, body, name or secret. The email
lives in an app table (`email_recipients`) and the worker loads it by ID. For
invitation tokens, see "Invitations" in `references/email-worker.md`.

## Retry rules

River's default is 25 tries. After the n-th failure it waits about n⁴ seconds,
so the last try comes about 3 weeks after the first. That is too long for email.

| What happened | Worker returns | Result |
|---|---|---|
| Sent | the result of `MarkSent` | `completed` |
| Already `sent` when loaded | `nil` | `completed`, nothing sent |
| Recipient row gone (`sql.ErrNoRows`) | `river.JobCancel(err)` | `cancelled` now, nothing sent |
| Network error, timeout, SMTP 4xx, any 5xx except 550, 551, 553 | the error | River tries again later |
| SMTP 550, 551 or 553 | `MarkFailed`, then `river.JobCancel(err)` | `cancelled` now; the app shows `failed` |
| Any error on the last try | the error, joined with `MarkFailed` | `discarded`; the app shows `failed` |
| `ctx` ended (shutdown or timeout) | the error joined with `ctx.Err()`, no `MarkFailed` | River runs it again (a shutdown gives the try back); the sweep covers the last try |

**12 tries for email** (`MaxAttempts: 12`): the last try is about 11 hours
after the first. An email 11 hours late is still useful; one days late is not.
Pick the number from how long the result stays useful.

**Only 550, 551 and 553 are permanent.** They reject one recipient. Other 5xx
replies, such as 530 (STARTTLS required), 535 (wrong password) or 554 (relay
refused), usually mean the app's own SMTP setup is wrong. If those cancelled
the job, one wrong password would fail every queued email at once. Retried,
they give the operator about 11 hours to fix the setup.

**Decide from the real error.** `IsPermanent` uses `errors.As` to find the
`*textproto.Error` that `net/smtp` returns, and reads its code. It never parses
error text, and it does not depend on callers wrapping a sentinel error.

## A final failure is recorded by the app

River's `discarded` state is for debugging; users cannot see it. So the worker
writes `failed` and the reason to the app's own row (`email_recipients.status`)
when it cancels and on the last try. `MarkFailed` changes only a row still
`queued`, so a second call does nothing and it never overwrites `sent`.

**The sweep** records failures the worker never saw. If the app crashes during
the last try, River discards the job later without running the worker again.
`SweepJob` runs every hour and at start, lists every `discarded` and
`cancelled` job of each email kind, and calls `MarkFailed`. When you add an
email kind, add it to the sweep's `Kinds(...)`.

Cases to know:

- **`MarkSent` fails after a send.** An early try sends again (an accepted
  duplicate); on the last try the sweep marks a delivered email `failed`.
- **A "resend" feature** that queues a new job for the same recipient row: the
  old discarded job (kept 7 days) makes the sweep mark it `failed` while the new
  job waits. Resend with a new row, or delete the old job first.
- **A timeout on the last try.** The worker returns without `MarkFailed`;
  the sweep records it within an hour.

## One worker per kind

`river.AddWorker` panics on a second worker for a kind. So each email type has
its own kind (`send_email`, `send_invitation`), and each worker calls the shared
`deliver`, so every kind has the same retry rules.

## Databases

**Postgres.** Open the `*sql.DB` with pgx's `database/sql` driver
(`github.com/jackc/pgx/v5/stdlib`) and Bun's `pgdialect`. Never use Bun's
`pgdriver` with River: River's leader election fails on it, so no retries,
periodic jobs or clean-up ever run. River polls for new jobs unless you add a
listener (see `references/setup.md`).

**SQLite.** Keep `SetMaxOpenConns(1)`; River shares the same `*sql.DB`. With
one connection, a second query started while a transaction holds the
connection waits for ever. So the worker reads and writes through the
`*bun.DB`, never inside a transaction held across the send.

## Start and stop

Start-up: the app's migrations, `jobs.Migrate`, then
`client.Start(context.WithoutCancel(ctx))`. Never pass the signal context: when
the `Start` context is cancelled, River stops at once and cancels running jobs.

Shutdown order:

1. `srv.Shutdown`: no new requests, so no new jobs.
2. `jobs.Stop` with a time limit: running jobs may finish, then are cancelled.
3. Close the database.

A deferred `jobs.Stop` covers early returns; a second `Stop` does nothing.
Cancelling cannot interrupt a `net/smtp` send, which ignores ctx. River gives a
stopped try back only if the error holds `ctx.Err()`, so `deliver` adds it.

## Implementation

- **`references/setup.md`**: dependencies, opening the database, start and stop.
- **`references/enqueue.md`**: `Jobs`, `bind`, `UniqueOpts`.
- **`references/email-worker.md`**: the worker, invitations, the sweep.
- **`references/testing.md`**: tests on both databases.

## Common Mistakes

| Mistake | Fix |
|---|---|
| To, subject or body in job args | Args hold the recipient ID; the email lives in an app table |
| `MaxAttempts` with no reason, or River's 25 | 12 for email: last try about 11 hours after the first |
| Final failure seen only as River's `discarded` state | `MarkFailed` on cancel and on the last try |
| No sweep | `SweepJob` every hour, listing every email kind |
| Permanent only if the caller wraps a sentinel error | `IsPermanent` reads the SMTP code from the real error |
| Bun's `pgdriver` on Postgres | pgx's `database/sql` driver |
| `client.Start(ctx)` with the signal context | `client.Start(context.WithoutCancel(ctx))` |

## Checklist

- [ ] Postgres through pgx's `stdlib` driver; SQLite with `SetMaxOpenConns(1)`
- [ ] Start: migrations, `jobs.Migrate`, `client.Start(context.WithoutCancel(ctx))`
- [ ] Shutdown: HTTP, then `jobs.Stop` with a time limit, then the database
- [ ] Jobs added with `InsertTx` in the same transaction as their data
- [ ] Args hold IDs only: no address, text, name or secret
- [ ] `MaxAttempts` from how long the result stays useful (12 for email)
- [ ] Permanent only for SMTP 550, 551, 553, read from the real error
- [ ] Final failure written to the app's row; `MarkFailed` changes only `queued` rows
- [ ] Every worker checks whether its work is done; `UniqueOpts` where one copy is enough
- [ ] Sweep registered, listing every email kind; one kind per email type
- [ ] Tests run on both databases
