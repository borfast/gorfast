package bunstore

import "time"

// SetChallengeClock replaces the store's clock, for tests.
func SetChallengeClock(s *ChallengeStore, now func() time.Time) { s.now = now }

// SetLimiterClock replaces the limiter's clock, for tests.
func SetLimiterClock(l *Limiter, now func() time.Time) { l.now = now }
