package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/calendarprojection"
)

// ProjectionPreviewSnapshot is a point-in-time diagnostic view, not a pin or
// authorization to mutate any calendar. Its contents may become stale.
type ProjectionPreviewSnapshot struct {
	Revision int64
	Timezone string
	Events   []calendar.EventV2
	// ContentDigest identifies the snapshot content a preview was built from
	// (see projectionContentDigest). It is empty when the revision's removal
	// journal is unavailable; enablement then requires the exact revision.
	ContentDigest string
}

// ReadProjectionPreviewSnapshot uses only the local store. It fails closed if
// the source is unavailable or the private snapshot envelope is malformed.
// No provider read or fallback is performed.
func (s *Store) ReadProjectionPreviewSnapshot(ctx context.Context, calendarID string, start, end, now time.Time, maxAge time.Duration) (ProjectionPreviewSnapshot, error) {
	var out ProjectionPreviewSnapshot
	candidate, err := s.InspectProjectionSnapshotCandidate(ctx, calendarID, start, end, now, maxAge)
	if err != nil {
		return out, err
	}
	events, err := decodeProjectionSnapshotPayload(candidate.Snapshot.Payload, calendarID)
	if err != nil {
		return out, ErrProjectionSnapshotUnavailable
	}
	out = ProjectionPreviewSnapshot{Revision: candidate.Snapshot.Revision, Timezone: candidate.CalendarTimezone, Events: events}
	// A revision's provenance is immutable once published, so reading it in a
	// separate statement still describes exactly the snapshot above.
	var raw []byte
	err = s.db.QueryRowContext(ctx, s.query(`SELECT observations FROM projection_revision_provenance WHERE calendar_id=? AND revision=?`), calendarID, candidate.Snapshot.Revision).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var observations []calendarprojection.RemovalObservation
	if err = decodeProjectionPayload(raw, maxProjectionObservationBytes, &observations); err != nil {
		return out, nil
	}
	if out.ContentDigest, err = projectionContentDigest(candidate.Snapshot.Timezone, events, observations); err != nil {
		out.ContentDigest = ""
	}
	return out, nil
}
