package calendarprojection

import (
	"testing"

	"calendar-mcp/internal/calendar"
)

// Copies already in people's calendars carry this value.
func TestCopyMarkerIsStable(t *testing.T) {
	identity, err := Identity("google:a:work", calendar.EventV2{ID: "event", CalendarID: "google:a:work"})
	if err != nil {
		t.Fatal(err)
	}
	if got := CopyMarker(identity); got != "3512042918fe32545946efdb491ac89830187d9633b42d4ba1ddf4fc2004bb44" {
		t.Fatal(got)
	}
}
