package google

import (
	"calendar-mcp/internal/calendar"
	"testing"
)

func TestPublicationClassification(t *testing.T) {
	c := newGoogleSeriesCache()
	start := calendar.EventTime{TimeZone: "UTC", DateTime: "2026-12-14T10:00:00Z"}
	e := calendar.EventV2{Start: start, End: calendar.EventTime{TimeZone: "UTC", DateTime: "2026-12-14T11:00:00Z"}, RecurringEventID: "google:parent", OriginalStart: &start, InstanceKind: "occurrence"}
	c.masters["parent"] = e
	rows := []calendar.EventV2{e, e, e, e}
	rows[1].Start.DateTime = "2026-12-14T10:30:00Z"
	rows[2].RecurringEventID = "missing"
	rows[3].RecurringEventID = "unknown"
	c.unavailable["missing"] = true
	if c.classify(rows) || !c.classify(rows[:3]) || rows[0].InstanceKind != "occurrence" || rows[1].InstanceKind != "exception" || rows[2].InstanceKind != calendar.OrphanOccurrence || rows[3].InstanceKind != "occurrence" {
		t.Fatal("wrong series evidence")
	}
}
