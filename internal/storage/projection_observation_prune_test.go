package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/calendarprojection"
)

func TestPruneProjectionObservationsKeepsOnlyWindowEvidence(t *testing.T) {
	start := time.Date(2025, 12, 7, 0, 0, 0, 0, time.UTC)
	end := time.Date(2028, 12, 6, 0, 0, 0, 0, time.UTC)
	at := func(v string) *calendar.EventTime { return &calendar.EventTime{DateTime: v, TimeZone: "UTC"} }
	cancel := func(id string, original *calendar.EventTime) calendarprojection.RemovalObservation {
		return calendarprojection.RemovalObservation{Removal: calendar.EventSyncRemoval{ObjectID: id, Reason: calendar.EventSyncProviderCancellation, OriginalStart: original}, Unresolved: true}
	}
	resolvedFar := cancel("resolved-far", at("2040-01-01T10:00:00Z"))
	resolvedFar.Unresolved, resolvedFar.PreviousIdentity = false, "source\x00occurrence"
	mismatched := cancel("mismatched-far", at("2040-01-01T10:00:00Z"))
	mismatched.PreviousIdentity = "source\x00other"
	unresolvedEviction := cancel("evicted", at("2026-06-01T10:00:00Z"))
	unresolvedEviction.Removal.Reason = calendar.EventSyncWindowEviction
	resolvedEviction := unresolvedEviction
	resolvedEviction.Unresolved, resolvedEviction.PreviousIdentity = false, "source\x00evicted"

	keep := []calendarprojection.RemovalObservation{
		resolvedFar,
		mismatched,
		resolvedEviction,
		cancel("inside", at("2026-06-01T10:00:00+02:00")),
		cancel("all-day-inside", &calendar.EventTime{Date: "2027-03-01"}),
		cancel("near-start", at("2025-12-06T12:00:00Z")),
		cancel("near-end", at("2028-12-06T12:00:00Z")),
		cancel("no-start", nil),
		cancel("unreadable-start", at("not a time")),
	}
	drop := []calendarprojection.RemovalObservation{
		unresolvedEviction,
		cancel("far-future", at("2087-07-01T10:00:00-06:00")),
		cancel("past", at("2021-03-01T10:00:00Z")),
		cancel("all-day-far", &calendar.EventTime{Date: "2040-01-01"}),
	}
	got := pruneProjectionObservations(append(append([]calendarprojection.RemovalObservation{}, drop...), keep...), start, end)
	if len(got) != len(keep) {
		t.Fatalf("kept %d, want %d: %+v", len(got), len(keep), got)
	}
	for i := range keep {
		if got[i].Removal.ObjectID != keep[i].Removal.ObjectID {
			t.Fatalf("kept[%d] = %q, want %q", i, got[i].Removal.ObjectID, keep[i].Removal.ObjectID)
		}
	}
	if !observationSetContains(got, pruneProjectionObservations(keep, start, end)) {
		t.Fatal("pruned prior journal is not contained in its pruned successor")
	}
}

func TestProjectionFailureReasonIsSpecificAndStatic(t *testing.T) {
	wrapped := fmt.Errorf("finalize alexey@example.invalid: %w", errProjectionJournalTooLarge)
	if got := ProjectionFailureReason(wrapped); got != errProjectionJournalTooLarge.Error() {
		t.Fatalf("reason = %q", got)
	}
	if !errors.Is(wrapped, ErrProjectionPageStage) {
		t.Fatal("specific refusal no longer matches ErrProjectionPageStage")
	}
	if got := ProjectionFailureReason(errors.New("pq: secret detail")); got != "unclassified (*errors.errorString)" {
		t.Fatalf("unclassified reason leaked text: %q", got)
	}
}

// A few ended or split series once filled the cumulative journal with
// distinct unresolved cancellations dated decades past the window. One more
// removal pushed it over the limit and no snapshot could be published again.
func TestProjectionFinalizerPrunesFullJournalSQLite(t *testing.T) {
	s, now := newEventCacheStore(t)
	ensureProjectionPageStagingSchema(t, s)
	ctx := t.Context()
	const id = "calendar"
	if _, err := s.db.ExecContext(ctx, s.query(`UPDATE calendars SET timezone=?,enabled=?,can_read=? WHERE id=?`), "UTC", true, true, id); err != nil {
		t.Fatal(err)
	}
	state, err := s.ClaimDueCalendarSync(ctx, "prune-finalizer", now, now.Add(time.Hour))
	if err != nil || state == nil || state.CalendarID != id {
		t.Fatalf("claim: %v", err)
	}
	if _, err = s.db.ExecContext(ctx, s.query(`UPDATE calendar_sync_state SET cursor=? WHERE calendar_id=?`), "base-cursor", id); err != nil {
		t.Fatal(err)
	}
	event := calendar.EventV2{ID: "kept", CalendarID: id, Provider: "google", Start: calendar.EventTime{DateTime: now.Add(time.Hour).Format(time.RFC3339), TimeZone: "UTC"}, End: calendar.EventTime{DateTime: now.Add(2 * time.Hour).Format(time.RFC3339), TimeZone: "UTC"}}
	if err = s.UpsertCachedEvent(ctx, event, now); err != nil {
		t.Fatal(err)
	}
	payload, err := encodeProjectionSnapshotPayload([]calendar.EventV2{event}, id)
	if err != nil {
		t.Fatal(err)
	}
	baseRevision := int64(0)
	base := ProjectionSnapshotInput{CalendarID: id, StageID: "prune-base-0123456789", Timezone: "UTC", BaseRevision: &baseRevision, WindowStart: state.WindowStart, WindowEnd: state.WindowEnd, CompletedAt: now, Cursor: "base-cursor", Payload: payload, Complete: true}
	if err = s.StageProjectionSnapshot(ctx, base); err != nil {
		t.Fatal(err)
	}
	if _, err = s.PublishProjectionSnapshot(ctx, id, base.StageID); err != nil {
		t.Fatal(err)
	}
	seedVerifiedProjectionSnapshot(t, s, id, 1)

	inWindow := calendarprojection.RemovalObservation{Removal: calendar.EventSyncRemoval{ObjectID: "in-window", Reason: calendar.EventSyncProviderCancellation}, Unresolved: true}
	prior := []calendarprojection.RemovalObservation{inWindow}
	far := state.WindowEnd.AddDate(5, 0, 0)
	for size := 0; size < maxProjectionObservationBytes-400; {
		i := len(prior)
		o := calendarprojection.RemovalObservation{Removal: calendar.EventSyncRemoval{ObjectID: fmt.Sprintf("series_%08d", i), Reason: calendar.EventSyncProviderCancellation, SeriesID: "series", OriginalStart: &calendar.EventTime{DateTime: far.Add(time.Duration(i) * time.Hour).Format(time.RFC3339), TimeZone: "UTC"}}, Unresolved: true}
		raw, _ := json.Marshal(o)
		size += len(raw) + 1
		prior = append(prior, o)
	}
	raw, err := json.Marshal(prior)
	if err != nil || len(raw) > maxProjectionObservationBytes {
		t.Fatalf("seed journal: %d bytes %v", len(raw), err)
	}
	if _, err = s.db.ExecContext(ctx, s.query(`INSERT INTO projection_revision_provenance(calendar_id,revision,observations) VALUES(?,?,?)`), id, 1, raw); err != nil {
		t.Fatal(err)
	}

	in := ProjectionPageAttemptInput{CalendarID: id, AttemptID: "prune-attempt-0123456789", Timezone: "UTC", Generation: state.Generation, BaseRevision: 1, BaseCursor: "base-cursor", WindowStart: state.WindowStart, WindowEnd: state.WindowEnd, Mode: calendar.EventSyncIncremental}
	if err = s.StartProjectionPageAttempt(ctx, *state, in, now); err != nil {
		t.Fatal(err)
	}
	// Without pruning this removal takes the journal over the limit.
	newID := "new-cancellation-" + fmt.Sprintf("%0400d", 0)
	page := calendar.EventSyncPage{SourceTimeZone: "UTC", Complete: true, NextCursor: "new-cursor", DeletedEventIDs: []string{newID}, Removals: []calendar.EventSyncRemoval{{ObjectID: newID, Reason: calendar.EventSyncProviderCancellation}}}
	revision, err := s.finalizeSourceProjectionPage(ctx, *state, in.AttemptID, 0, "", "UTC", page, now, now.Add(time.Hour))
	if err != nil || revision != 2 {
		t.Fatalf("finalize: %d %v (%s)", revision, err, ProjectionFailureReason(err))
	}
	var provenance []byte
	if err = s.db.QueryRowContext(ctx, s.query(`SELECT observations FROM projection_revision_provenance WHERE calendar_id=? AND revision=?`), id, 2).Scan(&provenance); err != nil {
		t.Fatal(err)
	}
	var got []calendarprojection.RemovalObservation
	if err = json.Unmarshal(provenance, &got); err != nil || len(got) != 2 || got[0].Removal.ObjectID != "in-window" || got[1].Removal.ObjectID != newID {
		t.Fatalf("pruned journal = %d entries %v", len(got), err)
	}
	var cursor string
	if err = s.db.QueryRowContext(ctx, s.query(`SELECT cursor FROM projection_snapshots WHERE calendar_id=? AND revision=?`), id, 2).Scan(&cursor); err != nil || cursor != "new-cursor" {
		t.Fatalf("published cursor = %q %v", cursor, err)
	}
}
