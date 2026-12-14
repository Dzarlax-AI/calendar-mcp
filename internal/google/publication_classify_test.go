package google

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"calendar-mcp/internal/calendar"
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

func TestPublicationMissingParentEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, id, status string
		code             int
		want             string
		fail             bool
	}{
		{"cancelled", "parent", "cancelled", 200, "exception", false},
		{"active", "parent", "confirmed", 200, "exception", false},
		{"wrong ID", "other", "cancelled", 200, "", true},
		{"missing", "", "", 404, calendar.OrphanOccurrence, false},
		{"forbidden", "", "", 403, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			p, stop := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if r.Method != "GET" {
					t.Error("unexpected write")
				}
				w.WriteHeader(tc.code)
				if tc.code != 200 {
					fmt.Fprintf(w, `{"error":{"code":%d,"message":"Unavailable"}}`, tc.code)
					return
				}
				fmt.Fprintf(w, `{"id":%q,"status":%q,"summary":"Parent only","start":{"date":"2026-09-01"},"end":{"date":"2026-09-02"}}`, tc.id, tc.status)
			})
			defer stop()
			start := calendar.EventTime{Date: "2026-12-14"}
			rows := make([]calendar.EventV2, 18)
			for i := range rows {
				rows[i] = calendar.EventV2{ID: fmt.Sprint(i), RecurringEventID: "parent", Title: "Child", OriginalStart: &start, Start: start, End: calendar.EventTime{Date: "2026-12-15"}, InstanceKind: "occurrence"}
			}
			complete, err := p.ClassifyPublication(t.Context(), "primary", rows, nil)
			if calls.Load() != 1 || complete == tc.fail || (err != nil) != tc.fail {
				t.Fatalf("calls=%d complete=%t err=%v", calls.Load(), complete, err)
			}
			for _, row := range rows {
				if row.Title != "Child" || row.Status != "" || (!tc.fail && row.InstanceKind != tc.want) {
					t.Fatal("unexpected child projection")
				}
			}
		})
	}
}
