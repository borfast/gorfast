package bunstore

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/borfast/sulis"
	"github.com/uptrace/bun"
)

// minLimiterSecret is the shortest HMAC secret NewLimiter accepts.
const minLimiterSecret = 32

// Limiter is a token-bucket limiter in the auth_rate_limit table, shared by every
// copy of an app on one database. Keys are stored only as an HMAC.
type Limiter struct {
	db      bun.IDB
	secret  []byte
	budgets sulis.Budgets
	now     func() time.Time
	err     error // first invalid option, reported by NewLimiter
}

// LimiterOption configures a Limiter.
type LimiterOption func(*Limiter)

// WithLimiterBudget sets the budget for keys carrying prefix, adding to or
// replacing sulis's defaults. The longest matching prefix wins.
func WithLimiterBudget(prefix string, b sulis.Budget) LimiterOption {
	return func(l *Limiter) {
		if b.Interval > 0 && b.Interval.Microseconds() == 0 && l.err == nil {
			l.err = fmt.Errorf("bunstore: limiter budget %q has interval %s, want at least 1µs", prefix, b.Interval)
		}
		l.budgets = l.budgets.With(prefix, b)
	}
}

// NewLimiter returns a Limiter on db with sulis's default budgets. secret keys
// the HMAC of stored keys and must be at least 32 bytes.
func NewLimiter(db bun.IDB, secret []byte, opts ...LimiterOption) (*Limiter, error) {
	if len(secret) < minLimiterSecret {
		return nil, fmt.Errorf("bunstore: limiter secret is %d bytes, want at least %d", len(secret), minLimiterSecret)
	}
	l := &Limiter{
		db:      db,
		secret:  append([]byte(nil), secret...),
		budgets: sulis.DefaultBudgets(),
		now:     time.Now,
	}
	for _, opt := range opts {
		opt(l)
	}
	if l.err != nil {
		return nil, l.err
	}
	return l, nil
}

// On returns a copy of l, with the same secret, budgets and clock, that runs
// its statements on db, for example a transaction.
func (l *Limiter) On(db bun.IDB) *Limiter {
	c := *l
	c.db = db
	return &c
}

// elapsedUS is the time since a row was last counted, or zero when now is
// earlier than that. Both databases lack a common two-argument max.
func elapsedUS(nowExpr, updatedExpr string) string {
	return fmt.Sprintf("(CASE WHEN %[1]s > %[2]s THEN %[1]s - %[2]s ELSE 0 END)", nowExpr, updatedExpr)
}

// tokensNowExpr is the row's tokens plus the refill since it was last counted,
// in floating point (Postgres divides bigints as integers).
func tokensNowExpr(tokens, nowExpr, updated, interval string) string {
	return fmt.Sprintf("(%s + CAST(%s AS DOUBLE PRECISION) / %s)", tokens, elapsedUS(nowExpr, updated), interval)
}

// refilledExpr caps tokensNowExpr at the current budget's burst.
var refilledExpr = func() string {
	sum := tokensNowExpr("auth_rate_limit.tokens", "excluded.updated_us", "auth_rate_limit.updated_us", "excluded.interval_us")
	return fmt.Sprintf("(CASE WHEN %[1]s > excluded.burst THEN excluded.burst ELSE %[1]s END)", sum)
}()

// allowSQL takes one token in a single statement, so two copies of the app
// cannot both take the last one. A row comes back only when a token was taken.
var allowSQL = `INSERT INTO auth_rate_limit (key_hash, tokens, burst, interval_us, updated_us)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (key_hash) DO UPDATE SET
    tokens = ` + refilledExpr + ` - 1,
    burst = excluded.burst,
    interval_us = excluded.interval_us,
    updated_us = CASE WHEN excluded.updated_us > auth_rate_limit.updated_us
        THEN excluded.updated_us ELSE auth_rate_limit.updated_us END
WHERE ` + refilledExpr + ` >= 1
RETURNING 1`

// pruneSQL deletes rows whose bucket has refilled to its burst.
var pruneSQL = "DELETE FROM auth_rate_limit WHERE " +
	tokensNowExpr("tokens", "?0", "updated_us", "interval_us") + " >= burst"

// Allow takes one token for key. It returns sulis.ErrRateLimited when fewer
// than one is left, and any database error as is, which also denies.
func (l *Limiter) Allow(ctx context.Context, key string) error {
	b := l.budgets.For(key)
	if b.Burst <= 0 || b.Interval <= 0 {
		return nil
	}

	var taken int
	err := l.db.NewRaw(allowSQL,
		l.hash(key), float64(b.Burst-1), b.Burst, b.Interval.Microseconds(), l.now().UnixMicro(),
	).Scan(ctx, &taken)
	if errors.Is(err, sql.ErrNoRows) {
		return sulis.ErrRateLimited
	}
	if err != nil {
		return fmt.Errorf("bunstore: rate limit: %w", err)
	}
	return nil
}

// Prune deletes the rows of buckets that are full again and returns how many
// went. Those rows hold nothing a fresh bucket would not.
func (l *Limiter) Prune(ctx context.Context) (int64, error) {
	res, err := l.db.NewRaw(pruneSQL, l.now().UnixMicro()).Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("bunstore: pruning rate limits: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("bunstore: pruning rate limits: %w", err)
	}
	return n, nil
}

func (l *Limiter) hash(key string) []byte {
	mac := hmac.New(sha256.New, l.secret)
	mac.Write([]byte(key))
	return mac.Sum(nil)
}
