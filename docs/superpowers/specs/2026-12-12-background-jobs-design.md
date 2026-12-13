# Background jobs with River

## Intent

Applications built with gorfast need a durable job queue. The first user is
the condominium app (`github.com/borfast/condo`), which sends email (invitations,
account mail, payment reminders) through an in-memory queue in
`internal/mail/queue.go`. That queue never retries, and a restart loses every
job still in it. Its reminders design says: "A persistent job queue is a
separate discussion." This is that discussion.

The question Raúl asked: when should a failed job be retried, and how are jobs
stored so they survive a restart?

## Decision (Raúl's)

- Use [River](https://github.com/riverqueue/river) instead of writing a queue.
  It is a solved problem.
- Gorfast adds **no `jobs` package and no jobs interface**. Applications use
  River directly. Gorfast adds a skill that shows how, and uses River in the
  example app.

## Goals

- A skill, `gorfast:running-background-jobs`, that shows how to use River in
  a gorfast application on Postgres and SQLite, with Bun.
- The skill shows how to add a job in the same transaction as the data it
  belongs to, through `data.Runner.Run`.
- The skill gives clear retry rules, with email as the worked case.
- The example app (`examples/todo`) uses River for real work, so the setup is
  proven by running code and tests.
- Section 7 of `2026-09-27-gorfast-design.md` says "use River" and why.

## Non-goals

- A gorfast `jobs` package, interface, adapter or conformance suite.
- Redis, RabbitMQ or any other backend.
- Moving the condo app to River. That is separate work in the condo repo,
  which uses this skill.
- River Pro features, and River UI (River's web dashboard).
- A gorfast `mail` package. It stays in the roadmap as before.

## Anti-goals

These make the work a failure even if it runs:

- A job is lost because the app restarted.
- Personal data or secrets are stored in job arguments as plain text.
- A job fails for good and nobody can see it, except in a log line.
- An email is retried for days, so it arrives when it no longer makes sense.
- The skill's Go code does not compile or does not work on one of the two
  databases.

## Constraints

- Gorfast supports Postgres and SQLite, through Bun (`database/sql`). The
  condo app opens Postgres with Bun's `pgdriver`; the example app now opens it
  with pgx's driver (see Drivers). Both open SQLite with `modernc.org/sqlite`. SQLite runs with `SetMaxOpenConns(1)`.
- River is at v0.51.2 (2026-11-09). It is still 0.x, so its API can change.
  Licence MPL-2.0.
- Doctrine rule 8: storage tests run against real Postgres and SQLite, never
  mocks.
- CLAUDE.md: Go code in a skill must compile against the real dependencies.
  Skill directories are verb-first. The `description` says only when to use
  the skill. Long code goes under `references/`.

## Approaches considered

1. **River, used directly; gorfast adds a skill and an example (chosen).**
   No new API to keep stable. Apps keep every River feature (unique jobs,
   periodic jobs, per-job retry rules). Apps can pick another queue, since
   gorfast does not depend on one.
2. **A gorfast `jobs` interface with a River adapter and a conformance suite.**
   This is what doctrine rules 2 and 3 ask for when gorfast defines a
   contract. Rejected for now: it hides most of River's features, and no app
   needs to change queues. The design's own rule (section 8) is to build
   nothing before a real user needs it. Reopen this if an app needs a second
   backend.
3. **Faktory.** A separate server that stores jobs in Redis. Rejected: every
   install must run another server, a job cannot share a transaction with the
   app's data, and the licence is AGPL.
4. **Write our own queue** (the old section 7 plan: own worker loop, retries,
   `SKIP LOCKED` backend). Rejected: River already does this.

## How River fits gorfast

### Storage and delivery

River stores jobs in tables in the app's own database, created by River's
migrations (`rivermigrate`). A job that was not finished when the app stopped
runs again after a restart.

Delivery is **at least once**. If the app stops after a job did its work but
before River records it as done, the job runs again. So every job must be
safe to run twice. For email this means: a person can, rarely, get the same
email twice. No email is lost. (Raúl agreed that a duplicate is better than a
lost reminder or invitation.)

### Drivers

- Postgres: open the `*sql.DB` with pgx's driver (`github.com/jackc/pgx/v5/stdlib`),
  not Bun's `pgdriver` (Raúl's decision, 2026-12-13). `pgdriver` puts query
  arguments into the SQL text, and its parser reads an apostrophe inside a
  `--` comment as the start of a string. River's SQL has such comments, so
  its leader election and bulk inserts fail, and no retries, periodic jobs or
  clean-up run. River already depends on pgx, so nothing new is installed.
- Postgres: `riverdatabasesql.New(sqldb)` on the same `*sql.DB` that Bun uses.
  This driver polls for new jobs, because `database/sql` has no
  LISTEN/NOTIFY. `riverdatabasesql.NewWithPgxListener` adds instant pickup with
  a separate pgx pool; the skill mentions it as an option.
- SQLite: `riversqlite.New(sqldb)` on the same `*sql.DB`, which must have one
  open connection.
- Both drivers use `*sql.Tx`, so app code uses one type,
  `*river.Client[*sql.Tx]`, for both databases.

### Adding a job in the same transaction

Inside `data.Runner.Run`, the `bind` function receives the Bun transaction as
`bun.IDB`. It is a `bun.Tx`, whose `Tx` field is the `*sql.Tx` that River's
`InsertTx` needs. The skill's pattern:

- The app defines a small interface for adding jobs (for example
  `Jobs.SendInvitation(ctx, invitationID)`) and puts it in its repositories
  struct, like any other repository.
- `bind` builds the River-backed implementation from the transaction.
- Services call it and never see River or Bun, as doctrine rule 2 asks.

If the transaction rolls back, the job is never added. That is the main reason
to keep jobs in the app's database.

### Retry rules the skill recommends

River's default: after the n-th failure it waits n⁴ seconds (±10%), up to 25
tries (about 3 weeks). That is too long for email. The skill recommends:

- **Temporary failure** (network error, timeout, SMTP 4xx): return the error.
  River tries again later.
- **Permanent failure** (changed 2026-12-13 during the build): only the
  recipient-level SMTP codes 550, 551 and 553. Return `river.JobCancel(err)`.
  Other 5xx (such as 530, 535, 554) usually mean the app's own mail setup is
  wrong, so they retry and are marked failed on the last try. A wrong SMTP
  password then does not cancel every email at once.
- **At most 12 tries for email** (`MaxAttempts: 12`). The last try is about
  11 hours after the first. An email that late is still useful; one sent
  days later is not.
- **A final failure must be visible to the app**, not only in a log. The job
  records it (for example the condo app's reminder status `failed`) on its
  last try or when it cancels. River also keeps discarded jobs for 7 days by
  default, which is for debugging, not for showing to users.
- **A failure the worker never sees is caught too** (my call). If the app
  stops during the last try, River can discard the job later without running
  the worker's code. The skill adds an hourly periodic job that finds
  discarded jobs of each kind that has a failure record and records the
  failure. It must be safe to run twice, and must finish well inside the
  7-day retention.

### Job arguments

- Arguments hold IDs only. The job reads the data when it runs.
- River stores arguments as JSON in plain text, and keeps finished jobs
  (24 hours by default) and failed jobs (7 days). So no email text, personal
  data or secret goes in arguments.
- A job that needs a secret (for example an invitation link token) must not
  store it in plain text. The skill says how: store it encrypted with `crypt`,
  or create the secret inside the job. The skill picks one and explains it.

### Safe to run twice

- The job checks whether its work is already done before it does it (for
  example: the reminder recipient is already `sent`).
- Where only one copy of a job should be waiting, use River's `UniqueOpts`.
- The skill states that the gap between "mail server accepted" and "marked
  sent" cannot be closed, so a duplicate is possible and accepted.

### Start, stop and migrations

- At start-up: run the app's migrations and River's (`rivermigrate`), then
  start the River client.
- At shutdown: stop HTTP first, then `client.Stop(ctx)` with a time limit so
  running jobs can finish, then close the database.

### Tests

- Workers are tested against real Postgres and SQLite (doctrine rule 8),
  with River's `rivertest` helpers where they help.

## The skill

`skills/running-background-jobs/`:

- `SKILL.md`: when to use it, the concepts above (at least once, same
  transaction, retry rules, arguments, safe to run twice), and a checklist.
- `references/`: complete code for setup on both databases, adding a job
  through `data.Runner`, an email worker with the retry rules, periodic
  jobs, shutdown, and tests.
- Every Go block is built and run against the real dependencies, on both
  databases, before the skill ships. After that the code lives only in the
  markdown, like the existing skill (my call). The example app's tests in CI
  catch a River upgrade that breaks the setup.
- Follow `superpowers:writing-skills` and `skill-creator:skill-creator`.
- Add the skill to the README's skill table.

## The example app

`examples/todo/main.go` deletes expired sessions in `cleanSessions`, a
goroutine with an hourly ticker. Replace it with a River periodic job:
`river.PeriodicInterval(time.Hour)`, run on start. `TestRunDeletesExpiredSessions`
in `examples/todo/main_test.go` must still prove that expired sessions are
deleted and live ones kept, on both databases.

**The example gets its own Go module (Raúl's decision).** Today
`examples/todo` is part of the root module, so River there would add River to
gorfast's `go.mod`, and every app that uses gorfast would see it. Instead:

- Add `examples/todo/go.mod` (module `github.com/borfast/gorfast/examples/todo`)
  with a `replace github.com/borfast/gorfast => ../..` directive, so it always
  builds against the gorfast code next to it.
- River and its drivers appear only in that `go.mod`. The root `go.mod` must
  not gain them; `go mod tidy` on the root module may drop dependencies only
  the example used.
- CI runs its checks (tidy, vet, race tests on Postgres and SQLite,
  govulncheck) on both modules. A skipped Postgres run must still fail CI.
- Fix any import paths, docs or commands that assume one module.

This proves the setup, migrations, start and shutdown in a real app. The
email-specific code (transaction, retry rules) is proven by the skill's own
built and tested references.

## Changes to `2026-09-27-gorfast-design.md`

- Section 3: `jobs/` is removed from the package list, with a note that apps
  use River (see this design).
- Section 7: replaced by a short section that states the decision, why, and
  when to reopen it (an app needs a second backend). Keep the capability
  table only if it still helps explain the choice.
- Section 8, step 6: jobs are done by this skill; `mail` remains.

## Risks to check first

The plan's first step is a small test of these, before any skill text:

1. River's `riverdatabasesql` driver has not been tested with Bun's
   `pgdriver`. It uses some `lib/pq` types internally. If it fails, the
   fallback is to open Postgres through pgx's `database/sql` driver for Bun.
   That changes the skill's setup, so stop and report.
   **Result (2026-12-13): it failed** (see Drivers). The example and the skill
   use pgx's driver.
2. On SQLite, River and the app share one connection. River's background work
   (fetching, cleaning old jobs) may slow the app or hold the connection.
   Measure it with the example app. If it is a problem, stop and report.
3. `InsertTx` with the `*sql.Tx` from a `bun.Tx`, inside `data.Runner.Run`,
   on both databases, including a rollback that leaves no job.

## Left to the builder

- Exact file layout under `references/`.
- How the example app wires River into `run` and its shutdown order, within
  the rules above.
- Whether `rivertest` helpers or plain queries make the clearer tests.
- The exact River version to pin, if a newer one ships before the work.
