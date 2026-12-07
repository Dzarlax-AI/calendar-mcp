package syncengine

import (
	"errors"
	"testing"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/calendarprojection"
	"calendar-mcp/internal/storage"
)

// noDispatchFixture wires the pending-create fixture to a restoring fence and
// counts provider dispatches the way the worker does before it decides whether
// the global reservation may be released.
func noDispatchFixture(t *testing.T) (*Engine, *fakeV2Provider, *fakeMappings, storage.Rule, cacheExecutionBatch, *int) {
	t.Helper()
	engine, target, mappings, rule, batch, _ := pendingCreateFixture(t)
	attempts := new(int)
	engine.WithDispatchFence(noDispatchRestoreFence{mappings: mappings}).
		WithDispatchObserver(func() { *attempts++ }).
		WithNoDispatchObserver(func() { *attempts-- })
	return engine, target, mappings, rule, batch, attempts
}

func onlyMapping(t *testing.T, mappings *fakeMappings) storage.Mapping {
	t.Helper()
	if len(mappings.values) != 1 {
		t.Fatalf("mappings = %+v", mappings.values)
	}
	for _, m := range mappings.values {
		return m
	}
	panic("unreachable")
}

func cancelledBatch(t *testing.T, batch cacheExecutionBatch) cacheExecutionBatch {
	t.Helper()
	event := batch.Events[0]
	identity, err := calendarprojection.Identity(event.CalendarID, event)
	if err != nil {
		t.Fatal(err)
	}
	batch.Events = nil
	batch.Removals = []calendarprojection.RemovalObservation{{Removal: calendar.EventSyncRemoval{ObjectID: event.ID, Reason: calendar.EventSyncProviderCancellation}, PreviousIdentity: identity}}
	return batch
}

func assertPendingCreateRestored(t *testing.T, before, got storage.Mapping) {
	t.Helper()
	if got.ReconciliationState != "pending_create" || got.TargetEventID != "pending:"+got.ID || got.TargetETag != "" || got.ContentHash != before.ContentHash || got.Incarnation != before.Incarnation || got.Version != before.Version+2 {
		t.Fatalf("restored mapping = %+v, before %+v", got, before)
	}
}

func TestPendingCreateRecoveredUpdateNoDispatchRestoresIntent(t *testing.T) {
	engine, target, mappings, rule, batch, attempts := noDispatchFixture(t)
	before := onlyMapping(t, mappings)
	target.updateErr = calendar.DefinitiveNoDispatch(errors.New("private provider text"))

	_, err := engine.runCachedBatch(t.Context(), rule, batch, false)
	if FailureCode(err) != "sync_target_pre_dispatch" {
		t.Fatalf("err = %v code %s", err, FailureCode(err))
	}
	if target.updated != 1 || *attempts != 0 {
		t.Fatalf("updated=%d outstanding dispatches=%d", target.updated, *attempts)
	}
	assertPendingCreateRestored(t, before, onlyMapping(t, mappings))

	target.updateErr = nil
	if _, err := engine.runCachedBatch(t.Context(), rule, batch, false); err != nil {
		t.Fatalf("recovery after no-dispatch: %v", err)
	}
	if got := onlyMapping(t, mappings); got.ReconciliationState != "current" || got.TargetEventID != "target-event" || got.TargetETag == "" {
		t.Fatalf("mapping after recovery = %+v", got)
	}
}

func TestPendingCreateRecoveredDeleteNoDispatchRestoresIntent(t *testing.T) {
	engine, target, mappings, rule, batch, attempts := noDispatchFixture(t)
	before := onlyMapping(t, mappings)
	cancelled := cancelledBatch(t, batch)
	target.deleteErr = calendar.DefinitiveNoDispatch(errors.New("private provider text"))

	_, err := engine.runCachedBatch(t.Context(), rule, cancelled, false)
	if FailureCode(err) != "sync_target_pre_dispatch" {
		t.Fatalf("err = %v code %s", err, FailureCode(err))
	}
	if target.deleted != 1 || *attempts != 0 {
		t.Fatalf("deleted=%d outstanding dispatches=%d", target.deleted, *attempts)
	}
	assertPendingCreateRestored(t, before, onlyMapping(t, mappings))

	target.deleteErr = nil
	if _, err := engine.runCachedBatch(t.Context(), rule, cancelled, false); err != nil {
		t.Fatalf("recovery after no-dispatch: %v", err)
	}
	if target.deleted != 2 || target.lastDelete.Ref.EventID != "target-event" || len(mappings.values) != 0 {
		t.Fatalf("deleted=%d ref=%+v mappings=%+v", target.deleted, target.lastDelete.Ref, mappings.values)
	}
}

func TestMappedCancellationDeleteNoDispatchRestoresMapping(t *testing.T) {
	engine, target, mappings, rule, batch, attempts := noDispatchFixture(t)
	if _, err := engine.runCachedBatch(t.Context(), rule, batch, false); err != nil {
		t.Fatalf("recovery: %v", err)
	}
	before := onlyMapping(t, mappings)
	if before.ReconciliationState != "current" {
		t.Fatalf("mapping = %+v", before)
	}
	*attempts = 0
	cancelled := cancelledBatch(t, batch)
	target.deleteErr = calendar.DefinitiveNoDispatch(errors.New("private provider text"))

	_, err := engine.runCachedBatch(t.Context(), rule, cancelled, false)
	if FailureCode(err) != "sync_target_pre_dispatch" {
		t.Fatalf("err = %v code %s", err, FailureCode(err))
	}
	if *attempts != 0 {
		t.Fatalf("outstanding dispatches=%d", *attempts)
	}
	got := onlyMapping(t, mappings)
	if got.ReconciliationState != "current" || got.TargetEventID != before.TargetEventID || got.TargetETag != before.TargetETag || got.ContentHash != before.ContentHash || got.Version != before.Version+2 {
		t.Fatalf("restored mapping = %+v, before %+v", got, before)
	}

	target.deleteErr = nil
	if _, err := engine.runCachedBatch(t.Context(), rule, cancelled, false); err != nil {
		t.Fatalf("delete after no-dispatch: %v", err)
	}
	if len(mappings.values) != 0 {
		t.Fatalf("mappings left after delete: %+v", mappings.values)
	}
}

// An unknown outcome must keep the intent and the dispatch count, so the
// worker leaves the global reservation parked.
func TestPendingCreateRecoveredUpdateUnknownOutcomeStaysParked(t *testing.T) {
	engine, target, mappings, rule, batch, attempts := noDispatchFixture(t)
	target.updateErr = errors.New("connection reset")
	if _, err := engine.runCachedBatch(t.Context(), rule, batch, false); err == nil {
		t.Fatal("missing error")
	}
	if *attempts != 1 {
		t.Fatalf("outstanding dispatches=%d", *attempts)
	}
	if got := onlyMapping(t, mappings); got.ReconciliationState != "pending_update" {
		t.Fatalf("mapping = %+v", got)
	}
}

func TestNoDispatchRestoreRejectsPendingCreateWithProviderTarget(t *testing.T) {
	previous := storage.Mapping{ID: "m", RuleID: "r", SourceEventID: "s", TargetEventID: "copy", ReconciliationState: "pending_create", Incarnation: "inc", Version: 1}
	pending := previous
	pending.Version, pending.ReconciliationState = 2, "pending_update"
	mappings := &fakeMappings{values: map[string]storage.Mapping{"m": pending}}
	calls := 0
	e := New(nil, mappings).WithDispatchFence(noDispatchRestoreFence{mappings: mappings}).WithNoDispatchObserver(func() { calls++ })
	err := e.reconcileNoDispatchMutation(t.Context(), previous, pending, calendar.DefinitiveNoDispatch(errors.New("x")))
	if FailureCode(err) != "sync_target_pre_dispatch_unreconciled" || calls != 0 || mappings.values["m"].ReconciliationState != "pending_update" {
		t.Fatalf("err=%v calls=%d mapping=%+v", err, calls, mappings.values["m"])
	}
}
