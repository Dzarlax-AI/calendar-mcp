package storage

import (
	"time"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/calendarprojection"
)

// projectionObservationMargin keeps instances near the window edges, so a
// timezone or all-day boundary can never drop a cancellation the window
// still covers.
const projectionObservationMargin = 48 * time.Hour

// pruneProjectionObservations drops journal entries that can never take part
// in a copy decision for the snapshot window [start, end):
//
//   - an unresolved window eviction: an object that was never in the
//     projection left the window;
//   - an unresolved cancellation whose original start lies outside the window:
//     Google reports one per future instance when a series is ended or split,
//     decades ahead of the window.
//
// Unresolved entries carry no previous identity and never authorize a target
// deletion; the copy engine only counts the in-window ones for its warning.
// Resolved entries and entries without a readable start are always kept.
// Without this the journal is cumulative and a few edited series fill it to
// maxProjectionObservationBytes, after which no snapshot can be published.
func pruneProjectionObservations(in []calendarprojection.RemovalObservation, start, end time.Time) []calendarprojection.RemovalObservation {
	out := make([]calendarprojection.RemovalObservation, 0, len(in))
	for _, o := range in {
		if !o.Unresolved || o.PreviousIdentity != "" {
			out = append(out, o)
			continue
		}
		if o.Removal.Reason == calendar.EventSyncWindowEviction {
			continue
		}
		if at, ok := observationStart(o.Removal.OriginalStart); ok && (at.Before(start.Add(-projectionObservationMargin)) || !at.Before(end.Add(projectionObservationMargin))) {
			continue
		}
		out = append(out, o)
	}
	return out
}

func observationStart(t *calendar.EventTime) (time.Time, bool) {
	if t == nil {
		return time.Time{}, false
	}
	if t.DateTime != "" {
		at, err := time.Parse(time.RFC3339, t.DateTime)
		return at, err == nil
	}
	if t.Date != "" {
		at, err := time.Parse(time.DateOnly, t.Date)
		return at, err == nil
	}
	return time.Time{}, false
}
