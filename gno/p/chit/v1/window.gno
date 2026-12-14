package chit

// CloseGrace is how long, in seconds, a provider has to settle after the
// owner closes a channel before its remaining funds return to the owner.
const CloseGrace = 3600

// Deadline returns the moment (unix seconds) a channel stops being settleable:
// its expiry, or closedAt plus CloseGrace if that comes first. A settle is
// valid while now < Deadline; the owner reclaims from Deadline on, so the two
// never overlap. closedAt 0 means the channel was not closed.
func Deadline(expiresAt, closedAt int64) int64 {
	if closedAt <= 0 || closedAt >= expiresAt || closedAt > expiresAt-CloseGrace {
		return expiresAt
	}
	return closedAt + CloseGrace
}

// Acceptable reports whether a provider may still accept a receipt at now
// (unix seconds) on a channel whose deadline is deadline, keeping margin
// seconds to settle before it passes.
func Acceptable(now, deadline, margin int64) bool {
	if now >= deadline {
		return false
	}
	if margin < 0 {
		margin = 0
	}
	// deadline > now, so the difference fits in uint64 even at the int64 extremes
	return uint64(deadline)-uint64(now) > uint64(margin)
}
