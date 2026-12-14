# Testing jobs on Postgres and SQLite

The full test suite for the code in the other references. Every test runs on
real SQLite and on real Postgres, never on mocks. These are the files that
proved the skill's code, copied unchanged.

The tests are in the external test package `jobs_test` and import the package
under test as `jobs "example.com/jobskill"`. Change that import to your own
module's path (for example `yourapp/internal/jobs`).

## Running the tests

SQLite needs no setup. Postgres tests skip unless a database is given:

```bash
docker compose up -d postgres
export GORFAST_TEST_POSTGRES_DSN='postgres://gorfast:gorfast@localhost:5433/gorfast_test?sslmode=disable'
go test -race ./...
```

Each Postgres test gets its own schema, so tests never share tables. A skipped
Postgres subtest is named `.../postgres`, so CI can fail on a skip.

## Things the tests show

- **`rivertest.Worker` runs one job inside the test's transaction**, with no
  started client. The store must use that same transaction (`tx`, not `db`).
  On SQLite, with one connection, a query outside the transaction waits for
  ever.
- **The first retry is `available`, not `retryable`.** River stores a retry
  due within 5 seconds as `available`, and the first retry is due in about 1
  second. Later retries are `retryable`. `TestTemporaryErrorRetries` checks for
  `available` with one error.
- **A job stopped by shutdown goes back to `available`**
  (`TestStopCancelsJobsAfterTheLimit`). River gives the try back only when the
  worker's error holds the context's error. `TestShutdownGivesTheTryBack` uses
  a `Sender` that returns its own error, as `net/smtp` does, and checks that
  the job is back at attempt 0 with no errors.
- **A deleted recipient cancels the job** on its first try, with nothing sent
  (`TestMissingRecipientCancels`).
- **The last try** is tested by setting a job's attempt to 11 through River's
  driver (`JobUpdateFull`), then running attempt 12 (`TestLastAttemptRecordsFailure`).
- **A job dropped without its worker** is made the same way: the sweep test
  sets the state to `discarded` directly (`TestSweepRecordsDroppedJob`).
- **Postgres returns args as `jsonb`** with spaces, so `TestArgsHoldNoMessage`
  compacts the JSON before comparing.
- **River needs a registered worker for every kind it inserts**, so test
  clients that insert email jobs register the email workers.

## Helpers: setup_test.go

`each` runs a test on both databases. `openSQLite` and `openPostgres` open the
database as the app does, then run River's migrations and create the app's
tables. `newClient` starts a client and stops it with `jobs.Stop` when the test
ends.

`internal/jobs/setup_test.go`:

```go
package jobs_test

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/riverdriver/riversqlite"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/dialect/sqlitedialect"
	_ "modernc.org/sqlite"

	jobs "example.com/jobskill"
)

const postgresDSNEnv = "GORFAST_TEST_POSTGRES_DSN"

// each runs fn on SQLite and on Postgres, each with River and the app's tables migrated.
func each(t *testing.T, fn func(t *testing.T, db *bun.DB, dialect string)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		fn(t, openSQLite(t), "sqlite")
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv(postgresDSNEnv)
		if dsn == "" {
			t.Skipf("%s not set, skipping Postgres", postgresDSNEnv)
		}
		fn(t, openPostgres(t, dsn), "postgres")
	})
}

func openSQLite(t *testing.T) *bun.DB {
	t.Helper()
	sqldb, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "app.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("opening sqlite: %v", err)
	}
	sqldb.SetMaxOpenConns(1)
	db := bun.NewDB(sqldb, sqlitedialect.New())
	t.Cleanup(func() { _ = db.Close() })
	migrate(t, db, "sqlite")
	return db
}

// openPostgres gives each test its own schema, so tests never collide.
func openPostgres(t *testing.T, dsn string) *bun.DB {
	t.Helper()
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("opening postgres: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	h := fnv.New32a()
	_, _ = h.Write([]byte(t.Name()))
	schema := fmt.Sprintf("jobskill_test_%d_%d", os.Getpid(), h.Sum32())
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
		t.Fatalf("parsing %s: %v", postgresDSNEnv, err)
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
	migrate(t, db, "postgres")
	return db
}

// migrate runs River's migrations and creates the app's tables.
func migrate(t *testing.T, db *bun.DB, dialect string) {
	t.Helper()
	ctx := t.Context()
	if err := jobs.Migrate(ctx, db, dialect); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	for _, model := range []any{(*jobs.Recipient)(nil), (*jobs.InvitationToken)(nil)} {
		if _, err := db.NewCreateTable().Model(model).Exec(ctx); err != nil {
			t.Fatalf("creating table for %T: %v", model, err)
		}
	}
}

// driver returns the River driver for dialect, for rivertest.NewWorker.
func driver(db *bun.DB, dialect string) riverdriver.Driver[*sql.Tx] {
	if dialect == "postgres" {
		return riverdatabasesql.New(db.DB)
	}
	return riversqlite.New(db.DB)
}

func testLogger(t *testing.T) *slog.Logger {
	return slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelWarn}))
}

// newClient returns a client for workers. With start, it also runs the client
// until the test ends.
func newClient(t *testing.T, db *bun.DB, dialect string, workers *river.Workers, start bool, periodic ...*river.PeriodicJob) *river.Client[*sql.Tx] {
	t.Helper()
	cfg := &river.Config{Logger: testLogger(t), Workers: workers, PeriodicJobs: periodic}
	if start {
		cfg.Queues = map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 10}}
	}
	client, err := jobs.NewClient(db, dialect, cfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if start {
		if err := client.Start(context.WithoutCancel(t.Context())); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := jobs.Stop(ctx, client); err != nil {
				t.Errorf("Stop: %v", err)
			}
		})
	}
	return client
}

// blockArgs is a test-only job whose worker reports that it started, then
// waits for release or for its context to end.
type blockArgs struct{}

func (blockArgs) Kind() string { return "block" }

type blockWorker struct {
	river.WorkerDefaults[blockArgs]
	started chan struct{}
	release chan struct{}
}

func (w *blockWorker) Work(ctx context.Context, _ *river.Job[blockArgs]) error {
	close(w.started)
	select {
	case <-w.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// startBlockedJob starts a client whose only job is running and waiting on w.release.
func startBlockedJob(t *testing.T, db *bun.DB, dialect string, w *blockWorker) (*river.Client[*sql.Tx], int64) {
	t.Helper()
	workers := river.NewWorkers()
	river.AddWorker(workers, w)
	client, err := jobs.NewClient(db, dialect, &river.Config{
		Logger:  testLogger(t),
		Workers: workers,
		Queues:  map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 1}},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	// As at app start-up: River must not stop when the signal context is cancelled.
	signalCtx, signal := context.WithCancel(t.Context())
	if err := client.Start(context.WithoutCancel(signalCtx)); err != nil {
		t.Fatalf("Start: %v", err)
	}
	res, err := client.Insert(t.Context(), blockArgs{}, nil)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	select {
	case <-w.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the job did not start within 5 s")
	}
	signal()
	return client, res.Job.ID
}

func jobState(t *testing.T, client *river.Client[*sql.Tx], id int64) rivertype.JobState {
	t.Helper()
	job, err := client.JobGet(t.Context(), id)
	if err != nil {
		t.Fatalf("JobGet: %v", err)
	}
	return job.State
}

func TestStopLetsRunningJobFinish(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		w := &blockWorker{started: make(chan struct{}), release: make(chan struct{})}
		client, id := startBlockedJob(t, db, dialect, w)

		time.AfterFunc(200*time.Millisecond, func() { close(w.release) })
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if err := jobs.Stop(ctx, client); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if got := jobState(t, client, id); got != rivertype.JobStateCompleted {
			t.Fatalf("job state %s, want completed", got)
		}
	})
}

func TestStopCancelsJobsAfterTheLimit(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		w := &blockWorker{started: make(chan struct{}), release: make(chan struct{})}
		client, id := startBlockedJob(t, db, dialect, w)

		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		if err := jobs.Stop(ctx, client); err == nil {
			t.Fatal("Stop returned nil, want the time limit's error")
		}
		// River puts a job stopped by shutdown back as available, to run again.
		if got := jobState(t, client, id); got != rivertype.JobStateAvailable {
			t.Fatalf("job state %s, want available", got)
		}
	})
}
```

## The email worker: email_test.go

Sending, skipping a sent email, a temporary error, a permanent error, a failure
on the last try, and which SMTP codes are permanent.

`internal/jobs/email_test.go`:

```go
package jobs_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/textproto"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/rivertest"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"

	"github.com/borfast/gorfast/auth/bunstore"

	jobs "example.com/jobskill"
)

// fakeSender records every message it is asked to send and returns err.
type fakeSender struct {
	mu    sync.Mutex
	err   error
	calls []jobs.Message
}

func (s *fakeSender) Send(_ context.Context, m jobs.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, m)
	return s.err
}

func (s *fakeSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

// beginTx starts a transaction that is rolled back when the test ends.
func beginTx(t *testing.T, db *bun.DB) bun.Tx {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func insertRecipient(t *testing.T, db bun.IDB, status string) uuid.UUID {
	t.Helper()
	id := uuid.NewV7()
	r := &jobs.Recipient{
		ID:      bunstore.ID(id),
		Email:   "ana@example.com",
		Subject: "Water off on Monday",
		Body:    "The water is off from 9:00 to 12:00.",
		Status:  status,
	}
	if _, err := db.NewInsert().Model(r).Exec(t.Context()); err != nil {
		t.Fatalf("inserting recipient: %v", err)
	}
	return id
}

func loadRecipient(t *testing.T, db bun.IDB, id uuid.UUID) jobs.Recipient {
	t.Helper()
	var r jobs.Recipient
	if err := db.NewSelect().Model(&r).Where("id = ?", bunstore.ID(id)).Scan(t.Context()); err != nil {
		t.Fatalf("loading recipient: %v", err)
	}
	return r
}

// testWorker returns a rivertest worker for send_email whose recipients are read through tx.
func testWorker(t *testing.T, db *bun.DB, dialect string, tx bun.Tx, sender jobs.Sender) *rivertest.Worker[jobs.SendEmailArgs, *sql.Tx] {
	t.Helper()
	w := &jobs.SendEmailWorker{Sender: sender, Recipients: jobs.RecipientStore{DB: tx}}
	return rivertest.NewWorker(t, driver(db, dialect), &river.Config{Logger: testLogger(t)}, w)
}

func TestSendEmailSends(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		tx := beginTx(t, db)
		id := insertRecipient(t, tx, "queued")
		sender := &fakeSender{}

		res, err := testWorker(t, db, dialect, tx, sender).Work(t.Context(), t, tx.Tx, jobs.SendEmailArgs{RecipientID: id}, nil)
		if err != nil {
			t.Fatalf("Work: %v", err)
		}
		if res.Job.State != rivertype.JobStateCompleted {
			t.Fatalf("job state %s, want completed", res.Job.State)
		}
		if n := sender.count(); n != 1 {
			t.Fatalf("sent %d times, want 1", n)
		}
		if got := sender.calls[0]; got.To != "ana@example.com" || got.Subject != "Water off on Monday" {
			t.Fatalf("sent %+v, want the recipient's message", got)
		}
		if got := loadRecipient(t, tx, id).Status; got != "sent" {
			t.Fatalf("recipient status %q, want sent", got)
		}
	})
}

func TestSendEmailSkipsSent(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		tx := beginTx(t, db)
		id := insertRecipient(t, tx, "sent")
		sender := &fakeSender{}

		res, err := testWorker(t, db, dialect, tx, sender).Work(t.Context(), t, tx.Tx, jobs.SendEmailArgs{RecipientID: id}, nil)
		if err != nil {
			t.Fatalf("Work: %v", err)
		}
		if res.Job.State != rivertype.JobStateCompleted {
			t.Fatalf("job state %s, want completed", res.Job.State)
		}
		if n := sender.count(); n != 0 {
			t.Fatalf("sent %d times, want 0", n)
		}
	})
}

func TestTemporaryErrorRetries(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		tx := beginTx(t, db)
		id := insertRecipient(t, tx, "queued")
		sender := &fakeSender{err: fmt.Errorf("dial tcp: %w", errors.New("connection refused"))}

		res, err := testWorker(t, db, dialect, tx, sender).Work(t.Context(), t, tx.Tx, jobs.SendEmailArgs{RecipientID: id}, nil)
		if err == nil {
			t.Fatal("Work returned nil error, want the sender's error")
		}
		// The first retry is due in about 1 s. River stores a retry due within its 5 s
		// scheduler interval as available; later ones are retryable.
		if res.Job.State != rivertype.JobStateAvailable || len(res.Job.Errors) != 1 {
			t.Fatalf("job %s with %d errors, want available with 1", res.Job.State, len(res.Job.Errors))
		}
		if res.Job.Attempt != 1 || res.Job.MaxAttempts != 12 {
			t.Fatalf("attempt %d of %d, want 1 of 12", res.Job.Attempt, res.Job.MaxAttempts)
		}
		if got := loadRecipient(t, tx, id).Status; got != "queued" {
			t.Fatalf("recipient status %q, want queued", got)
		}
	})
}

func TestPermanentErrorCancels(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		tx := beginTx(t, db)
		id := insertRecipient(t, tx, "queued")
		smtpErr := &textproto.Error{Code: 550, Msg: "no such user"}
		sender := &fakeSender{err: smtpErr}

		res, err := testWorker(t, db, dialect, tx, sender).Work(t.Context(), t, tx.Tx, jobs.SendEmailArgs{RecipientID: id}, nil)
		if err != nil {
			t.Fatalf("Work: %v", err)
		}
		if res.Job.State != rivertype.JobStateCancelled || res.Job.Attempt != 1 {
			t.Fatalf("job %s after attempt %d, want cancelled after 1", res.Job.State, res.Job.Attempt)
		}
		if n := sender.count(); n != 1 {
			t.Fatalf("sent %d times, want 1", n)
		}
		r := loadRecipient(t, tx, id)
		if r.Status != "failed" || r.FailureReason != smtpErr.Error() {
			t.Fatalf("recipient %q with reason %q, want failed with %q", r.Status, r.FailureReason, smtpErr.Error())
		}
	})
}

func TestLastAttemptRecordsFailure(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		ctx := t.Context()
		tx := beginTx(t, db)
		id := insertRecipient(t, tx, "queued")
		sender := &fakeSender{err: errors.New("connection reset by peer")}

		// A job that has already failed 11 times: the next run is attempt 12 of 12.
		client, err := jobs.NewClient(db, dialect, &river.Config{Logger: testLogger(t)})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		inserted, err := client.InsertTx(ctx, tx.Tx, jobs.SendEmailArgs{RecipientID: id}, nil)
		if err != nil {
			t.Fatalf("InsertTx: %v", err)
		}
		job, err := client.Driver().UnwrapExecutor(tx.Tx).JobUpdateFull(ctx, &riverdriver.JobUpdateFullParams{
			ID: inserted.Job.ID, Attempt: 11, AttemptDoUpdate: true,
		})
		if err != nil {
			t.Fatalf("setting attempt 11: %v", err)
		}

		res, err := testWorker(t, db, dialect, tx, sender).WorkJob(ctx, t, tx.Tx, job)
		if err == nil {
			t.Fatal("WorkJob returned nil error, want the sender's error")
		}
		if res.Job.State != rivertype.JobStateDiscarded || res.Job.Attempt != 12 {
			t.Fatalf("job %s after attempt %d, want discarded after 12", res.Job.State, res.Job.Attempt)
		}
		r := loadRecipient(t, tx, id)
		if r.Status != "failed" || r.FailureReason != "connection reset by peer" {
			t.Fatalf("recipient %q with reason %q, want failed with the sender's error", r.Status, r.FailureReason)
		}
	})
}

func TestMissingRecipientCancels(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		tx := beginTx(t, db)
		sender := &fakeSender{}

		// No row has this ID, as when the recipient was deleted after the job was added.
		res, err := testWorker(t, db, dialect, tx, sender).Work(t.Context(), t, tx.Tx, jobs.SendEmailArgs{RecipientID: uuid.NewV7()}, nil)
		if err != nil {
			t.Fatalf("Work: %v", err)
		}
		if res.Job.State != rivertype.JobStateCancelled || res.Job.Attempt != 1 {
			t.Fatalf("job %s after attempt %d, want cancelled after 1", res.Job.State, res.Job.Attempt)
		}
		if n := sender.count(); n != 0 {
			t.Fatalf("sent %d times, want 0", n)
		}
	})
}

// stopSender waits for its context to end, then returns its own error, as a
// Sender on net/smtp does when the app closes the connection to stop a send.
type stopSender struct{ started chan struct{} }

func (s stopSender) Send(ctx context.Context, _ jobs.Message) error {
	close(s.started)
	<-ctx.Done()
	return errors.New("smtp: use of closed network connection")
}

func TestShutdownGivesTheTryBack(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		id := insertRecipient(t, db, "queued")
		sender := stopSender{started: make(chan struct{})}
		workers := river.NewWorkers()
		river.AddWorker(workers, &jobs.SendEmailWorker{Sender: sender, Recipients: jobs.RecipientStore{DB: db}})
		client := newClient(t, db, dialect, workers, true)
		inserted, err := client.Insert(t.Context(), jobs.SendEmailArgs{RecipientID: id}, nil)
		if err != nil {
			t.Fatalf("Insert: %v", err)
		}
		select {
		case <-sender.started:
		case <-time.After(5 * time.Second):
			t.Fatal("the send did not start within 5 s")
		}

		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		if err := jobs.Stop(ctx, client); err == nil {
			t.Fatal("Stop returned nil, want the time limit's error")
		}
		job, err := client.JobGet(t.Context(), inserted.Job.ID)
		if err != nil {
			t.Fatalf("JobGet: %v", err)
		}
		if job.State != rivertype.JobStateAvailable || job.Attempt != 0 || len(job.Errors) != 0 {
			t.Fatalf("job %s, attempt %d, %d errors; want available, attempt 0, no errors", job.State, job.Attempt, len(job.Errors))
		}
		if got := loadRecipient(t, db, id).Status; got != "queued" {
			t.Fatalf("recipient status %q, want queued", got)
		}
	})
}

func TestIsPermanent(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{&textproto.Error{Code: 550}, true},
		{&textproto.Error{Code: 551}, true},
		{fmt.Errorf("sending: %w", &textproto.Error{Code: 553}), true},
		{&textproto.Error{Code: 421}, false},
		{&textproto.Error{Code: 450}, false},
		{&textproto.Error{Code: 530}, false},
		{&textproto.Error{Code: 535}, false},
		{&textproto.Error{Code: 554}, false},
		{errors.New("550 mailbox unavailable"), false},
		{nil, false},
	}
	for _, tt := range tests {
		if got := jobs.IsPermanent(tt.err); got != tt.want {
			t.Errorf("IsPermanent(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}
```

## Adding jobs: enqueue_test.go

A rollback leaves no job, and the args hold only the recipient's ID.

`internal/jobs/enqueue_test.go`:

```go
package jobs_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"uuid"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"

	"github.com/borfast/gorfast/data"

	jobs "example.com/jobskill"
)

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

func sendEmailJobs(t *testing.T, client *river.Client[*sql.Tx]) []*rivertype.JobRow {
	t.Helper()
	res, err := client.JobList(t.Context(), river.NewJobListParams().Kinds("send_email"))
	if err != nil {
		t.Fatalf("JobList: %v", err)
	}
	return res.Jobs
}

func TestNewJobsRollsBack(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		client := newClient(t, db, dialect, nil, false)
		errFail := errors.New("fail after adding the job")

		err := runner(db, client).Run(t.Context(), func(ctx context.Context, r repos) (error, error) {
			if err := r.Jobs.SendEmail(ctx, uuid.NewV7()); err != nil {
				return nil, err
			}
			return nil, errFail
		})
		if !errors.Is(err, errFail) {
			t.Fatalf("Run returned %v, want %v", err, errFail)
		}
		if n := len(sendEmailJobs(t, client)); n != 0 {
			t.Fatalf("got %d send_email jobs, want 0", n)
		}
	})
}

func TestArgsHoldNoMessage(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		client := newClient(t, db, dialect, nil, false)
		id := uuid.NewV7()

		err := runner(db, client).Run(t.Context(), func(ctx context.Context, r repos) (error, error) {
			return nil, r.Jobs.SendEmail(ctx, id)
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		got := sendEmailJobs(t, client)
		if len(got) != 1 {
			t.Fatalf("got %d send_email jobs, want 1", len(got))
		}
		// Postgres returns jsonb with spaces, so compare the compact form.
		var args bytes.Buffer
		if err := json.Compact(&args, got[0].EncodedArgs); err != nil {
			t.Fatalf("compacting args: %v", err)
		}
		if want := `{"RecipientID":"` + id.String() + `"}`; args.String() != want {
			t.Fatalf("args %s, want %s", args.String(), want)
		}
	})
}
```

## Invitations: invitation_test.go

Each try makes a new token and only the newest works; an email job and an
invitation job run on one client.

`internal/jobs/invitation_test.go`:

```go
package jobs_test

import (
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertest"
	"github.com/uptrace/bun"

	"github.com/borfast/gorfast/auth/bunstore"

	jobs "example.com/jobskill"
)

const linkBase = "https://app.example.com/invitations/accept?token="

func storedHash(t *testing.T, db bun.IDB, id uuid.UUID) string {
	t.Helper()
	var tok jobs.InvitationToken
	if err := db.NewSelect().Model(&tok).Where("recipient_id = ?", bunstore.ID(id)).Scan(t.Context()); err != nil {
		t.Fatalf("loading invitation token: %v", err)
	}
	return tok.Hash
}

func TestInvitationTokenReplaced(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		ctx := t.Context()
		tx := beginTx(t, db)
		id := insertRecipient(t, tx, "queued")
		sender := &fakeSender{err: errors.New("connection refused")}
		w := rivertest.NewWorker(t, driver(db, dialect), &river.Config{Logger: testLogger(t)}, &jobs.SendInvitationWorker{
			Sender:      sender,
			Invitations: jobs.InvitationRecipients{RecipientStore: jobs.RecipientStore{DB: tx}, LinkBase: linkBase},
		})

		// The first try fails to send; the second sends.
		if _, err := w.Work(ctx, t, tx.Tx, jobs.SendInvitationArgs{RecipientID: id}, nil); err == nil {
			t.Fatal("first try returned nil error, want the sender's error")
		}
		firstHash := storedHash(t, tx, id)
		sender.err = nil
		if _, err := w.Work(ctx, t, tx.Tx, jobs.SendInvitationArgs{RecipientID: id}, nil); err != nil {
			t.Fatalf("second try: %v", err)
		}
		secondHash := storedHash(t, tx, id)

		if sender.count() != 2 {
			t.Fatalf("sender called %d times, want 2", sender.count())
		}
		var tokens []string
		for _, m := range sender.calls {
			_, token, ok := strings.Cut(m.Text, linkBase)
			if !ok || token == "" {
				t.Fatalf("message has no invitation link: %q", m.Text)
			}
			if strings.Contains(firstHash+secondHash, token) {
				t.Fatal("the stored hash contains the token")
			}
			tokens = append(tokens, token)
		}
		if firstHash == secondHash {
			t.Fatal("the second try kept the first hash")
		}
		for i, want := range []bool{false, true} {
			ok, err := jobs.CheckInvitationToken(ctx, tx, id, tokens[i])
			if err != nil {
				t.Fatalf("CheckInvitationToken: %v", err)
			}
			if ok != want {
				t.Fatalf("token from try %d checks out: %v, want %v", i+1, ok, want)
			}
		}
	})
}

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

func TestEmailAndInvitationRunOnOneClient(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		ctx := t.Context()
		email := insertRecipient(t, db, "queued")
		invitation := insertRecipient(t, db, "queued")
		sender := &fakeSender{}
		client := newClient(t, db, dialect, emailWorkers(db, sender), true)

		if _, err := client.Insert(ctx, jobs.SendEmailArgs{RecipientID: email}, nil); err != nil {
			t.Fatalf("Insert send_email: %v", err)
		}
		if _, err := client.Insert(ctx, jobs.SendInvitationArgs{RecipientID: invitation}, nil); err != nil {
			t.Fatalf("Insert send_invitation: %v", err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for loadRecipient(t, db, email).Status != "sent" || loadRecipient(t, db, invitation).Status != "sent" {
			if time.Now().After(deadline) {
				t.Fatal("both emails were not sent within 10 s")
			}
			time.Sleep(50 * time.Millisecond)
		}
		if n := sender.count(); n != 2 {
			t.Fatalf("sent %d emails, want 2", n)
		}
		links := 0
		for _, m := range sender.calls {
			if strings.Contains(m.Text, linkBase) {
				links++
			}
		}
		if links != 1 {
			t.Fatalf("%d emails have an invitation link, want 1", links)
		}
	})
}
```

## The sweep: sweep_test.go

The sweep marks dropped jobs of both kinds failed, leaves a sent recipient
alone, and changes nothing when it runs again.

`internal/jobs/sweep_test.go`:

```go
package jobs_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/rivertest"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"

	jobs "example.com/jobskill"
)

// dropJob makes River's record of a job discarded, as River does when it gives up
// on a job whose worker never ran (an app that crashed mid-try).
func dropJob(t *testing.T, client *river.Client[*sql.Tx], args river.JobArgs) {
	t.Helper()
	ctx := t.Context()
	res, err := client.Insert(ctx, args, nil)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	now := time.Now()
	_, err = client.Driver().GetExecutor().JobUpdateFull(ctx, &riverdriver.JobUpdateFullParams{
		ID:    res.Job.ID,
		State: rivertype.JobStateDiscarded, StateDoUpdate: true,
		FinalizedAt: &now, FinalizedAtDoUpdate: true,
	})
	if err != nil {
		t.Fatalf("discarding job: %v", err)
	}
}

func TestSweepRecordsDroppedJob(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		ctx := t.Context()
		recipients := jobs.RecipientStore{DB: db}
		dropped := insertRecipient(t, db, "queued")
		droppedInvitation := insertRecipient(t, db, "queued")
		sent := insertRecipient(t, db, "sent")

		workers := emailWorkers(db, &fakeSender{})
		river.AddWorker(workers, &jobs.SweepWorker{Recipients: recipients})
		setup := newClient(t, db, dialect, workers, false)
		dropJob(t, setup, jobs.SendEmailArgs{RecipientID: dropped})
		dropJob(t, setup, jobs.SendInvitationArgs{RecipientID: droppedInvitation})
		dropJob(t, setup, jobs.SendEmailArgs{RecipientID: sent})

		// The first sweep: the periodic job, run by River at start.
		client := newClient(t, db, dialect, workers, true, jobs.SweepJob())
		deadline := time.Now().Add(10 * time.Second)
		for loadRecipient(t, db, dropped).Status != "failed" || loadRecipient(t, db, droppedInvitation).Status != "failed" {
			if time.Now().After(deadline) {
				t.Fatal("the sweep did not mark both recipients failed within 10 s")
			}
			time.Sleep(50 * time.Millisecond)
		}
		first := loadRecipient(t, db, dropped)
		if first.FailureReason == "" {
			t.Fatal("the sweep recorded no failure reason")
		}

		// The second sweep, run directly, changes nothing.
		w := &jobs.SweepWorker{Recipients: recipients}
		if err := w.Work(rivertest.WorkContext(ctx, client), &river.Job[jobs.SweepArgs]{}); err != nil {
			t.Fatalf("second sweep: %v", err)
		}
		if again := loadRecipient(t, db, dropped); again != first {
			t.Fatalf("second sweep changed the recipient: %+v, was %+v", again, first)
		}
		if got := loadRecipient(t, db, sent).Status; got != "sent" {
			t.Fatalf("sent recipient now %q, want sent", got)
		}
	})
}
```
