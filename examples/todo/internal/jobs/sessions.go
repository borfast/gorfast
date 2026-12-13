package jobs

import (
	"context"
	"time"

	"github.com/riverqueue/river"

	"github.com/borfast/gorfast/auth/bunstore"
)

// CleanSessionsArgs is the job that deletes expired sessions.
// Sulis never deletes them, and each one keeps an IP address and a user agent.
type CleanSessionsArgs struct{}

func (CleanSessionsArgs) Kind() string { return "clean_sessions" }

// CleanSessionsWorker deletes expired sessions.
type CleanSessionsWorker struct {
	river.WorkerDefaults[CleanSessionsArgs]
	Sessions *bunstore.SessionStore
}

func (w *CleanSessionsWorker) Work(ctx context.Context, _ *river.Job[CleanSessionsArgs]) error {
	return w.Sessions.CleanExpired(ctx)
}

// CleanSessionsJob runs CleanSessionsArgs every hour, and once at start.
func CleanSessionsJob() *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(time.Hour),
		func() (river.JobArgs, *river.InsertOpts) { return CleanSessionsArgs{}, nil },
		&river.PeriodicJobOpts{RunOnStart: true},
	)
}
