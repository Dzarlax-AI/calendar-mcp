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

func TestWorkerErrorSummaryNamesGoogleReasonOnly(t *testing.T) {
	body := `{"error":{"code":400,"message":"Invalid value for person@example.invalid","status":"INVALID_ARGUMENT","errors":[{"domain":"global","reason":"invalid","message":"Private title is invalid","location":"conferenceData.entryPoints","locationType":"parameter"},{"reason":"leak person@example.invalid","location":"Private title"}]}}`
	err := &syncengine.Failure{Stage: "target_pre_dispatch", Cause: &googleapi.Error{Code: 400, Message: "Invalid value for person@example.invalid", Body: body}}
	got := workerErrorSummary(err)
	for _, want := range []string{"http_status=400", "reason=invalid,location=conferenceData.entryPoints,location_type=parameter", "status=INVALID_ARGUMENT"} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary %q lacks %q", got, want)
		}
	}
	for _, leak := range []string{"example.invalid", "Private", "leak"} {
		if strings.Contains(got, leak) {
			t.Fatalf("summary leaked %q: %q", leak, got)
		}
	}
}
