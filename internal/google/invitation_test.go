package google

import (
	"calendar-mcp/internal/calendar"
	"context"
	"encoding/json"
	gcal "google.golang.org/api/calendar/v3"
	"google.golang.org/api/option"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestInvitationPatch(t *testing.T) {
	ctx := context.Background()
	patches := 0
	client := &http.Client{Transport: dispatchRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"i","etag":"v1","status":"confirmed","organizer":{"email":"host@example.org"},"attendees":[{"email":"other@example.org"},{"self":true,"email":"me@example.org","comment":"keep","responseStatus":"needsAction"}]}`
		if r.Method == "PATCH" {
			patches++
			var patch gcal.Event
			if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
				t.Fatal(err)
			}
			if !patch.AttendeesOmitted || len(patch.Attendees) != 1 || patch.Attendees[0].Email != "me@example.org" || patch.Attendees[0].Comment != "keep" || patch.Attendees[0].ResponseStatus != "tentative" || r.Header.Get("If-Match") != "v1" || r.URL.Query().Get("sendUpdates") != "none" {
				t.Fatal("unsafe invitation patch")
			}
			body = strings.Replace(body, "needsAction", "tentative", 1)
		} else if r.Method != "GET" {
			t.Fatal(r.Method)
		}
		return &http.Response{Header: http.Header{"Content-Type": {"application/json"}}, StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	svc, err := gcal.NewService(ctx, option.WithHTTPClient(client))
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{svc: svc}
	in := calendar.RespondToEventRequestV2{Ref: calendar.EventRef{CalendarID: "cal", EventID: "i"}, ExpectedETag: "old", Response: "tentative", Notifications: calendar.NotificationsNone, InvitationScope: "instance"}
	if _, err := p.RespondToEventV2(ctx, in); err == nil {
		t.Fatal("stale version")
	}
	in.ExpectedETag = "v1"
	if _, err := p.RespondToEventV2(ctx, in); err != nil {
		t.Fatal(err)
	}
	if patches != 1 {
		t.Fatal(patches)
	}
}
