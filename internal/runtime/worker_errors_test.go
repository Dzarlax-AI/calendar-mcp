package runtime

import (
	"fmt"
	"strings"
	"testing"

	"google.golang.org/api/googleapi"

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

func TestWorkerErrorSummaryNamesStageAndProviderStatus(t *testing.T) {
	err := &syncengine.Failure{Stage: "reconciliation", Cause: fmt.Errorf("update %q: %w", "Private title", &googleapi.Error{Code: 400, Message: "Invalid value for person@example.invalid"})}
	got := workerErrorSummary(err)
	for _, want := range []string{"stage=reconciliation", "http_status=400"} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary %q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "Private title") || strings.Contains(got, "example.invalid") || strings.Contains(got, "Invalid value") {
		t.Fatalf("summary leaked error text: %q", got)
	}
}
