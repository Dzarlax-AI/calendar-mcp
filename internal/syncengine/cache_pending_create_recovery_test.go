package syncengine

import (
	"errors"
	"testing"
	"time"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/calendarprojection"
	"calendar-mcp/internal/storage"
)

// A crash between the provider create and the mapping commit leaves a
// pending_create intent without a target ETag. Recovery must use the copy it
// finds by sync marker instead of wedging the rule on every later run.
func TestCachePendingCreateRecoveryUsesVerifiedCopy(t *testing.T) {
	engine, target, mappings, rule, batch, sourceID := pendingCreateFixture(t)

	result, err := engine.runCachedBatch(t.Context(), rule, batch, false)
	if err != nil {
		t.Fatalf("recovery failed: %v", err)
	}
	if target.created != 1 || target.updated != 1 || result.Updated != 1 {
		t.Fatalf("created=%d updated=%d result=%+v", target.created, target.updated, result)
	}
	if target.lastUpdate.ExpectedETag != "copy-etag" || target.lastUpdate.ExpectedSyncMarker == nil || target.lastUpdate.ExpectedSyncMarker.SourceEventID != sourceID {
		t.Fatalf("update preconditions = %q %+v", target.lastUpdate.ExpectedETag, target.lastUpdate.ExpectedSyncMarker)
	}
	for _, m := range mappings.values {
		if m.ReconciliationState != "current" || m.TargetEventID != "target-event" || m.TargetETag == "" {
			t.Fatalf("mapping after recovery = %+v", m)
		}
	}
	if _, err := engine.runCachedBatch(t.Context(), rule, batch, false); err != nil {
		t.Fatalf("run after recovery failed: %v", err)
	}
}

func TestCachePendingCreateRecoveryRejectsUnownedCopy(t *testing.T) {
	engine, target, _, rule, batch, _ := pendingCreateFixture(t)
	target.recovered.Google.PrivateProperties["calendar_sync_rule"] = "other-rule"
	if _, err := engine.runCachedBatch(t.Context(), rule, batch, false); !errors.Is(err, ErrCacheTargetUnverified) {
		t.Fatalf("err = %v, want unverified target", err)
	}
	if target.updated != 0 {
		t.Fatalf("updated an unowned copy")
	}
}

func TestCachePendingCreateCancelledDeletesVerifiedCopy(t *testing.T) {
	engine, target, mappings, rule, batch, _ := pendingCreateFixture(t)
	event := batch.Events[0]
	identity, err := calendarprojection.Identity(event.CalendarID, event)
	if err != nil {
		t.Fatal(err)
	}
	batch.Events = nil
	batch.Removals = []calendarprojection.RemovalObservation{{Removal: calendar.EventSyncRemoval{ObjectID: event.ID, Reason: calendar.EventSyncProviderCancellation}, PreviousIdentity: identity}}
	if _, err := engine.runCachedBatch(t.Context(), rule, batch, false); err != nil {
		t.Fatalf("cancelled recovery failed: %v", err)
	}
	if target.deleted != 1 || target.lastDelete.Ref.EventID != "target-event" {
		t.Fatalf("deleted=%d ref=%+v", target.deleted, target.lastDelete.Ref)
	}
	if target.lastDelete.ExpectedETag != "copy-etag" || target.lastDelete.ExpectedSyncMarker == nil || target.lastDelete.ExpectedSyncMarker.RuleID != rule.ID {
		t.Fatalf("delete preconditions = %q %+v", target.lastDelete.ExpectedETag, target.lastDelete.ExpectedSyncMarker)
	}
	if len(mappings.values) != 0 {
		t.Fatalf("mappings left after delete: %+v", mappings.values)
	}
}

func pendingCreateFixture(t *testing.T) (*Engine, *fakeV2Provider, *fakeMappings, storage.Rule, cacheExecutionBatch, string) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	start := calendar.EventTime{DateTime: now.Add(time.Hour).Format(time.RFC3339), TimeZone: "UTC"}
	end := calendar.EventTime{DateTime: now.Add(2 * time.Hour).Format(time.RFC3339), TimeZone: "UTC"}
	event := calendar.EventV2{CalendarID: "google:source", ID: "src", Start: start, End: end, Title: "Meeting", SourceAttendeesComplete: true}
	target := &fakeV2Provider{name: "google"}
	mappings := &fakeMappings{values: map[string]storage.Mapping{}}
	engine := testNew(calendar.NewRegistry([]calendar.Provider{target}), mappings)
	rule := storage.Rule{ID: "rule", SourceCalendarID: event.CalendarID, TargetCalendarID: "google:target", State: "paused", SyncMode: "cached_instances", IntervalSeconds: 600, LookaheadDays: 14, RecurrenceMode: "preserve", NotificationPolicy: "none"}
	batch := cacheExecutionBatch{Events: []calendar.EventV2{event}, Timezone: "UTC", WindowStart: now.Add(-time.Hour), WindowEnd: now.Add(24 * time.Hour), HistoryComplete: true}

	// Create once, then rewind the mapping to the state a crash right after
	// the provider create would leave behind.
	if _, err := engine.runCachedBatch(t.Context(), rule, batch, false); err != nil {
		t.Fatal(err)
	}
	if len(mappings.values) != 1 {
		t.Fatalf("mappings = %+v", mappings.values)
	}
	var sourceID string
	for id, m := range mappings.values {
		m.ReconciliationState, m.TargetEventID, m.TargetETag, m.ContentHash = "pending_create", "pending:"+id, "", ""
		mappings.values[id] = m
		sourceID = m.SourceEventID
	}
	target.recovered = &calendar.EventV2{ID: "target-event", CalendarID: "target", Title: "Meeting", Start: start, End: end, ETag: "copy-etag", Google: &calendar.GoogleEventExtension{PrivateProperties: map[string]string{"calendar_sync_rule": rule.ID, "calendar_source_event": sourceID}}}
	return engine, target, mappings, rule, batch, sourceID
}
