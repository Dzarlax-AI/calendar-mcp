package google

import (
	"calendar-mcp/internal/calendar"
	"io"
	"net/http"
	"testing"
)

func TestPublicationSeriesCursorReset(t *testing.T) {
	n := 0
	p, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		n++
		q := r.URL.Query()
		if q.Get("singleEvents") == "true" || q.Get("showDeleted") != "true" {
			t.Error("unexpected feed")
		}
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			if q.Get("syncToken") != "expired" {
				t.Error("missing token")
			}
			http.Error(w, "expired", 410)
		case 2:
			if q.Get("syncToken") != "" {
				t.Error("token retained")
			}
			io.WriteString(w, `{"accessRole":"owner","nextPageToken":"next","items":[{"id":"master","recurrence":["RRULE:FREQ=DAILY"]},{"id":"ignore"}]}`)
		case 3:
			if q.Get("pageToken") != "next" {
				t.Error("bad page")
			}
			io.WriteString(w, `{"accessRole":"owner","nextSyncToken":"new","items":[{"id":"lost","status":"cancelled"}]}`)
		case 4:
			if q.Get("syncToken") != "new" {
				t.Error("missing refreshed cursor")
			}
			io.WriteString(w, `{"accessRole":"owner","nextSyncToken":"last","items":[{"id":"lost","status":"confirmed"}]}`)
		default:
			t.Error("unexpected read")
		}
	})
	defer closeServer()
	rows, cursor, err := p.PublicationSeries(t.Context(), "primary", "expired", []calendar.EventV2{{ID: "old"}})
	if err != nil || len(rows) != 2 || cursor != "new" {
		t.Fatal(err, len(rows), cursor)
	}
	rows, cursor, err = p.PublicationSeries(t.Context(), "primary", cursor, rows)
	if err != nil || len(rows) != 1 || rows[0].ID != "master" || cursor != "last" || n != 4 {
		t.Fatal(err, len(rows), cursor, n)
	}
}
