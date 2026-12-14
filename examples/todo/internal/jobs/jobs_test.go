package jobs_test

import (
	"context"
	"database/sql"
	"errors"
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
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/dialect/sqlitedialect"
	_ "modernc.org/sqlite"

	"github.com/borfast/gorfast/data"
	"github.com/borfast/gorfast/examples/todo/internal/jobs"
)

// probeArgs is a test-only job whose worker sends N on a channel.
type probeArgs struct {
	N int `json:"n"`
}

func (probeArgs) Kind() string { return "probe" }

type probeWorker struct {
	river.WorkerDefaults[probeArgs]
	got   chan<- int
	sleep time.Duration
}

func (w *probeWorker) Work(ctx context.Context, job *river.Job[probeArgs]) error {
	select {
	case <-time.After(w.sleep):
	case <-ctx.Done():
		return ctx.Err()
	}
	w.got <- job.Args.N
	return nil
}

// postgresDSNEnv names the Postgres DSN for tests. Without it the postgres subtests skip.
const postgresDSNEnv = "GORFAST_TEST_POSTGRES_DSN"

// each runs fn on SQLite and Postgres, each opened as openDatabase opens it, with River migrated.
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

// openPostgres gives each test its own schema, set as the search_path, so tests never collide.
func openPostgres(t *testing.T, dsn string) *bun.DB {
	t.Helper()
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("opening postgres: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	h := fnv.New32a()
	_, _ = h.Write([]byte(t.Name()))
	schema := fmt.Sprintf("jobs_test_%d_%d", os.Getpid(), h.Sum32())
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
	if err := jobs.Migrate(ctx, db, "postgres"); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return db
}

// newClient returns a client with the probe worker. It starts it when queues is true.
func newClient(t *testing.T, db *bun.DB, dialect string, w *probeWorker, queues bool, periodic ...*river.PeriodicJob) *river.Client[*sql.Tx] {
	t.Helper()
	workers := river.NewWorkers()
	river.AddWorker(workers, w)
	cfg := &river.Config{
		Logger:       slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelWarn})),
		Workers:      workers,
		PeriodicJobs: periodic,
	}
	if queues {
		cfg.Queues = map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 10}}
	}
	client, err := jobs.NewClient(db, dialect, cfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if queues {
		if err := client.Start(t.Context()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := client.Stop(ctx); err != nil {
				t.Errorf("Stop: %v", err)
			}
		})
	}
	return client
}

// openSQLite opens a temp SQLite file as openDatabase does, with River migrated.
func openSQLite(t *testing.T) *bun.DB {
	t.Helper()
	sqldb, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "jobs.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("opening sqlite: %v", err)
	}
	sqldb.SetMaxOpenConns(1)
	db := bun.NewDB(sqldb, sqlitedialect.New())
	t.Cleanup(func() { _ = db.Close() })
	if err := jobs.Migrate(t.Context(), db, "sqlite"); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return db
}

func keepTx(tx bun.IDB) (bun.IDB, error) { return tx, nil }

func countProbes(t *testing.T, client *river.Client[*sql.Tx]) int {
	t.Helper()
	res, err := client.JobList(t.Context(), river.NewJobListParams().Kinds("probe"))
	if err != nil {
		t.Fatalf("JobList: %v", err)
	}
	return len(res.Jobs)
}

func TestMigrateTwice(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		// each has already run Migrate once.
		if err := jobs.Migrate(t.Context(), db, dialect); err != nil {
			t.Fatalf("second Migrate: %v", err)
		}
	})
}

func TestJobRuns(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		got := make(chan int, 1)
		client := newClient(t, db, dialect, &probeWorker{got: got}, true)

		if _, err := client.Insert(t.Context(), probeArgs{N: 7}, nil); err != nil {
			t.Fatalf("Insert: %v", err)
		}
		select {
		case n := <-got:
			if n != 7 {
				t.Fatalf("worker got %d, want 7", n)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the job did not run within 5 s")
		}
	})
}

func TestPeriodicJobRuns(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		got := make(chan int, 1)
		periodic := river.NewPeriodicJob(river.PeriodicInterval(time.Hour),
			func() (river.JobArgs, *river.InsertOpts) { return probeArgs{N: 9}, nil },
			&river.PeriodicJobOpts{RunOnStart: true})
		newClient(t, db, dialect, &probeWorker{got: got}, true, periodic)

		// Only the elected leader enqueues periodic jobs.
		select {
		case n := <-got:
			if n != 9 {
				t.Fatalf("worker got %d, want 9", n)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the periodic job did not run within 10 s")
		}
	})
}

func TestInsertTxCommits(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		client := newClient(t, db, dialect, &probeWorker{got: make(chan int, 1)}, false)

		err := data.NewBunRunner(db, keepTx).Run(t.Context(), func(ctx context.Context, tx bun.IDB) (error, error) {
			sqlTx, err := jobs.SQLTx(tx)
			if err != nil {
				return nil, err
			}
			_, err = client.InsertTx(ctx, sqlTx, probeArgs{N: 1}, nil)
			return nil, err
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if n := countProbes(t, client); n != 1 {
			t.Fatalf("got %d probe jobs, want 1", n)
		}
	})
}

func TestInsertTxRollsBack(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		client := newClient(t, db, dialect, &probeWorker{got: make(chan int, 1)}, false)
		errFail := errors.New("fail after insert")

		err := data.NewBunRunner(db, keepTx).Run(t.Context(), func(ctx context.Context, tx bun.IDB) (error, error) {
			sqlTx, err := jobs.SQLTx(tx)
			if err != nil {
				return nil, err
			}
			if _, err := client.InsertTx(ctx, sqlTx, probeArgs{N: 1}, nil); err != nil {
				return nil, err
			}
			return nil, errFail
		})
		if !errors.Is(err, errFail) {
			t.Fatalf("Run returned %v, want %v", err, errFail)
		}
		if n := countProbes(t, client); n != 0 {
			t.Fatalf("got %d probe jobs, want 0", n)
		}
	})
}

func TestSQLiteWriteWhileRiverRuns(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		db, dialect := openSQLite(t), "sqlite"
		ctx := t.Context()
		if _, err := db.ExecContext(ctx, "CREATE TABLE probe_writes (id INTEGER PRIMARY KEY, n INTEGER NOT NULL)"); err != nil {
			t.Fatalf("creating probe_writes: %v", err)
		}
		got := make(chan int, 20)
		client := newClient(t, db, dialect, &probeWorker{got: got, sleep: 200 * time.Millisecond}, true)

		for i := range 20 {
			if _, err := client.Insert(ctx, probeArgs{N: i}, nil); err != nil {
				t.Fatalf("Insert %d: %v", i, err)
			}
		}

		// Start writing once a job has finished, so River is completing jobs, and
		// pace the writes over 1.5 s, so they span its next fetch and completions.
		done := 0
		select {
		case <-got:
			done++
		case <-time.After(5 * time.Second):
			t.Fatal("no job finished within 5 s")
		}
		runner := data.NewBunRunner(db, keepTx)
		doneAtStart := done
		var slowest time.Duration
		for i := range 50 {
			start := time.Now()
			err := runner.Run(ctx, func(ctx context.Context, tx bun.IDB) (error, error) {
				_, err := tx.NewRaw("INSERT INTO probe_writes (n) VALUES (?)", i).Exec(ctx)
				return nil, err
			})
			if err != nil {
				t.Fatalf("write %d: %v", i, err)
			}
			slowest = max(slowest, time.Since(start))
		drain:
			for {
				select {
				case <-got:
					done++
				default:
					break drain
				}
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Logf("slowest write %s; jobs done: %d at the first write, %d after the last", slowest, doneAtStart, done)
		// A write that waited 200 ms, one job's run, would mean River kept the one
		// connection for the length of a job.
		if slowest >= 200*time.Millisecond {
			t.Fatalf("slowest write took %s, want under 200 ms", slowest)
		}

		var rows int
		if err := db.NewRaw("SELECT count(*) FROM probe_writes").Scan(ctx, &rows); err != nil {
			t.Fatalf("counting probe_writes: %v", err)
		}
		if rows != 50 {
			t.Fatalf("got %d rows, want 50", rows)
		}
		for ; done < 20; done++ {
			select {
			case <-got:
			case <-time.After(15 * time.Second):
				t.Fatalf("River finished %d of 20 jobs within 15 s", done)
			}
		}
	})
}

func TestSQLTxRejectsNonTx(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		if _, err := jobs.SQLTx(db); err == nil {
			t.Fatal("SQLTx(*bun.DB) returned nil error")
		}
	})
}

func TestNewClientRejectsUnknownDialect(t *testing.T) {
	each(t, func(t *testing.T, db *bun.DB, dialect string) {
		if _, err := jobs.NewClient(db, "mysql", &river.Config{}); err == nil {
			t.Fatal("NewClient with dialect mysql returned nil error")
		}
	})
}
