package google

import "time"

// skew widens incremental syncs for clock differences.
const skew = 2 * time.Minute

// Incremental is the bookkeeping of a sync that reads only what changed
// since the last one (updatedMin) and, every so often, everything again to
// catch what an incremental sync missed.
type Incremental struct {
	// FullAt is the start of the last full sync, SyncedAt of the last
	// successful one.
	FullAt, SyncedAt time.Time
}

// Plan reports whether the sync starting at start reads in full (the first
// one, or fullEvery after the last full one) and otherwise the updatedMin
// (RFC 3339) to read from.
func (in *Incremental) Plan(start time.Time, fullEvery time.Duration) (full bool, updatedMin string) {
	if in.FullAt.IsZero() || start.Sub(in.FullAt) >= fullEvery {
		return true, ""
	}
	return false, in.SyncedAt.Add(-skew).UTC().Format(time.RFC3339)
}

// Done records a successful sync planned by Plan.
func (in *Incremental) Done(start time.Time, full bool) {
	in.SyncedAt = start
	if full {
		in.FullAt = start
	}
}
