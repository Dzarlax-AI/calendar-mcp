package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/api/googleapi"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/storage"
	"calendar-mcp/internal/syncengine"
)

// knownWorkerErrors are package-level sentinels with static messages. Their
// text never contains calendar data, so it is safe to log.
var knownWorkerErrors = []error{
	syncengine.ErrCacheTargetUnverified,
	syncengine.ErrPendingTargetMutation,
	syncengine.ErrPendingCreateUnresolved,
	syncengine.ErrMissingSeriesMapping,
	syncengine.ErrUnsafeTargetAttendees,
	syncengine.ErrUnsafeRecurringSync,
	syncengine.ErrDispatchFenceUnavailable,
	storage.ErrProjectionSnapshotUnavailable,
	storage.ErrProjectionSnapshotStale,
	storage.ErrAuthorityChanged,
	storage.ErrAuthorityClosed,
	storage.ErrExclusiveDispatchConflict,
	storage.ErrCalendarSyncLeaseLost,
	storage.ErrMappingConflict,
	storage.ErrRuleConfigChanged,
	storage.ErrCacheExecutionIneligible,
	storage.ErrJobLeaseLost,
	storage.ErrCalendarSyncActive,
	storage.ErrCalendarSyncIneligible,
	storage.ErrNotFound,
}

// workerErrorSummary describes a worker failure without echoing provider or
// storage error text, which can include event titles or account identifiers.
func workerErrorSummary(err error) string {
	if err == nil {
		return ""
	}
	parts := []string{"code=" + syncengine.FailureCode(err)}
	var failure *syncengine.Failure
	if errors.As(err, &failure) && failure.Stage != "" {
		parts = append(parts, "stage="+failure.Stage)
	}
	for _, known := range knownWorkerErrors {
		if errors.Is(err, known) {
			parts = append(parts, fmt.Sprintf("reason=%q", known.Error()))
			break
		}
	}
	var apiErr *calendar.APIError
	if errors.As(err, &apiErr) {
		parts = append(parts, "provider="+apiErr.Provider, "provider_code="+string(apiErr.Code))
	}
	var googleErr *googleapi.Error
	if errors.As(err, &googleErr) {
		parts = append(parts, fmt.Sprintf("http_status=%d", googleErr.Code))
		if detail := googleErrorDetail(err); detail != "" {
			parts = append(parts, detail)
		}
	}
	var syncErr *calendar.EventSyncError
	if errors.As(err, &syncErr) {
		parts = append(parts, "event_sync="+string(syncErr.Class))
	}
	if errors.Is(err, context.DeadlineExceeded) {
		parts = append(parts, "timeout")
	}
	parts = append(parts, fmt.Sprintf("type=%T", err))
	return strings.Join(parts, " ")
}
