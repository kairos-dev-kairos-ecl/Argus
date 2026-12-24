package auth

import "time"

// SetClock replaces the clock that decides steps, locks and expiry.
func (s *MFAService) SetClock(now func() time.Time) { s.now = now }

// SetClock replaces the clock that decides how long an answer is trusted.
func (c *SessionChecker) SetClock(now func() time.Time) { c.now = now }

// OnCompare calls f before each comparison of a password with a hash.
func (us *UserService) OnCompare(f func(hash []byte)) {
	compare := us.compare
	us.compare = func(hash, password []byte) error {
		f(hash)
		return compare(hash, password)
	}
}
