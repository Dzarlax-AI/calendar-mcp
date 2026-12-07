package google

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"calendar-mcp/internal/calendar"
)

// Cache copies mirror the source's visibility and transparency, which are
// usually unset. Google rejects an explicit empty string for these fields with
// 400 badRequest, so every copy update failed. Empty means "default": the
// field must be left out of the full-resource update instead.
func TestGoogleUpdateOmitsEmptyDefaultableFields(t *testing.T) {
	for _, tc := range []struct {
		name  string
		patch calendar.PatchField[string]
		want  any
	}{
		{"empty", calendar.PatchField[string]{Present: true}, nil},
		{"null", calendar.PatchField[string]{Present: true, Null: true}, nil},
		{"value", calendar.PatchField[string]{Present: true, Value: "private"}, "private"},
		{"absent keeps existing", calendar.PatchField[string]{}, "confidential"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent map[string]any
			p, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, `{"id":"event","eventType":"default","etag":"\"v1\"","organizer":{"self":true},"attendees":[],"visibility":"confidential","transparency":"transparent","colorId":"5","start":{"dateTime":"2026-12-10T19:30:00+01:00","timeZone":"America/Denver"},"end":{"dateTime":"2026-12-10T21:00:00+01:00","timeZone":"America/Denver"}}`)
					return
				}
				body, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(body, &sent); err != nil {
					t.Errorf("invalid body: %v", err)
				}
				_, _ = io.WriteString(w, `{"id":"event","etag":"\"v2\"","start":{"date":"2026-11-05"},"end":{"date":"2026-11-06"}}`)
			})
			defer closeServer()
			transparency := tc.patch
			if transparency.Present && !transparency.Null && transparency.Value != "" {
				transparency.Value = "opaque"
			}
			patch := calendar.EventPatchV2{Visibility: tc.patch, Transparency: transparency, ColorID: tc.patch}
			if _, err := p.UpdateEventV2(t.Context(), calendar.UpdateEventRequestV2{Ref: calendar.EventRef{CalendarID: "primary", EventID: "event"}, Scope: calendar.ScopeSeries, Notifications: calendar.NotificationsNone, RequireNoAttendees: true, Patch: patch}); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"visibility", "transparency", "colorId"} {
				value, ok := sent[field]
				if ok && value == "" {
					t.Fatalf("%s sent as an empty string", field)
				}
				if ok && value == nil {
					t.Fatalf("%s sent as null", field)
				}
			}
			if got := sent["visibility"]; got != tc.want {
				t.Fatalf("visibility = %v, want %v", got, tc.want)
			}
		})
	}
}
