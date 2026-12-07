package storage

import (
	"errors"
	"fmt"
)

// projectionFailureReasons are static sentinels, most specific first. Their
// text never contains calendar data, so it is safe to log.
var projectionFailureReasons = []error{
	errProjectionJournalTooLarge,
	errProjectionBaseJournalUnavailable,
	errProjectionSnapshotTooLarge,
	ErrProjectionPageAlreadyStaged,
	ErrProjectionPageStage,
	ErrProjectionSnapshotStale,
	ErrProjectionSnapshotLimit,
	ErrProjectionMutationLimit,
	ErrProjectionFinalizerRequired,
	ErrCalendarSyncLeaseLost,
	ErrExclusiveDispatchConflict,
}

// ProjectionFailureReason describes why a source projection could not be
// staged or published without echoing provider or database error text.
func ProjectionFailureReason(err error) string {
	if err == nil {
		return ""
	}
	for _, known := range projectionFailureReasons {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return fmt.Sprintf("unclassified (%T)", err)
}
