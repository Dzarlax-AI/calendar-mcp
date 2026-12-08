package syncengine

import (
	"context"
	"errors"
	"log"
	"regexp"
	"strconv"

	"google.golang.org/api/googleapi"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/storage"
)

var ErrPendingTargetMutation = errors.New("pending target mutation requires reconciliation")

func (e *Engine) beginMappingMutation(ctx context.Context, m storage.Mapping, kind, targetID string) (storage.Mapping, error) {
	if err := CheckDispatchFence(ctx, e.dispatchFence); err != nil {
		return m, err
	}
	if targetID == "" || (kind != "pending_update" && kind != "pending_delete") || (m.ReconciliationState != "current" && m.ReconciliationState != "legacy" && m.ReconciliationState != "" && m.ReconciliationState != "pending_create") {
		return m, ErrPendingTargetMutation
	}
	if m.Version > 0 && m.ReconciliationState != "pending_create" && m.TargetEventID != targetID {
		return m, ErrPendingTargetMutation
	}
	if m.Version == 0 {
		m.TargetEventID = targetID
		m.ReconciliationState = kind
		incarnation, err := e.mappings.InsertPendingMutationMapping(ctx, m)
		if err != nil {
			return m, err
		}
		if incarnation == "" {
			return m, ErrPendingTargetMutation
		}
		m.Version = 1
		m.Incarnation = incarnation
		return m, nil
	}
	oldVersion := m.Version
	m.TargetEventID = targetID
	m.ReconciliationState = kind
	if err := e.mappings.UpdateMappingCAS(ctx, m, oldVersion); err != nil {
		return m, err
	}
	m.Version++
	return m, nil
}
func (e *Engine) completeMappingMutation(ctx context.Context, pending, replacement storage.Mapping, result *calendar.OperationResult) error {
	if result == nil || result.Status != "completed" {
		return ErrPendingTargetMutation
	}
	if pending.ObjectKind == "cache_instance" {
		if !verifiedCacheTarget(result.Event, pending.TargetEventID, pending.RuleID, pending.SourceEventID) {
			return ErrCacheTargetUnverified
		}
		replacement.TargetETag = result.Event.ETag
	}
	replacement.Version = pending.Version
	replacement.Incarnation = pending.Incarnation
	replacement.ReconciliationState = "current"
	return e.mappings.UpdateMappingCAS(ctx, replacement, pending.Version)
}
func (e *Engine) completeMappingDelete(ctx context.Context, pending storage.Mapping, result *calendar.OperationResult) error {
	if result == nil || result.Status != "completed" {
		return ErrPendingTargetMutation
	}
	return e.mappings.DeleteMappingCAS(ctx, pending.ID, pending.Incarnation, pending.Version)
}

// reconcileNoDispatchMutation returns a pending_update/pending_delete intent
// to its exact predecessor after a definitive no-dispatch: a stable mapping,
// or a pending_create intent that still holds only its placeholder target.
// A failed fence or CAS leaves the intent and run reservation protected.
func (e *Engine) reconcileNoDispatchMutation(ctx context.Context, previous, pending storage.Mapping, cause error) error {
	if !calendar.IsDefinitiveNoDispatch(cause) {
		return cause
	}
	unreconciled := func(err error) error { return &Failure{Stage: "target_pre_dispatch_unreconciled", Cause: err} }
	if previous.Version < 1 || previous.ID != pending.ID || previous.Incarnation != pending.Incarnation || !restorableNoDispatchPredecessor(previous) || (pending.ReconciliationState != "pending_update" && pending.ReconciliationState != "pending_delete") {
		return unreconciled(cause)
	}
	restorer, ok := e.dispatchFence.(interface {
		RestoreMappingAfterNoDispatch(context.Context, storage.Mapping, storage.Mapping) error
	})
	if !ok {
		return unreconciled(cause)
	}
	if err := restorer.RestoreMappingAfterNoDispatch(ctx, previous, pending); err != nil {
		return unreconciled(errors.Join(cause, err))
	}
	if e.onNoDispatch != nil {
		e.onNoDispatch()
	}
	return &Failure{Stage: "target_pre_dispatch", Cause: cause}
}

func restorableNoDispatchPredecessor(m storage.Mapping) bool {
	switch m.ReconciliationState {
	case "current", "legacy", "":
		return true
	case "pending_create":
		return m.TargetEventID == "pending:"+m.ID && m.TargetETag == ""
	}
	return false
}

// refusedTargetEvents lets a cached-instance run carry on past an event the
// target refused. Such a refusal is definitive (nothing was sent) and its
// mapping is already back to its predecessor, so this event leaves no
// unknown outcome. One bad event no longer holds back every other copy.
type refusedTargetEvents struct {
	count int
	first error
}

func (r *refusedTargetEvents) skip(rule storage.Rule, err error) bool {
	var failure *Failure
	if rule.SyncMode != "cached_instances" || !errors.As(err, &failure) || failure.Stage != "target_pre_dispatch" {
		return false
	}
	r.count++
	log.Printf("sync rule %s: target refused one event before dispatch; left unchanged (%s)", rule.ID, refusalDetail(err))
	if r.first == nil {
		r.first = err
	}
	return true
}

// finish keeps a run that changed nothing failed, so a target that refuses
// every event (lost access, a provider-wide rejection) is not reported as a
// healthy run. Otherwise the run succeeds and counts the refusals as warnings.
func (r *refusedTargetEvents) finish(result Result) (Result, error) {
	if r.count == 0 {
		return result, nil
	}
	if result.Created+result.Updated+result.Deleted == 0 {
		return result, r.first
	}
	result.RefusedTargetEvents = r.count
	result.Warnings += r.count
	return result, nil
}

var refusalReasonPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)

// refusalDetail keeps only the HTTP status and Google's machine reason, never
// provider message text or event data.
func refusalDetail(err error) string {
	var api *googleapi.Error
	if !errors.As(err, &api) {
		return "status=unknown"
	}
	detail := "status=" + strconv.Itoa(api.Code)
	for _, item := range api.Errors {
		if refusalReasonPattern.MatchString(item.Reason) {
			return detail + " reason=" + item.Reason
		}
	}
	return detail
}
