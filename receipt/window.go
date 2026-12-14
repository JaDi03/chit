package receipt

import "math"

// DisputeWindow is how long, in seconds, a channel stays settleable after it
// ends (window.gno).
const DisputeWindow = 24 * 60 * 60

// End returns the moment (unix seconds) a channel ends: closedAt if the owner
// closed it before expiry, otherwise expiresAt. closedAt 0 means not closed.
func End(expiresAt, closedAt int64) int64 {
	if closedAt > 0 && closedAt < expiresAt {
		return closedAt
	}
	return expiresAt
}

// Deadline returns the moment a channel stops being settleable: DisputeWindow
// after its End. A settle is valid while now < Deadline.
func Deadline(expiresAt, closedAt int64) int64 {
	end := End(expiresAt, closedAt)
	if end > math.MaxInt64-DisputeWindow {
		return math.MaxInt64
	}
	return end + DisputeWindow
}

// Acceptable reports whether a provider may still accept a receipt at now on
// a channel that ends at end, keeping margin seconds before it.
func Acceptable(now, end, margin int64) bool {
	if now >= end {
		return false
	}
	if margin < 0 {
		margin = 0
	}
	// end > now, so the difference fits in uint64 even at the int64 extremes
	return uint64(end)-uint64(now) > uint64(margin) //nolint:gosec // two's complement difference, as in window.gno
}
