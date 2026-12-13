package jobs_test

import (
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/borfast/sulis"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"

	"github.com/borfast/gorfast/auth/bunstore"
	"github.com/borfast/gorfast/examples/todo/internal/jobs"
	"github.com/borfast/gorfast/examples/todo/internal/storage"
)

func TestCleanSessionsWorker(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, _ string) {
		if err := storage.Apply(t.Context(), db); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		sessions := bunstore.NewSessionStore(db)
		now := time.Now().UTC()
		for hash, expires := range map[string]time.Time{"expired": now.Add(-time.Hour), "live": now.Add(time.Hour)} {
			session := &sulis.Session{
				ID: uuid.NewV7(), UserID: uuid.NewV7(), TokenHash: hash, ExpiresAt: expires,
				CreatedAt: now.Add(-2 * time.Hour), AuthenticatedAt: now.Add(-2 * time.Hour), LastSeenAt: now.Add(-2 * time.Hour),
				IP: "192.0.2.1", UserAgent: "test",
			}
			if err := sessions.CreateSession(t.Context(), session); err != nil {
				t.Fatalf("CreateSession %s: %v", hash, err)
			}
		}

		worker := &jobs.CleanSessionsWorker{Sessions: sessions}
		if err := worker.Work(t.Context(), &river.Job[jobs.CleanSessionsArgs]{}); err != nil {
			t.Fatalf("Work: %v", err)
		}

		if _, err := sessions.GetSessionByTokenHash(t.Context(), "expired"); !errors.Is(err, sulis.ErrSessionNotFound) {
			t.Errorf("the expired session: %v, want ErrSessionNotFound", err)
		}
		if _, err := sessions.GetSessionByTokenHash(t.Context(), "live"); err != nil {
			t.Errorf("the live session: %v, want it kept", err)
		}
	})
}
