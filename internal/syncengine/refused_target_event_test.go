package syncengine

import (
	"errors"
	"testing"
	"time"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/storage"
)

// refusalFixture copies two cached events, then edits both sources. Each test
// decides which copy the target refuses.
func refusalFixture(t *testing.T) (*Engine, *fakeV2Provider, *fakeMappings, storage.Rule, cacheExecutionBatch, *int) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	event := func(id string, offset time.Duration) calendar.EventV2 {
		return calendar.EventV2{CalendarID: "google:source", ID: id, Title: "Meeting " + id, SourceAttendeesComplete: true,
			Start: calendar.EventTime{DateTime: now.Add(offset).Format(time.RFC3339), TimeZone: "UTC"},
			End:   calendar.EventTime{DateTime: now.Add(offset + time.Hour).Format(time.RFC3339), TimeZone: "UTC"}}
	}
	target := &fakeV2Provider{name: "google", uniqueCreatedIDs: true}
	mappings := &fakeMappings{values: map[string]storage.Mapping{}}
	engine := testNew(calendar.NewRegistry([]calendar.Provider{target}), mappings)
	attempts := new(int)
	engine.WithDispatchFence(noDispatchRestoreFence{mappings: mappings}).
		WithDispatchObserver(func() { *attempts++ }).
		WithNoDispatchObserver(func() { *attempts-- })
	rule := storage.Rule{ID: "rule", SourceCalendarID: "google:source", TargetCalendarID: "google:target", State: "enabled", SyncMode: "cached_instances", IntervalSeconds: 600, LookaheadDays: 14, RecurrenceMode: "preserve", NotificationPolicy: "none"}
	batch := cacheExecutionBatch{Events: []calendar.EventV2{event("a", time.Hour), event("b", 3*time.Hour)}, Timezone: "UTC", WindowStart: now.Add(-time.Hour), WindowEnd: now.Add(24 * time.Hour), HistoryComplete: true}
	if result, err := engine.runCachedBatch(t.Context(), rule, batch, false); err != nil || result.Created != 2 {
		t.Fatalf("initial copy: %+v %v", result, err)
	}
	for i := range batch.Events {
		batch.Events[i].Title += " (moved)"
	}
	*attempts = 0
	return engine, target, mappings, rule, batch, attempts
}

func mappingByTarget(t *testing.T, mappings *fakeMappings, targetID string) storage.Mapping {
	t.Helper()
	for _, m := range mappings.values {
		if m.TargetEventID == targetID {
			return m
		}
	}
	t.Fatalf("no mapping for %s: %+v", targetID, mappings.values)
	return storage.Mapping{}
}

// One event the target refuses must not hold back the other copies, and the
// refused one stays as it was, to be retried next run.
func TestCachedRunSkipsEventRefusedBeforeDispatch(t *testing.T) {
	engine, target, mappings, rule, batch, attempts := refusalFixture(t)
	before := mappingByTarget(t, mappings, "target-1")
	target.refuse = map[string]error{"target-1": calendar.DefinitiveNoDispatch(errors.New("private provider text"))}

	result, err := engine.runCachedBatch(t.Context(), rule, batch, false)
	if err != nil {
		t.Fatalf("run failed on a single refused event: %v", err)
	}
	if result.Updated != 1 || result.RefusedTargetEvents != 1 || result.Warnings != 1 {
		t.Fatalf("result = %+v", result)
	}
	if target.updated != 2 || *attempts != 1 {
		t.Fatalf("updates sent=%d, unresolved dispatches=%d", target.updated, *attempts)
	}
	refused := mappingByTarget(t, mappings, "target-1")
	if refused.ReconciliationState != "current" || refused.ContentHash != before.ContentHash {
		t.Fatalf("refused mapping changed: %+v, before %+v", refused, before)
	}
	if other := mappingByTarget(t, mappings, "target-2"); other.ReconciliationState != "current" || other.TargetETag != "synthetic-next-etag" {
		t.Fatalf("other copy not updated: %+v", other)
	}

	// Once the target accepts it again, the refused copy catches up.
	target.refuse = nil
	result, err = engine.runCachedBatch(t.Context(), rule, batch, false)
	if err != nil || result.Updated != 1 || result.RefusedTargetEvents != 0 {
		t.Fatalf("retry = %+v %v", result, err)
	}
}

// A run in which every change was refused still fails, so a target that
// refuses everything does not look healthy. Nothing was dispatched, so the
// worker can still release its reservation.
func TestCachedRunFailsWhenEveryChangeIsRefused(t *testing.T) {
	engine, target, _, rule, batch, attempts := refusalFixture(t)
	refusal := calendar.DefinitiveNoDispatch(errors.New("private provider text"))
	target.refuse = map[string]error{"target-1": refusal, "target-2": refusal}

	_, err := engine.runCachedBatch(t.Context(), rule, batch, false)
	if FailureCode(err) != "sync_target_pre_dispatch" {
		t.Fatalf("err = %v (%s)", err, FailureCode(err))
	}
	if *attempts != 0 {
		t.Fatalf("unresolved dispatches = %d", *attempts)
	}
}

// An error that may have reached the provider still stops the run at once.
func TestCachedRunStopsOnPossiblyDispatchedError(t *testing.T) {
	engine, target, _, rule, batch, _ := refusalFixture(t)
	target.refuse = map[string]error{"target-1": errors.New("connection reset")}

	if _, err := engine.runCachedBatch(t.Context(), rule, batch, false); err == nil {
		t.Fatal("run continued past an unknown outcome")
	}
	if target.updated != 1 {
		t.Fatalf("updates sent after an unknown outcome: %d", target.updated)
	}
}
