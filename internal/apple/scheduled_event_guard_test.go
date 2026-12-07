package apple

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"calendar-mcp/internal/calendar"
)

func scheduledEventObject(uid string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nSUMMARY:Meeting\r\nDTSTART:20260820T090000Z\r\nDTEND:20260820T100000Z\r\n" +
		"ORGANIZER:mailto:organizer@example.invalid\r\nATTENDEE;RSVP=TRUE:mailto:guest@example.invalid\r\n" +
		"RRULE:FREQ=DAILY;COUNT=3\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

// iCloud emails attendees about any change to an event that carries
// scheduling data, so Apple V2 must refuse before sending a mutation.
func TestAppleV2RefusesMutationsOfScheduledEvents(t *testing.T) {
	const calendarID = "/calendar/"
	ref := calendar.EventRef{CalendarID: calendarID, EventID: "/calendar/event.ics"}
	instance := ref
	instance.EventID = appleInstanceID("/calendar/event.ics", calendar.EventTime{DateTime: "2026-08-21T09:00:00Z", TimeZone: "UTC"})
	for _, tc := range []struct {
		name string
		call func(*Provider) error
	}{
		{"update series", func(p *Provider) error {
			_, err := p.UpdateEventV2(t.Context(), calendar.UpdateEventRequestV2{Ref: ref, Scope: calendar.ScopeSeries, Patch: calendar.EventPatchV2{Title: calendar.PatchField[string]{Present: true, Value: "Renamed"}}})
			return err
		}},
		{"delete series", func(p *Provider) error {
			_, err := p.DeleteEventV2(t.Context(), calendar.DeleteEventRequestV2{Ref: ref, Scope: calendar.ScopeSeries})
			return err
		}},
		{"delete instance", func(p *Provider) error {
			_, err := p.DeleteEventV2(t.Context(), calendar.DeleteEventRequestV2{Ref: instance, Scope: calendar.ScopeSingle})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mutations []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					w.Header().Set("Content-Type", "text/calendar")
					w.Header().Set("ETag", `"e1"`)
					_, _ = w.Write([]byte(scheduledEventObject("event")))
				case "REPORT":
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(http.StatusMultiStatus)
					data := strings.NewReplacer("\r\n", "&#13;\n").Replace(scheduledEventObject("event"))
					_, _ = w.Write([]byte(queryResponse("/calendar/event.ics", `"e1"`, data)))
				default:
					mutations = append(mutations, r.Method)
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer server.Close()
			err := tc.call(eventSyncProvider(t, server))
			var apiErr *calendar.APIError
			if !errors.As(err, &apiErr) || apiErr.Code != calendar.ErrorUnsupportedCapability {
				t.Fatalf("err = %v, want unsupported capability", err)
			}
			if len(mutations) != 0 {
				t.Fatalf("mutations sent: %v", mutations)
			}
		})
	}
}

func TestAppleV2SeriesDeleteReadsEscapedPath(t *testing.T) {
	var gotGet, gotDelete string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			gotGet = r.URL.EscapedPath()
			w.Header().Set("Content-Type", "text/calendar")
			_, _ = w.Write([]byte(eventObject("team")))
		case http.MethodDelete:
			gotDelete = r.URL.EscapedPath()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()
	ref := calendar.EventRef{CalendarID: "/calendar/", EventID: "/calendar/team#1.ics"}
	if _, err := eventSyncProvider(t, server).DeleteEventV2(t.Context(), calendar.DeleteEventRequestV2{Ref: ref, Scope: calendar.ScopeSeries}); err != nil {
		t.Fatal(err)
	}
	if gotGet != "/calendar/team%231.ics" || gotGet != gotDelete {
		t.Fatalf("GET %q, DELETE %q", gotGet, gotDelete)
	}
}
