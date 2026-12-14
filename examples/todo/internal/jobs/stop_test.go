package jobs_test

import (
	"context"
	"database/sql"
	"log/slog"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/uptrace/bun"

	"github.com/borfast/gorfast/examples/todo/internal/jobs"
)

// blockArgs is a test-only job whose worker reports that it started, then
// waits for release or for its context to end.
type blockArgs struct{}

func (blockArgs) Kind() string { return "block" }

type blockWorker struct {
	river.WorkerDefaults[blockArgs]
	started   chan struct{}
	release   chan struct{}
	cancelled chan struct{}
}

func (w *blockWorker) Work(ctx context.Context, _ *river.Job[blockArgs]) error {
	close(w.started)
	select {
	case <-w.release:
		return nil
	case <-ctx.Done():
		close(w.cancelled)
		return ctx.Err()
	}
}

func newBlockWorker() *blockWorker {
	return &blockWorker{started: make(chan struct{}), release: make(chan struct{}), cancelled: make(chan struct{})}
}

// startBlockedJob starts a client whose only job is running and waiting on w.release.
func startBlockedJob(t *testing.T, db *bun.DB, dialect string, w *blockWorker) (*river.Client[*sql.Tx], int64) {
	t.Helper()
	workers := river.NewWorkers()
	river.AddWorker(workers, w)
	client, err := jobs.NewClient(db, dialect, &river.Config{
		Logger:  slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelWarn})),
		Workers: workers,
		Queues:  map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 1}},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	// As in run: River must not stop when the signal context is cancelled.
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
		w := newBlockWorker()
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
		w := newBlockWorker()
		client, id := startBlockedJob(t, db, dialect, w)

		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		if err := jobs.Stop(ctx, client); err == nil {
			t.Fatal("Stop returned nil, want the time limit's error")
		}
		// StopAndCancel waits at most 5 s after the 200 ms limit.
		if took := time.Since(start); took >= 5*time.Second {
			t.Fatalf("Stop took %s, want under 5 s", took)
		}
		select {
		case <-w.cancelled:
		default:
			t.Fatal("the job's context was not cancelled")
		}
		// River puts a job stopped by shutdown back as available, to run again.
		if got := jobState(t, client, id); got != rivertype.JobStateAvailable {
			t.Fatalf("job state %s, want available", got)
		}
	})
}
