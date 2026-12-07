package runtime

import (
	"fmt"
	"strings"
	"testing"

	"calendar-mcp/internal/syncengine"
)

func TestWorkerErrorSummaryNamesReasonWithoutLeakingText(t *testing.T) {
	err := &syncengine.Failure{Stage: "reconciliation", Cause: fmt.Errorf("event %q for person@example.invalid: %w", "Private title", syncengine.ErrCacheTargetUnverified)}
	got := workerErrorSummary(err)
	if !strings.Contains(got, "code=sync_reconciliation") || !strings.Contains(got, syncengine.ErrCacheTargetUnverified.Error()) {
		t.Fatalf("summary = %q", got)
	}
	if strings.Contains(got, "Private title") || strings.Contains(got, "example.invalid") {
		t.Fatalf("summary leaked error text: %q", got)
	}
}
