package storage

import (
	"errors"
	"testing"
	"time"
)

// noDispatchRestoreSetup creates a rule, a claimed job and a pending_create
// intent, the state a crashed cache-copy create leaves behind.
func noDispatchRestoreSetup(t *testing.T, s *Store) (*Job, Mapping) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.CreateConnection(ctx, Connection{ID: "c", Provider: "google", AccountFingerprint: "synthetic", Status: "connected", EncryptedCredentials: []byte("synthetic"), CredentialVersion: 1, ScopesJSON: "[]", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"source", "target"} {
		if err := s.UpsertCalendar(ctx, Calendar{ID: id, ConnectionID: "c", ProviderCalendarID: id, Name: id, CanRead: true, CanWrite: true, DiscoveredAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CreateRule(ctx, Rule{ID: "r", SourceCalendarID: "source", TargetCalendarID: "target", State: "enabled", IntervalSeconds: 600, LookaheadDays: 14, RecurrenceMode: "preserve", NotificationPolicy: "none", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.EnqueueJob(ctx, Job{ID: "j", RuleID: "r", Kind: "manual", State: "pending", AvailableAt: now, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	job, err := s.ClaimJob(ctx, "worker", now)
	if err != nil || job == nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := s.InsertPendingCreateMapping(ctx, Mapping{ID: "m", RuleID: "r", SourceEventID: "event", TargetEventID: "pending:m", LastSeenAt: now, ReconciliationState: "pending_create"}); err != nil {
		t.Fatal(err)
	}
	return job, readOnlyMapping(t, s)
}

func readOnlyMapping(t *testing.T, s *Store) Mapping {
	t.Helper()
	got, err := s.ListMappings(t.Context(), "r")
	if err != nil || len(got) != 1 {
		t.Fatalf("mappings %+v: %v", got, err)
	}
	return got[0]
}

func TestRestoreMappingAfterNoDispatchToPendingCreate(t *testing.T) {
	for _, kind := range []string{"pending_update", "pending_delete"} {
		t.Run(kind, func(t *testing.T) { testRestoreToPendingCreate(t, newSQLiteStore(t), kind) })
	}
}

func testRestoreToPendingCreate(t *testing.T, s *Store, kind string) {
	ctx := t.Context()
	job, intent := noDispatchRestoreSetup(t, s)
	pending := intent
	pending.ReconciliationState, pending.TargetEventID = kind, "copy"
	if err := s.UpdateMappingCAS(ctx, pending, intent.Version); err != nil {
		t.Fatal(err)
	}
	pending.Version++
	previous := intent
	previous.Version = pending.Version

	for name, bad := range map[string]func(Mapping) Mapping{
		"provider target":   func(m Mapping) Mapping { m.TargetEventID = "copy"; return m },
		"foreign target":    func(m Mapping) Mapping { m.TargetEventID = "pending:other"; return m },
		"target etag":       func(m Mapping) Mapping { m.TargetETag = "etag"; return m },
		"other incarnation": func(m Mapping) Mapping { m.Incarnation = "new:other"; return m },
	} {
		if err := s.RestoreMappingAfterNoDispatchCAS(ctx, bad(previous), pending.Version, *job); !errors.Is(err, ErrMappingConflict) {
			t.Fatalf("%s restored: %v", name, err)
		}
	}
	stale := *job
	stale.Attempt++
	if err := s.RestoreMappingAfterNoDispatchCAS(ctx, previous, pending.Version, stale); !errors.Is(err, ErrMappingConflict) {
		t.Fatalf("stale job restored: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, s.query(`UPDATE sync_jobs SET lease_until=? WHERE id=?`), time.Now().UTC().Add(-time.Minute), job.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RestoreMappingAfterNoDispatchCAS(ctx, previous, pending.Version, *job); !errors.Is(err, ErrMappingConflict) {
		t.Fatalf("expired job restored: %v", err)
	}
	if got := readOnlyMapping(t, s); got.ReconciliationState != kind || got.Version != pending.Version {
		t.Fatalf("rejected restore changed the row: %+v", got)
	}
	if _, err := s.db.ExecContext(ctx, s.query(`UPDATE sync_jobs SET lease_until=? WHERE id=?`), time.Now().UTC().Add(time.Hour), job.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RestoreMappingAfterNoDispatchCAS(ctx, previous, pending.Version, *job); err != nil {
		t.Fatal(err)
	}
	got := readOnlyMapping(t, s)
	if got.ReconciliationState != "pending_create" || got.TargetEventID != "pending:m" || got.TargetETag != "" || got.Incarnation != intent.Incarnation || got.Version != pending.Version+1 {
		t.Fatalf("restoration: %+v", got)
	}
	if err := s.RestoreMappingAfterNoDispatchCAS(ctx, previous, pending.Version, *job); !errors.Is(err, ErrMappingConflict) {
		t.Fatalf("stale CAS restored: %v", err)
	}
}

// Only a pending_update/pending_delete row can be restored: a pending_create
// row must not be rewritten through this path.
func TestRestoreMappingAfterNoDispatchRequiresPendingMutationRow(t *testing.T) {
	s := newSQLiteStore(t)
	job, intent := noDispatchRestoreSetup(t, s)
	if err := s.RestoreMappingAfterNoDispatchCAS(t.Context(), intent, intent.Version, *job); !errors.Is(err, ErrMappingConflict) {
		t.Fatalf("pending_create row restored: %v", err)
	}
	if got := readOnlyMapping(t, s); got.Version != intent.Version {
		t.Fatalf("row changed: %+v", got)
	}
}

func TestRestoreMappingAfterNoDispatchFromPendingDelete(t *testing.T) {
	s := newSQLiteStore(t)
	ctx := t.Context()
	job, intent := noDispatchRestoreSetup(t, s)
	current := intent
	current.ReconciliationState, current.TargetEventID, current.TargetETag, current.ContentHash = "current", "copy", "etag", "hash"
	if err := s.UpdateMappingCAS(ctx, current, intent.Version); err != nil {
		t.Fatal(err)
	}
	current.Version++
	pending := current
	pending.ReconciliationState = "pending_delete"
	if err := s.UpdateMappingCAS(ctx, pending, current.Version); err != nil {
		t.Fatal(err)
	}
	pending.Version++
	previous := current
	previous.Version = pending.Version
	if err := s.RestoreMappingAfterNoDispatchCAS(ctx, previous, pending.Version, *job); err != nil {
		t.Fatal(err)
	}
	got := readOnlyMapping(t, s)
	if got.ReconciliationState != "current" || got.TargetEventID != "copy" || got.TargetETag != "etag" || got.ContentHash != "hash" || got.Version != pending.Version+1 {
		t.Fatalf("restoration: %+v", got)
	}
}
