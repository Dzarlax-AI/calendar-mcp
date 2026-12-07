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
	field := func(present, null bool, value string) calendar.PatchField[string] {
		return calendar.PatchField[string]{Present: present, Null: null, Value: value}
	}
	for _, tc := range []struct {
		name                     string
		visibility, transparency calendar.PatchField[string]
		color                    calendar.PatchField[string]
		want                     map[string]any // nil value: field must be absent
	}{
		{"empty", field(true, false, ""), field(true, false, ""), field(true, false, ""), map[string]any{"visibility": nil, "transparency": nil, "colorId": nil}},
		{"null", field(true, true, ""), field(true, true, ""), field(true, true, ""), map[string]any{"visibility": nil, "transparency": nil, "colorId": nil}},
		{"value", field(true, false, "private"), field(true, false, "opaque"), field(true, false, "6"), map[string]any{"visibility": "private", "transparency": "opaque", "colorId": "6"}},
		{"absent keeps existing", field(false, false, ""), field(false, false, ""), field(false, false, ""), map[string]any{"visibility": "confidential", "transparency": "transparent", "colorId": "5"}},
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
			patch := calendar.EventPatchV2{Visibility: tc.visibility, Transparency: tc.transparency, ColorID: tc.color}
			if _, err := p.UpdateEventV2(t.Context(), calendar.UpdateEventRequestV2{Ref: calendar.EventRef{CalendarID: "primary", EventID: "event"}, Scope: calendar.ScopeSeries, Notifications: calendar.NotificationsNone, RequireNoAttendees: true, Patch: patch}); err != nil {
				t.Fatal(err)
			}
			for name, want := range tc.want {
				got, ok := sent[name]
				if want == nil {
					if ok {
						t.Fatalf("%s sent as %#v, want it left out", name, got)
					}
					continue
				}
				if got != want {
					t.Fatalf("%s = %#v, want %#v", name, got, want)
				}
			}
		})
	}
}
