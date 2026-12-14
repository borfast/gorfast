package bunstore_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/borfast/sulis"
	"github.com/borfast/sulis/recovery"
	"github.com/borfast/sulis/totp"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"

	"github.com/borfast/gorfast/auth/bunstore"
	"github.com/borfast/gorfast/internal/testdb"
)

var (
	_ sulis.Limiter    = (*bunstore.Limiter)(nil)
	_ totp.Limiter     = (*bunstore.Limiter)(nil)
	_ recovery.Limiter = (*bunstore.Limiter)(nil)
)

var limiterSecret = bytes.Repeat([]byte("k"), 32)

var limiterT0 = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

// fakeClock is a settable clock shared by the limiters of one test.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func newTestLimiter(t *testing.T, db bun.IDB, clock *fakeClock, opts ...bunstore.LimiterOption) *bunstore.Limiter {
	t.Helper()

	l, err := bunstore.NewLimiter(db, limiterSecret, opts...)
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	bunstore.SetLimiterClock(l, clock.now)
	return l
}

// allowN calls Allow until it fails or n calls succeed, and returns the
// number of successes; any error other than ErrRateLimited fails the test.
func allowN(t *testing.T, l *bunstore.Limiter, key string, n int) int {
	t.Helper()

	for i := range n {
		err := l.Allow(t.Context(), key)
		if errors.Is(err, sulis.ErrRateLimited) {
			return i
		}
		if err != nil {
			t.Fatalf("Allow(%q): %v", key, err)
		}
	}
	return n
}

var testBudget = bunstore.WithLimiterBudget("t:", sulis.Budget{Burst: 3, Interval: time.Minute})

func TestLimiterBurstAndRefill(t *testing.T) {
	testdb.Each(t, func(t *testing.T, db *bun.DB) {
		clock := &fakeClock{t: limiterT0}
		l := newTestLimiter(t, db, clock, testBudget)

		if got := allowN(t, l, "t:a", 10); got != 3 {
			t.Fatalf("allowed %d at start, want 3", got)
		}
		clock.t = clock.t.Add(time.Minute)
		if got := allowN(t, l, "t:a", 10); got != 1 {
			t.Fatalf("allowed %d after 1 min, want 1", got)
		}
		clock.t = clock.t.Add(10 * time.Minute)
		if got := allowN(t, l, "t:a", 10); got != 3 {
			t.Fatalf("allowed %d after 10 min, want 3", got)
		}
	})
}

func TestLimiterDefaults(t *testing.T) {
	testdb.Each(t, func(t *testing.T, db *bun.DB) {
		l := newTestLimiter(t, db, &fakeClock{t: limiterT0})

		if got := allowN(t, l, "password:ip:1.1.1.1", 30); got != 20 {
			t.Fatalf("password:ip: allowed %d, want 20", got)
		}
		if got := allowN(t, l, "nosuchprefix:x", 30); got != 10 {
			t.Fatalf("unknown prefix allowed %d, want 10", got)
		}
	})
}

func TestLimiterClockBehind(t *testing.T) {
	testdb.Each(t, func(t *testing.T, db *bun.DB) {
		clock := &fakeClock{t: limiterT0}
		l := newTestLimiter(t, db, clock, testBudget)

		if got := allowN(t, l, "t:a", 1); got != 1 {
			t.Fatalf("first Allow failed")
		}
		clock.t = clock.t.Add(-time.Hour)
		if got := allowN(t, l, "t:a", 10); got != 2 {
			t.Fatalf("allowed %d with the clock behind, want 2", got)
		}
	})
}

func TestLimiterNewInstance(t *testing.T) {
	testdb.Each(t, func(t *testing.T, db *bun.DB) {
		clock := &fakeClock{t: limiterT0}
		if got := allowN(t, newTestLimiter(t, db, clock, testBudget), "t:a", 3); got != 3 {
			t.Fatalf("allowed %d, want 3", got)
		}
		err := newTestLimiter(t, db, clock, testBudget).Allow(t.Context(), "t:a")
		if !errors.Is(err, sulis.ErrRateLimited) {
			t.Fatalf("second limiter Allow = %v, want ErrRateLimited", err)
		}
	})
}

func TestLimiterKeyHash(t *testing.T) {
	testdb.Each(t, func(t *testing.T, db *bun.DB) {
		const key = "password:ip:1.1.1.1"
		if err := newTestLimiter(t, db, &fakeClock{t: limiterT0}).Allow(t.Context(), key); err != nil {
			t.Fatalf("Allow: %v", err)
		}

		var stored []byte
		if err := db.NewRaw("SELECT key_hash FROM auth_rate_limit").Scan(t.Context(), &stored); err != nil {
			t.Fatalf("reading key_hash: %v", err)
		}
		mac := hmac.New(sha256.New, limiterSecret)
		mac.Write([]byte(key))
		plain := sha256.Sum256([]byte(key))
		if !bytes.Equal(stored, mac.Sum(nil)) {
			t.Errorf("key_hash = %x, want HMAC-SHA256 %x", stored, mac.Sum(nil))
		}
		if bytes.Equal(stored, plain[:]) || bytes.Equal(stored, []byte(key)) {
			t.Errorf("key_hash %x is a plain hash or the key itself", stored)
		}
	})
}

func TestLimiterDBError(t *testing.T) {
	testdb.Each(t, func(t *testing.T, db *bun.DB) {
		l := newTestLimiter(t, db, &fakeClock{t: limiterT0})
		if err := db.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		err := l.Allow(t.Context(), "password:x")
		if err == nil || errors.Is(err, sulis.ErrRateLimited) {
			t.Fatalf("Allow on a closed db = %v, want a non-ErrRateLimited error", err)
		}
	})
}

func TestLimiterPrune(t *testing.T) {
	testdb.Each(t, func(t *testing.T, db *bun.DB) {
		clock := &fakeClock{t: limiterT0}
		l := newTestLimiter(t, db, clock, testBudget)

		if got := allowN(t, l, "t:a", 1); got != 1 {
			t.Fatal("Allow t:a failed")
		}
		clock.t = clock.t.Add(time.Hour)
		if got := allowN(t, l, "t:b", 1); got != 1 {
			t.Fatal("Allow t:b failed")
		}

		n, err := l.Prune(t.Context())
		if err != nil || n != 1 {
			t.Fatalf("Prune = %d, %v; want 1, nil", n, err)
		}
		var left int
		if err := db.NewRaw("SELECT count(*) FROM auth_rate_limit").Scan(t.Context(), &left); err != nil || left != 1 {
			t.Fatalf("rows left = %d, %v; want 1", left, err)
		}
		// t:b keeps its row: only 2 of its 3 tokens are left.
		if got := allowN(t, l, "t:b", 10); got != 2 {
			t.Fatalf("t:b allowed %d after Prune, want 2", got)
		}
	})
}

// SQLite allows one writer at a time, so only Postgres can show two writers
// racing for the last token.
func TestLimiterConcurrent(t *testing.T) {
	testdb.Each(t, func(t *testing.T, db *bun.DB) {
		if db.Dialect().Name() == dialect.SQLite {
			t.Skip("SQLite has one writer")
		}
		clock := &fakeClock{t: limiterT0}
		budget := bunstore.WithLimiterBudget("c:", sulis.Budget{Burst: 5, Interval: time.Hour})
		limiters := make([]*bunstore.Limiter, 20)
		for i := range limiters {
			limiters[i] = newTestLimiter(t, db, clock, budget)
		}

		start := make(chan struct{})
		errs := make([]error, len(limiters))
		var wg sync.WaitGroup
		for i, l := range limiters {
			wg.Go(func() {
				<-start
				errs[i] = l.Allow(t.Context(), "c:k")
			})
		}
		close(start)
		wg.Wait()

		allowed := 0
		for _, err := range errs {
			switch {
			case err == nil:
				allowed++
			case !errors.Is(err, sulis.ErrRateLimited):
				t.Fatalf("Allow: %v", err)
			}
		}
		if allowed != 5 {
			t.Fatalf("allowed %d of 20, want 5", allowed)
		}
	})
}

func TestNewLimiterSecret(t *testing.T) {
	if _, err := bunstore.NewLimiter(nil, make([]byte, 31)); err == nil {
		t.Fatal("NewLimiter accepted a 31-byte secret")
	}
}

// Integer division would lose the half token left after 90 seconds.
func TestLimiterFractionalRefill(t *testing.T) {
	testdb.Each(t, func(t *testing.T, db *bun.DB) {
		clock := &fakeClock{t: limiterT0}
		l := newTestLimiter(t, db, clock, testBudget)

		allowN(t, l, "t:a", 3)
		clock.t = clock.t.Add(90 * time.Second)
		if got := allowN(t, l, "t:a", 10); got != 1 {
			t.Fatalf("allowed %d after 90 s, want 1", got)
		}
		clock.t = clock.t.Add(30 * time.Second)
		if got := allowN(t, l, "t:a", 10); got != 1 {
			t.Fatalf("allowed %d after 30 s more, want 1", got)
		}
	})
}

func TestNewLimiterSubMicrosecondInterval(t *testing.T) {
	_, err := bunstore.NewLimiter(nil, limiterSecret,
		bunstore.WithLimiterBudget("t:", sulis.Budget{Burst: 3, Interval: 500 * time.Nanosecond}))
	if err == nil {
		t.Fatal("NewLimiter accepted a sub-microsecond interval")
	}
	if _, err := bunstore.NewLimiter(nil, limiterSecret,
		bunstore.WithLimiterBudget("t:", sulis.Budget{Burst: 3, Interval: time.Microsecond})); err != nil {
		t.Fatalf("1µs interval refused: %v", err)
	}
}

func TestLimiterOnKeepsBudget(t *testing.T) {
	testdb.Each(t, func(t *testing.T, db *bun.DB) {
		clock := &fakeClock{t: limiterT0}
		l := newTestLimiter(t, db, clock, testBudget)
		err := db.RunInTx(t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
			if n := allowN(t, l.On(tx), "t:on", 10); n != 3 {
				t.Fatalf("allowed %d on tx, want the budget of 3", n)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}
