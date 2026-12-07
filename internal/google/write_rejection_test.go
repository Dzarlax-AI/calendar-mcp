package google

import (
	"fmt"
	"io"
	"net/http"
	"testing"

	"calendar-mcp/internal/calendar"
)

// A safe-sync update that Google refuses changed nothing, so the sync engine
// may restore its mapping and release the dispatch reservation. A timeout or
// server error leaves the outcome unknown.
func TestSafeSyncGoogleRefusedMutationIsDefinitiveNoDispatch(t *testing.T) {
	for _, tc := range []struct {
		status     int
		noDispatch bool
	}{
		{http.StatusBadRequest, true},
		{http.StatusForbidden, true},
		{http.StatusNotFound, true},
		{http.StatusConflict, true},
		{http.StatusPreconditionFailed, true},
		{http.StatusTooManyRequests, true},
		{http.StatusRequestTimeout, false},
		{http.StatusInternalServerError, false},
	} {
		for _, op := range []string{"update", "delete"} {
			t.Run(fmt.Sprintf("%s/%d", op, tc.status), func(t *testing.T) {
				writes := 0
				p, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.Method == http.MethodGet {
						_, _ = io.WriteString(w, `{"id":"event","eventType":"default","etag":"\"v1\"","organizer":{"self":true},"attendees":[],"start":{"date":"2026-11-05"},"end":{"date":"2026-11-06"}}`)
						return
					}
					writes++
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"refused"}}`, tc.status)
				})
				defer closeServer()
				ref := calendar.EventRef{CalendarID: "primary", EventID: "event"}
				var err error
				if op == "update" {
					_, err = p.UpdateEventV2(t.Context(), calendar.UpdateEventRequestV2{Ref: ref, Scope: calendar.ScopeSeries, Notifications: calendar.NotificationsNone, RequireNoAttendees: true})
				} else {
					_, err = p.DeleteEventV2(t.Context(), calendar.DeleteEventRequestV2{Ref: ref, Scope: calendar.ScopeSeries, Notifications: calendar.NotificationsNone, RequireNoAttendees: true})
				}
				if err == nil || writes < 1 {
					t.Fatalf("err=%v writes=%d", err, writes)
				}
				if got := calendar.IsDefinitiveNoDispatch(err); got != tc.noDispatch {
					t.Fatalf("definitive no-dispatch = %v, want %v (%v)", got, tc.noDispatch, err)
				}
			})
		}
	}
}
