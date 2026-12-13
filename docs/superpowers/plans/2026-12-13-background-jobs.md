# Background Jobs with River Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Show gorfast applications how to run durable background jobs with River, through a new skill and a working example, without adding River to gorfast's own module.

**Architecture:** `examples/todo` becomes its own Go module and uses River for its hourly session clean-up. A new skill, `gorfast:running-background-jobs`, carries the concepts and complete code (setup on both databases, adding a job inside `data.Runner.Run`, an email worker with retry rules, a sweep for dropped jobs). The gorfast design doc changes to "use River".

**Tech Stack:** Go 1.27, Bun v1.2.18 (Postgres through pgx's `database/sql` driver, changed from `pgdriver` on 2026-12-13 during the build; `modernc.org/sqlite`), River v0.51.2 (`river`, `riverdriver/riverdatabasesql`, `riverdriver/riversqlite`, `rivermigrate`).

**Spec:** `docs/superpowers/specs/2026-12-12-background-jobs-design.md`

## Global Constraints

- Work on a branch, `background-jobs`, not `main`.
- River v0.51.2 for all three River modules, fetched with `go get` from the Go module proxy. River goes only in `examples/todo/go.mod` and in the scratch module of Task 4; the root `go.mod` must never list it.
- Every storage test runs on real SQLite and real Postgres. A Postgres subtest is named `.../postgres` and skips only when `GORFAST_TEST_POSTGRES_DSN` is unset, so CI's skip check catches it.
- Local Postgres: `docker compose up -d postgres`, then `export GORFAST_TEST_POSTGRES_DSN='postgres://gorfast:gorfast@localhost:5433/gorfast_test?sslmode=disable'`.
- SQLite stays at `SetMaxOpenConns(1)`; River shares that `*sql.DB`.
- Postgres is opened with pgx's `database/sql` driver (`github.com/jackc/pgx/v5/stdlib`), never Bun's `pgdriver`: River's leader election fails on `pgdriver`.
- Email jobs: `MaxAttempts: 12`. Permanent failure (SMTP 550, 551 and 553 only; changed 2026-12-13 during the build) returns `river.JobCancel(err)`. Other 5xx retry and are marked failed on the last try. Temporary failure returns the error.
- Job arguments hold IDs only: no email text, personal data or secret.
- Code comments at most 2 lines. Commit bodies at most 5 lines. Plain English, no em-dashes (AGENTS.md).
- Skill rules (CLAUDE.md): directory verb-first; `description` says only when to use the skill; long code under `references/`; every Go block compiles against the real dependencies.

## Review Focus

1. SQLite with one shared connection: an app write must still finish quickly while River runs. Test in Task 2.
2. A transaction that rolls back must leave no job behind. Test in Task 2.
3. Shutdown while River is running: `run` returns nil, and nothing uses the database after it closes. Test in Task 3.
4. A permanent mail error must not be retried, and its failure must be recorded once. Test in Task 4.
5. The sweep must record a dropped job's failure exactly once, even when it runs twice. Test in Task 4.

---

### Task 1: Give the example its own Go module

**Files:**
- Create: `examples/todo/go.mod`, `examples/todo/go.sum`
- Modify: `go.mod`, `go.sum` (only what `go mod tidy` removes)
- Modify: `.github/workflows/ci.yml`
- Modify: `README.md` (the `go test ./...` section near line 100), `examples/todo/README.md`

**Interfaces:**
- Produces: module `github.com/borfast/gorfast/examples/todo`, with `replace github.com/borfast/gorfast => ../..`. Import paths do not change.

- [ ] **Step 1: Create the branch**

Run: `git switch -c background-jobs`

- [ ] **Step 2: Create the module**

Run in `examples/todo`: `go mod init github.com/borfast/gorfast/examples/todo`, add `require github.com/borfast/gorfast v0.0.0` and `replace github.com/borfast/gorfast => ../..`, then `go mod tidy`. Copy the root's `go` and `toolchain` lines.

- [ ] **Step 3: Check the example still builds and passes, including its import of `github.com/borfast/gorfast/internal/testdb`**

Run in `examples/todo`: `go vet ./... && go test -race -count=1 ./...`
Expected: PASS. If `internal/testdb` cannot be imported across modules, stop and report: the fix (a copy, or an exported helper) is a design change.

- [ ] **Step 4: Tidy the root module**

Run at the root: `go mod tidy && go vet ./... && go test -race -count=1 ./...`
Expected: PASS. `go test ./...` at the root no longer runs the example's tests.

- [ ] **Step 5: Run every CI check on both modules**

In `ci.yml`, add the steps "Verify go.mod and go.sum are tidy", "Vet", "Test with race detector", "Fail if any Postgres subtest skipped" and "Check for known vulnerabilities" again with `working-directory: examples/todo`. The example's test log is `examples/todo/test.log`, so the two skip checks read different files.

- [ ] **Step 6: Update the READMEs**

Root README: say the example is its own module and its tests run with `cd examples/todo && go test ./...`. Example README: no change to how to run it, unless a command broke.

- [ ] **Step 7: Commit**

```bash
git add go.mod go.sum examples/todo/go.mod examples/todo/go.sum .github/workflows/ci.yml README.md examples/todo/README.md
git commit -m "Give the to-do example its own Go module"
```

---

### Task 2: River in the example, and the three risks

This task proves the spec's three risks before anything else depends on them. If any test here fails for a reason other than a bug in the new code, stop and report.

**Files:**
- Create: `examples/todo/internal/jobs/jobs.go`
- Create: `examples/todo/internal/jobs/jobs_test.go`
- Modify: `examples/todo/main.go` (`openDatabase`, `postgresConnector`)
- Modify: `examples/todo/go.mod`, `examples/todo/go.sum`

**Interfaces:**
- Consumes: `data.NewBunRunner`, `bun.DB`, the dialect string `"postgres"` or `"sqlite"` from `openDatabase` in `examples/todo/main.go`.
- Produces:
  - `func Migrate(ctx context.Context, db *bun.DB, dialect string) error`: runs River's migrations up, with the driver for `dialect`. Running it twice is a no-op.
  - `func NewClient(db *bun.DB, dialect string, cfg *river.Config) (*river.Client[*sql.Tx], error)`: `riverdatabasesql.New(db.DB)` for `"postgres"`, `riversqlite.New(db.DB)` for `"sqlite"`, an error naming the dialect otherwise.
  - `func SQLTx(tx bun.IDB) (*sql.Tx, error)`: returns `tx.(bun.Tx).Tx`, or an error when `tx` is not a `bun.Tx`.

- [ ] **Step 1: Add River**

Run in `examples/todo`: `go get github.com/riverqueue/river@v0.51.2 github.com/riverqueue/river/riverdriver/riverdatabasesql@v0.51.2 github.com/riverqueue/river/riverdriver/riversqlite@v0.51.2`

- [ ] **Step 2: Write the failing tests**

Each test runs once per database, with subtests named `sqlite` and `postgres`, on a fresh database (a temp SQLite file opened like `openDatabase` does; Postgres in its own schema, as `internal/testdb` does). Use a test-only job kind `probe` whose worker sends its `N` value on a channel.

- `TestMigrateTwice`: `Migrate` twice returns nil both times.
- `TestJobRuns` (risk 1, `pgdriver`): start a client with the `probe` worker; `client.Insert(ctx, probeArgs{N: 7}, nil)`; the worker receives 7 within 5 s.
- `TestInsertTxCommits` (risk 3): inside `data.NewBunRunner(db, bind).Run`, where `bind` keeps the `bun.IDB`, call `SQLTx` and `client.InsertTx`; after commit, `client.JobList` with kind `probe` returns 1 job.
- `TestInsertTxRollsBack` (risk 3, Review Focus 2): same, but the function returns an error; after `Run`, `JobList` returns 0 jobs.
- `TestPeriodicJobRuns` (risk 1): a client with a periodic `probe` job, `RunOnStart: true`, runs it within 10 s. This needs River's leader election, which failed with `pgdriver`.
- `TestSQLiteWriteWhileRiverRuns` (risk 2, Review Focus 1, SQLite only): start the client with `FetchPollInterval` at its default and a `probe` worker that sleeps 200 ms; insert 20 `probe` jobs; meanwhile run 50 single-row writes through `data.NewBunRunner`; every write finishes, and the 50 take under 5 s in total.

- [ ] **Step 3: Run them and check they fail**

Run in `examples/todo`: `go test -race -count=1 ./internal/jobs/`
Expected: FAIL, the package's functions do not exist.

- [ ] **Step 4: Implement `Migrate`, `NewClient` and `SQLTx` in `jobs.go`**

`Migrate` uses `rivermigrate.New(driver, nil).Migrate(ctx, rivermigrate.DirectionUp, nil)`.

- [ ] **Step 4b: Open Postgres with pgx's driver (decided 2026-12-13, after `pgdriver` failed risk 1)**

In `examples/todo/main.go`, `openDatabase` opens Postgres with `sql.Open("pgx", url)` (import `github.com/jackc/pgx/v5/stdlib`) and `pgdialect.New()`, keeping `SetMaxOpenConns(10)`. Remove `postgresConnector` and the `pgdriver` import. `TestRunRefusesAMalformedPostgresURLWithoutLeakingIt` must still pass: the error names `TODO_DATABASE__URL` and does not contain the password. The tests in `jobs_test.go` open Postgres the same way.

- [ ] **Step 5: Run the tests on both databases**

Run in `examples/todo`, with `GORFAST_TEST_POSTGRES_DSN` set: `go test -race -count=1 -v ./internal/jobs/`
Expected: PASS, and no `--- SKIP` line for a `postgres` subtest.

- [ ] **Step 6: Commit**

```bash
git add examples/todo/go.mod examples/todo/go.sum examples/todo/main.go examples/todo/internal/jobs
git commit -m "Run River jobs in the example on Postgres and SQLite"
```

---

### Task 3: Clean expired sessions with a River periodic job

**Files:**
- Create: `examples/todo/internal/jobs/sessions.go`, `examples/todo/internal/jobs/sessions_test.go`
- Modify: `examples/todo/main.go` (`run`; delete `cleanSessions`)
- Modify: `examples/todo/main_test.go` (`TestRunDeletesExpiredSessions`)

**Interfaces:**
- Consumes: `Migrate`, `NewClient` (Task 2); `*bunstore.SessionStore.CleanExpired(ctx) error`.
- Produces:
  - `type CleanSessionsArgs struct{}` with `Kind() string` returning `"clean_sessions"`.
  - `type CleanSessionsWorker struct { river.WorkerDefaults[CleanSessionsArgs]; Sessions *bunstore.SessionStore }`, whose `Work` calls `CleanExpired`.
  - `func CleanSessionsJob() *river.PeriodicJob`: every hour, `RunOnStart: true`.

- [ ] **Step 1: Make `TestRunDeletesExpiredSessions` run on both databases**

Wrap its body in subtests `sqlite` and `postgres`. The `postgres` subtest skips when `GORFAST_TEST_POSTGRES_DSN` is unset, and otherwise points `TODO_DATABASE__URL` at a fresh schema. Keep every existing assertion. Add one: after `run` returns, the logs contain no `database is closed` (Review Focus 3).

- [ ] **Step 2: Write `TestCleanSessionsWorker`** in `sessions_test.go`: with one expired and one live session, `Work` deletes the expired one and keeps the live one, on both databases.

- [ ] **Step 3: Run the tests and check the new one fails**

Run in `examples/todo`: `go test -race -count=1 ./...`
Expected: `TestCleanSessionsWorker` FAILS (undefined). `TestRunDeletesExpiredSessions` passes on SQLite, and on Postgres only if the ticker already works there.

- [ ] **Step 4: Implement `sessions.go`, then wire River into `run`**

In `run`: after `storage.Apply`, call `jobs.Migrate`. Build the client with `Queues: {river.QueueDefault: {MaxWorkers: 2}}`, the `CleanSessionsWorker`, `PeriodicJobs: []*river.PeriodicJob{jobs.CleanSessionsJob()}` and `Logger: logger`. `client.Start(ctx)` before listening. Shutdown order: `srv.Shutdown`, then `client.Stop` with the same 10 s context, then the deferred `db.Close`. Delete `cleanSessions` and its goroutine.

- [ ] **Step 5: Run every test on both databases**

Run in `examples/todo`, with `GORFAST_TEST_POSTGRES_DSN` set: `go vet ./... && go test -race -count=1 -v ./... 2>&1 | tee test.log; grep -E -- '--- SKIP: .*/postgres' test.log`
Expected: all PASS; the `grep` prints nothing.

- [ ] **Step 6: Commit**

```bash
git add examples/todo
git commit -m "Clean expired sessions with a River periodic job"
```

---

### Task 4: Write and test the skill's code

The skill's code is written as a real module first, tested on both databases, and then copied into the markdown in Task 5. The module is scratch: it is not committed.

**Files:**
- Create (scratch, not committed): `/tmp/claude-1000/s/232392291697/scratchpad/jobskill/` with its own `go.mod` (River v0.51.2, Bun v1.2.18, gorfast via `replace github.com/borfast/gorfast => /home/borfast/projects/gorfast`)
- Files in it: `setup.go`, `enqueue.go`, `email.go`, `sweep.go`, and a `_test.go` for each

**Interfaces:**
- Produces (the names the skill will show):
  - `setup.go`: `Migrate`, `NewClient`, `SQLTx`, as in Task 2; plus `func Stop(ctx context.Context, c *river.Client[*sql.Tx]) error`, which documents the shutdown order.
  - `enqueue.go`: `type Jobs interface { SendEmail(ctx context.Context, recipientID uuid.UUID) error }`; `func NewJobs(c *river.Client[*sql.Tx], tx bun.IDB) (Jobs, error)`, built inside `bind`.
  - `email.go`: `type SendEmailArgs struct { RecipientID uuid.UUID }` with `Kind()` `"send_email"` and `InsertOpts()` returning `MaxAttempts: 12`. `type Message struct{ To, Subject, Text string }`. `type Sender interface { Send(ctx context.Context, m Message) error }`. `func IsPermanent(err error) bool`: true for a `*textproto.Error` with code 550, 551 or 553 only (changed 2026-12-13 during the build); other 5xx retry and are marked failed on the last try. `type Recipients interface { Load(ctx context.Context, id uuid.UUID) (m Message, sent bool, err error); MarkSent(ctx context.Context, id uuid.UUID) error; MarkFailed(ctx context.Context, id uuid.UUID, reason string) error }`, where `MarkFailed` changes only a recipient that is still queued. `type SendEmailWorker struct { river.WorkerDefaults[SendEmailArgs]; Sender Sender; Recipients Recipients }`. `uuid` is the package `examples/todo` already uses.
  - `sweep.go`: `type SweepArgs struct{}` (`"sweep_failed_email"`), `type SweepWorker`, `func SweepJob() *river.PeriodicJob`, every hour, `RunOnStart: true`.
  - Invitation tokens: the worker creates the token when it runs and stores only its hash, replacing any earlier hash. Each try makes a new link; only the newest works.

- [ ] **Step 1: Write the failing tests**, each on SQLite and Postgres, with a fake `Sender` and a real `recipients` table:
  - `TestSendEmailSends`: a queued recipient is sent once and marked `sent`.
  - `TestSendEmailSkipsSent`: a recipient already `sent` is not sent again, and the job completes.
  - `TestTemporaryErrorRetries`: the sender returns a network error; the job state is `retryable`, attempt 1, recipient still `queued`.
  - `TestPermanentErrorCancels` (Review Focus 4): the sender returns `&textproto.Error{Code: 550}`; the job state is `cancelled` after 1 attempt, the sender was called once, recipient `failed` with the reason.
  - `TestLastAttemptRecordsFailure`: a job at attempt 12 with a temporary error ends `discarded`, recipient `failed`.
  - `TestSweepRecordsDroppedJob` (Review Focus 5): a `discarded` `send_email` job whose recipient is still `queued` (worker never ran); running the sweep twice marks it `failed` once and leaves a `sent` recipient alone.
  - `TestNewJobsRollsBack`: `SendEmail` inside a `data.Runner.Run` that returns an error leaves no job.
  - `TestArgsHoldNoMessage`: the stored job's JSON args are exactly `{"RecipientID":"<id>"}`.
  - `TestInvitationTokenReplaced`: two runs of the invitation path store two different hashes; only the second token checks out.

Use `rivertest.Worker` where it runs one job directly; use a started client where state changes need River's own completer.

- [ ] **Step 2: Run them and check they fail**

Run in the scratch module: `go test -race -count=1 ./...`
Expected: FAIL, undefined names.

- [ ] **Step 3: Implement the four files**

The worker: `Load`; if already sent, return nil; `Send`; on success `MarkSent`. On error: if `IsPermanent`, `MarkFailed` then `river.JobCancel(err)`; else if `job.Attempt >= job.MaxAttempts`, `MarkFailed` then the error; else the error. The sweep lists `send_email` jobs in states `discarded` and `cancelled` with `client.JobList` and calls `MarkFailed` for each.

- [ ] **Step 4: Run them on both databases**

Run with `GORFAST_TEST_POSTGRES_DSN` set: `go vet ./... && go test -race -count=1 -v ./...`
Expected: all PASS, no `postgres` subtest skipped.

No commit: the code lands in the skill in Task 5.

---

### Task 5: Write the skill

**Files:**
- Create: `skills/running-background-jobs/SKILL.md`
- Create: `skills/running-background-jobs/references/setup.md`, `references/enqueue.md`, `references/email-worker.md`, `references/testing.md`
- Modify: `README.md` (skills table and layout tree)

**Interfaces:**
- Consumes: the tested code from Task 4, copied verbatim.

- [ ] **Step 1: Baseline**

Follow `superpowers:writing-skills`: run a fresh subagent, without the skill, on "add a durable email queue to a gorfast app on Postgres and SQLite". Record what it gets wrong (for example: email text in job args, no permanent-error handling, River's 25 default tries, a job added outside the transaction).

- [ ] **Step 2: Write `SKILL.md`**

Frontmatter `name: running-background-jobs`. The `description` says only when to use it (sending email or any work after a request, retries, durable queues, River, cron-like jobs in a gorfast app). The body: at-least-once delivery and what it means; adding a job in the same transaction; the retry rules with the 12-try figure and its 11-hour reason; arguments hold IDs only (River keeps finished jobs 24 hours and failed ones 7 days, in plain text); safe to run twice, with `UniqueOpts` where only one copy should wait; the sweep; start and stop order; SQLite with one connection; on Postgres, polling by default and `riverdatabasesql.NewWithPgxListener` for instant pickup; a checklist. Point to each reference file.

- [ ] **Step 3: Write the references** from the Task 4 files, each code block copied from the tested file it names.

- [ ] **Step 4: Check the skill**

Re-run the Step 1 task with the skill loaded. Expected: the subagent avoids every mistake recorded in Step 1. Then run `claude plugin validate .`. Expected: no errors.

- [ ] **Step 5: Add the skill to the README** table: `gorfast:running-background-jobs` | Durable background jobs and email with River, on Postgres and SQLite.

- [ ] **Step 6: Commit**

```bash
git add skills/running-background-jobs README.md
git commit -m "Add the running-background-jobs skill"
```

---

### Task 6: Update the gorfast design

**Files:**
- Modify: `docs/superpowers/specs/2026-09-27-gorfast-design.md` (section 3 package tree; section 7; section 8 step 6)
- Add: `docs/superpowers/specs/2026-12-12-background-jobs-design.md`, `docs/superpowers/plans/2026-12-13-background-jobs.md`

- [ ] **Step 1: Edit the design**

Section 3: remove the `jobs/` line and add one line after the tree: apps use River directly, see the background jobs design. Section 7: replace with a short section: the decision, the three reasons (River does the worker loop, retries and storage; a gorfast interface would hide its features; no app needs another backend), and when to reopen it (an app needs a second backend). Section 8 step 6: `jobs` is done by the skill; `mail` remains.

- [ ] **Step 2: Check the docs have no em-dashes in new text**

Run: `git diff -U0 docs | grep '^+' | grep -n '—'`
Expected: no output.

- [ ] **Step 3: Commit**

```bash
git add docs/superpowers/specs/2026-09-27-gorfast-design.md docs/superpowers/specs/2026-12-12-background-jobs-design.md docs/superpowers/plans/2026-12-13-background-jobs.md
git commit -m "Record the decision to use River for background jobs"
```
