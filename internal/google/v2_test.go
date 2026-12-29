package google

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gcal "google.golang.org/api/calendar/v3"

	"calendar-mcp/internal/calendar"
)

func TestListBothViewsMissingMaster(t *testing.T) {
	for _, status := range []int{404, 403, 429, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			loads := 0
			provider, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/events/missing") {
					loads++
					w.WriteHeader(status)
					_, _ = io.WriteString(w, `{"error":{"code":`+fmt.Sprint(status)+`,"message":"Unavailable"}}`)
					return
				}
				_, _ = io.WriteString(w, `{"items":[{"id":"instance","summary":"Meeting","recurringEventId":"missing","originalStartTime":{"dateTime":"2026-10-01T08:00:00Z"},"start":{"dateTime":"2026-10-01T08:00:00Z"},"end":{"dateTime":"2026-10-01T11:00:00Z"}}]}`)
			})
			defer closeServer()
			page, err := provider.ListEventsV2(t.Context(), calendar.ListEventsRequestV2{CalendarID: "primary", Start: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC), View: calendar.RecurrenceBoth})
			if status != 404 {
				if err == nil {
					t.Fatal("provider error was suppressed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if loads != 1 {
				t.Fatalf("master loads = %d, want 1", loads)
			}
			for _, event := range page.Items {
				if event.InstanceKind != "orphanOccurrence" || event.RecurringEventID != "missing" || event.OriginalStart == nil || event.Title != "Meeting" {
					t.Fatalf("lost orphan data: %#v", event)
				}
			}
			if len(page.Items) == 0 || !page.Complete {
				t.Fatalf("page = %#v", page)
			}
		})
	}
}

func TestListBothViewsLoadsMasterOutsideSeriesResults(t *testing.T) {
	for _, status := range []string{"confirmed", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			provider, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/events/master") {
					_, _ = io.WriteString(w, `{"id":"master","status":"`+status+`","summary":"Series","recurrence":["RRULE:FREQ=DAILY"],"start":{"date":"2026-09-01"},"end":{"date":"2026-09-02"}}`)
					return
				}
				if r.URL.Query().Get("singleEvents") == "true" {
					_, _ = io.WriteString(w, `{"items":[{"id":"instance","summary":"Changed","recurringEventId":"master","originalStartTime":{"date":"2026-10-01"},"start":{"date":"2026-10-01"},"end":{"date":"2026-10-02"}}]}`)
					return
				}
				_, _ = io.WriteString(w, `{"items":[]}`)
			})
			defer closeServer()
			page, err := provider.ListEventsV2(t.Context(), calendar.ListEventsRequestV2{CalendarID: "primary", Start: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC), View: calendar.RecurrenceBoth})
			if err != nil || len(page.Items) != 1 || page.Items[0].InstanceKind != "exception" || page.Items[0].RecurringEventID != "master" {
				t.Fatalf("page = %#v, err = %v", page, err)
			}
		})
	}
}

func TestListBothViewsMissingMasterAcrossPagesKeepsAllDayInstance(t *testing.T) {
	provider, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/events/missing") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":404,"message":"Not Found"}}`)
			return
		}
		if r.URL.Query().Get("singleEvents") == "true" {
			_, _ = io.WriteString(w, `{"items":[]}`)
			return
		}
		if r.URL.Query().Get("pageToken") == "second" {
			_, _ = io.WriteString(w, `{"items":[{"id":"day2","summary":"Day two","recurringEventId":"missing","originalStartTime":{"date":"2026-10-02"},"start":{"date":"2026-10-02"},"end":{"date":"2026-10-03"}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"items":[{"id":"day1","summary":"Day one","recurringEventId":"missing","originalStartTime":{"date":"2026-10-01"},"start":{"date":"2026-10-01"},"end":{"date":"2026-10-02"}}],"nextPageToken":"second"}`)
	})
	defer closeServer()
	request := calendar.ListEventsRequestV2{CalendarID: "primary", Start: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC), View: calendar.RecurrenceBoth}
	first, err := provider.ListEventsV2(t.Context(), request)
	if err != nil || first.NextPageToken == "" || len(first.Items) != 1 {
		t.Fatalf("first page = %#v, %v", first, err)
	}
	request.PageToken = first.NextPageToken
	second, err := provider.ListEventsV2(t.Context(), request)
	if err != nil || second.NextPageToken != "" || len(second.Items) != 1 {
		t.Fatalf("second page = %#v, %v", second, err)
	}
	for _, page := range []calendar.Page[calendar.EventV2]{first, second} {
		event := page.Items[0]
		if !page.Complete || event.InstanceKind != calendar.OrphanOccurrence || event.OriginalStart == nil || event.OriginalStart.Date != event.Start.Date || !event.Start.IsAllDay() {
			t.Fatalf("all-day instance = %#v", event)
		}
	}
}

func TestCreateEventV2MapsRecurringEventAndSafetyOptions(t *testing.T) {
	provider, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if got := r.URL.Query().Get("sendUpdates"); got != "externalOnly" {
			t.Errorf("sendUpdates = %q, want externalOnly", got)
		}
		if got := r.URL.Query().Get("supportsAttachments"); got != "true" {
			t.Errorf("supportsAttachments = %q, want true", got)
		}
		if got := r.URL.Query().Get("conferenceDataVersion"); got != "1" {
			t.Errorf("conferenceDataVersion = %q, want 1", got)
		}
		body, _ := io.ReadAll(r.Body)
		for _, want := range []string{`"recurrence":["RRULE:FREQ=WEEKLY;BYDAY=MO,WE"]`, `"timeZone":"Europe/Belgrade"`, `"fileUrl":"https://example.test/file"`, `"requestId":"unique-request"`} {
			if !bytes.Contains(body, []byte(want)) {
				t.Errorf("request body %s does not contain %s", body, want)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"series","etag":"etag-1","summary":"Standup","recurrence":["RRULE:FREQ=WEEKLY;BYDAY=MO,WE"],"start":{"dateTime":"2026-08-10T09:00:00+02:00","timeZone":"Europe/Belgrade"},"end":{"dateTime":"2026-08-10T09:30:00+02:00","timeZone":"Europe/Belgrade"}}`)
	})
	defer closeServer()

	result, err := provider.CreateEventV2(context.Background(), calendar.CreateEventRequestV2{
		CalendarID:    "primary",
		Notifications: calendar.NotificationsExternalOnly,
		Event: calendar.EventCreateV2{
			Title:       "Standup",
			Start:       timedEventTime("2026-08-10T09:00:00+02:00"),
			End:         timedEventTime("2026-08-10T09:30:00+02:00"),
			Recurrence:  []string{"RRULE:FREQ=WEEKLY;BYDAY=MO,WE"},
			Attachments: []calendar.Attachment{{FileURL: "https://example.test/file"}},
			Conference:  &calendar.ConferenceData{RequestID: "unique-request"},
		},
	})
	if err != nil {
		t.Fatalf("CreateEventV2() error = %v", err)
	}
	if result.ID != "series" || result.ETag != "etag-1" || len(result.Recurrence) != 1 {
		t.Fatalf("CreateEventV2() = %#v", result)
	}
}

func TestCreateEventV2SerializesFalseUseDefaultWithReminderOverrides(t *testing.T) {
	provider, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		for _, want := range []string{`"useDefault":false`, `"overrides":[{"method":"popup","minutes":30}]`} {
			if !bytes.Contains(body, []byte(want)) {
				t.Errorf("request body %s does not contain %s", body, want)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"event","start":{"date":"2026-08-26"},"end":{"date":"2026-08-28"}}`)
	})
	defer closeServer()

	_, err := provider.CreateEventV2(context.Background(), calendar.CreateEventRequestV2{
		CalendarID: "primary",
		Event: calendar.EventCreateV2{
			Title: "Trip",
			Start: calendar.EventTime{Date: "2026-08-26"},
			End:   calendar.EventTime{Date: "2026-08-28"},
			Reminders: &calendar.ReminderSettings{
				UseDefault: false,
				Overrides:  []calendar.Reminder{{Method: "popup", Minutes: 30}},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateEventV2() error = %v", err)
	}
}

func TestFindEventBySyncMarkerV2UsesSourceProperty(t *testing.T) {
	provider, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		properties := r.URL.Query()["privateExtendedProperty"]
		if len(properties) != 1 || properties[0] != "calendar_source_event=source" {
			t.Errorf("privateExtendedProperty = %v", properties)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[{"id":"recovered","summary":"Recovered","extendedProperties":{"private":{"calendar_sync_rule":"rule","calendar_source_event":"source"}},"start":{"dateTime":"2026-08-10T09:00:00Z"},"end":{"dateTime":"2026-08-10T10:00:00Z"}}]}`)
	})
	defer closeServer()

	event, err := provider.FindEventBySyncMarkerV2(context.Background(), "primary", "rule", "source")
	if err != nil {
		t.Fatal(err)
	}
	if event == nil || event.ID != "recovered" {
		t.Fatalf("event = %#v", event)
	}
}

func TestFindEventBySyncMarkerV2FollowsEmptyPage(t *testing.T) {
	provider, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("pageToken") == "next" {
			_, _ = io.WriteString(w, `{"items":[{"id":"recovered","extendedProperties":{"private":{"calendar_sync_rule":"rule","calendar_source_event":"source"}},"start":{"dateTime":"2026-08-10T09:00:00Z"},"end":{"dateTime":"2026-08-10T10:00:00Z"}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"items":[],"nextPageToken":"next"}`)
	})
	defer closeServer()
	event, err := provider.FindEventBySyncMarkerV2(context.Background(), "primary", "rule", "source")
	if err != nil {
		t.Fatal(err)
	}
	if event == nil || event.ID != "recovered" {
		t.Fatalf("event = %#v", event)
	}
}

func TestUpdateEventV2UsesETagAndExplicitlyClearsFields(t *testing.T) {
	requestCount := 0
	provider, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"id":"event","etag":"old","summary":"Existing","description":"Remove","attendees":[{"email":"person@example.com"}],"recurrence":["RRULE:FREQ=DAILY"],"start":{"dateTime":"2026-08-10T09:00:00+02:00","timeZone":"Europe/Belgrade"},"end":{"dateTime":"2026-08-10T10:00:00+02:00","timeZone":"Europe/Belgrade"}}`)
			return
		}
		if got := r.Header.Get("If-Match"); got != `"expected"` {
			t.Errorf("If-Match = %q, want quoted expected ETag", got)
		}
		if got := r.URL.Query().Get("sendUpdates"); got != "none" {
			t.Errorf("sendUpdates = %q, want none", got)
		}
		body, _ := io.ReadAll(r.Body)
		for _, want := range []string{`"description":null`, `"attendees":[]`, `"recurrence":[]`} {
			if !bytes.Contains(body, []byte(want)) {
				t.Errorf("request body %s does not contain %s", body, want)
			}
		}
		_, _ = io.WriteString(w, `{"id":"event","etag":"new","summary":"Existing","start":{"dateTime":"2026-08-10T09:00:00+02:00","timeZone":"Europe/Belgrade"},"end":{"dateTime":"2026-08-10T10:00:00+02:00","timeZone":"Europe/Belgrade"}}`)
	})
	defer closeServer()

	result, err := provider.UpdateEventV2(context.Background(), calendar.UpdateEventRequestV2{
		Ref:           calendar.EventRef{CalendarID: "primary", EventID: "event"},
		Scope:         calendar.ScopeSeries,
		ExpectedETag:  `"expected"`,
		Notifications: calendar.NotificationsNone,
		Patch: calendar.EventPatchV2{
			Description: calendar.PatchField[string]{Present: true, Null: true},
			Attendees:   calendar.PatchField[[]calendar.AttendeeV2]{Present: true, Value: []calendar.AttendeeV2{}},
			Recurrence:  calendar.PatchField[[]string]{Present: true, Value: []string{}},
		},
	})
	if err != nil {
		t.Fatalf("UpdateEventV2() error = %v", err)
	}
	if requestCount != 2 || result.Status != "completed" || result.Event == nil || result.Event.ETag != "new" {
		t.Fatalf("UpdateEventV2() = %#v, requests = %d", result, requestCount)
	}
}

func TestUpdateEventV2UsesFetchedETagWhenExpectedETagIsOmitted(t *testing.T) {
	provider, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"id":"event","etag":"fetched-etag","start":{"dateTime":"2026-08-10T09:00:00+02:00","timeZone":"Europe/Belgrade"},"end":{"dateTime":"2026-08-10T10:00:00+02:00","timeZone":"Europe/Belgrade"}}`)
			return
		}
		if got := r.Header.Get("If-Match"); got != "fetched-etag" {
			t.Errorf("If-Match = %q, want fetched-etag", got)
		}
		_, _ = io.WriteString(w, `{"id":"event","etag":"updated","start":{"dateTime":"2026-08-10T09:00:00+02:00","timeZone":"Europe/Belgrade"},"end":{"dateTime":"2026-08-10T10:00:00+02:00","timeZone":"Europe/Belgrade"}}`)
	})
	defer closeServer()
	_, err := provider.UpdateEventV2(context.Background(), calendar.UpdateEventRequestV2{
		Ref: calendar.EventRef{CalendarID: "primary", EventID: "event"}, Scope: calendar.ScopeSeries,
		Patch: calendar.EventPatchV2{Title: calendar.PatchField[string]{Present: true, Value: "Changed"}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestUpdateEventV2PreservesFalseUseDefaultWithReminderOverrides(t *testing.T) {
	provider, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"id":"event","etag":"etag","summary":"Old","start":{"date":"2026-08-26"},"end":{"date":"2026-08-28"},"reminders":{"useDefault":false,"overrides":[{"method":"popup","minutes":30}]}}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		for _, want := range []string{`"summary":"Changed"`, `"useDefault":false`, `"overrides":[{"method":"popup","minutes":30}]`} {
			if !bytes.Contains(body, []byte(want)) {
				t.Errorf("request body %s does not contain %s", body, want)
			}
		}
		_, _ = io.WriteString(w, `{"id":"event","etag":"updated","summary":"Changed","start":{"date":"2026-08-26"},"end":{"date":"2026-08-28"},"reminders":{"useDefault":false,"overrides":[{"method":"popup","minutes":30}]}}`)
	})
	defer closeServer()

	_, err := provider.UpdateEventV2(context.Background(), calendar.UpdateEventRequestV2{
		Ref:   calendar.EventRef{CalendarID: "primary", EventID: "event"},
		Scope: calendar.ScopeSeries,
		Patch: calendar.EventPatchV2{Title: calendar.PatchField[string]{Present: true, Value: "Changed"}},
	})
	if err != nil {
		t.Fatalf("UpdateEventV2() error = %v", err)
	}
}

func TestFromGmailPatchRejectsImmutableFields(t *testing.T) {
	event := &gcal.Event{EventType: "fromGmail"}
	err := validateGooglePatchForEventType(event, calendar.EventPatchV2{Title: calendar.PatchField[string]{Present: true, Value: "Changed"}})
	if err == nil {
		t.Fatal("fromGmail title update was accepted")
	}
}

func TestDeleteEventV2UsesNotificationPolicyAndETag(t *testing.T) {
	provider, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"event","etag":"newer"}`)
			return
		}
		if r.Method != http.MethodDelete {
			t.Errorf("method = %s, want DELETE", r.Method)
		}
		if got := r.URL.Query().Get("sendUpdates"); got != "all" {
			t.Errorf("sendUpdates = %q, want all", got)
		}
		if got := r.Header.Get("If-Match"); got != "etag" {
			t.Errorf("If-Match = %q, want etag", got)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	defer closeServer()

	result, err := provider.DeleteEventV2(context.Background(), calendar.DeleteEventRequestV2{
		Ref: calendar.EventRef{CalendarID: "primary", EventID: "event"}, Scope: calendar.ScopeSingle,
		ExpectedETag: "etag", Notifications: calendar.NotificationsAll,
	})
	if err != nil {
		t.Fatalf("DeleteEventV2() error = %v", err)
	}
	if result.Status != "completed" {
		t.Fatalf("status = %q, want completed", result.Status)
	}
}

func TestCreateEventV2RejectsInvalidSpecialEventsBeforeNetwork(t *testing.T) {
	tests := []struct {
		name  string
		event calendar.EventCreateV2
		want  string
	}{
		{
			name: "from Gmail",
			event: calendar.EventCreateV2{Start: timedEventTime("2026-08-10T09:00:00+02:00"), End: timedEventTime("2026-08-10T10:00:00+02:00"),
				Google: &calendar.GoogleEventExtension{EventType: "fromGmail"}},
			want: "cannot be created",
		},
		{
			name: "birthday without yearly recurrence",
			event: calendar.EventCreateV2{Start: calendar.EventTime{Date: "2026-08-10"}, End: calendar.EventTime{Date: "2026-08-11"},
				Google: &calendar.GoogleEventExtension{EventType: "birthday", Birthday: map[string]any{"type": "birthday"}}},
			want: "annual RRULE",
		},
		{
			name: "working location across multiple days",
			event: calendar.EventCreateV2{Start: calendar.EventTime{Date: "2026-08-10"}, End: calendar.EventTime{Date: "2026-08-12"},
				Google: &calendar.GoogleEventExtension{EventType: "workingLocation", WorkingLocation: map[string]any{"type": "homeOffice"}}},
			want: "exactly one day",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, closeServer := testProvider(t, func(http.ResponseWriter, *http.Request) {
				t.Fatal("network request made for invalid event")
			})
			defer closeServer()
			_, err := provider.CreateEventV2(context.Background(), calendar.CreateEventRequestV2{CalendarID: "primary", Event: tt.event})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("CreateEventV2() error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestFromGoogleEventV2PreservesRecurrenceAndTimezone(t *testing.T) {
	data := []byte(`{"id":"instance","description":"<p>Agenda</p>","recurringEventId":"series","originalStartTime":{"dateTime":"2026-08-10T09:00:00+02:00","timeZone":"Europe/Belgrade"},"recurrence":["RRULE:FREQ=WEEKLY"],"start":{"dateTime":"2026-08-10T09:00:00+02:00","timeZone":"Europe/Belgrade"},"end":{"dateTime":"2026-08-10T10:00:00+02:00","timeZone":"Europe/Belgrade"}}`)
	var event struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatal(err)
	}
	provider, closeServer := testProvider(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
	defer closeServer()
	result, err := provider.GetEventV2(context.Background(), calendar.EventRef{CalendarID: "primary", EventID: event.ID})
	if err != nil {
		t.Fatal(err)
	}
	if result.RecurringEventID != "series" || result.DescriptionFormat != "html" || result.OriginalStart == nil || result.Start.TimeZone != "Europe/Belgrade" || result.Start.DateTime != "2026-08-10T09:00:00+02:00" {
		t.Fatalf("mapped event = %#v", result)
	}
}

func timedEventTime(value string) calendar.EventTime {
	return calendar.EventTime{DateTime: value, TimeZone: "Europe/Belgrade"}
}

func TestGoogleInstanceDiffersClassifiesOnlyOverrides(t *testing.T) {
	start := calendar.EventTime{DateTime: "2026-08-21T09:00:00Z", TimeZone: "UTC"}
	end := calendar.EventTime{DateTime: "2026-08-21T10:00:00Z", TimeZone: "UTC"}
	master := calendar.EventV2{Title: "Daily", Description: "Status", Start: start, End: end}
	original := start
	ordinary := calendar.EventV2{Title: "Daily", Description: "Status", Start: start, End: end, OriginalStart: &original}
	if googleInstanceDiffers(master, ordinary) {
		t.Fatal("ordinary instance classified as exception")
	}
	moved := ordinary
	moved.Start = calendar.EventTime{DateTime: "2026-08-21T11:00:00Z", TimeZone: "UTC"}
	moved.End = calendar.EventTime{DateTime: "2026-08-21T12:00:00Z", TimeZone: "UTC"}
	if !googleInstanceDiffers(master, moved) {
		t.Fatal("moved instance was not classified as exception")
	}
	renamed := ordinary
	renamed.Title = "One-off title"
	if !googleInstanceDiffers(master, renamed) {
		t.Fatal("renamed instance was not classified as exception")
	}
}

func TestGatewayEventListingReusesMasterAcrossPagesAndUsesListTimeZone(t *testing.T) {
	var masterReads, metadataReads atomic.Int32
	provider, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/events/master"):
			masterReads.Add(1)
			_, _ = io.WriteString(w, `{"id":"master","summary":"Series","recurrence":["RRULE:FREQ=DAILY"],"start":{"dateTime":"2026-09-01T08:00:00Z"},"end":{"dateTime":"2026-09-01T09:00:00Z"}}`)
		case !strings.HasSuffix(r.URL.Path, "/events"):
			metadataReads.Add(1)
			w.WriteHeader(http.StatusForbidden)
		case r.URL.Query().Get("singleEvents") != "true":
			_, _ = io.WriteString(w, `{"items":[]}`)
		default:
			date, end, cursor := "2026-10-01T08:00:00Z", "2026-10-01T09:00:00Z", "second"
			if r.URL.Query().Get("pageToken") == "second" {
				date, end, cursor = "2026-10-02T08:00:00Z", "2026-10-02T09:00:00Z", ""
			}
			_, _ = fmt.Fprintf(w, `{"timeZone":"Europe/Belgrade","items":[{"id":%q,"summary":"Series","recurringEventId":"master","originalStartTime":{"dateTime":%q},"start":{"dateTime":%q},"end":{"dateTime":%q}}],"nextPageToken":%q}`, date, date, date, end, cursor)
		}
	})
	defer closeServer()
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	for snapshot := int32(1); snapshot <= 2; snapshot++ {
		list := provider.NewGatewayEventListing()
		request := calendar.ListEventsRequestV2{CalendarID: "primary", Start: start,
			End: start.AddDate(0, 0, 2), View: calendar.RecurrenceBoth, AvailabilityStrict: true}
		for pageNumber := 1; pageNumber <= 2; pageNumber++ {
			page, err := list(t.Context(), request)
			if err != nil || !page.Complete || len(page.Items) != 1 || (page.NextPageToken == "") != (pageNumber == 2) {
				t.Fatalf("snapshot %d page %d: %+v err=%v", snapshot, pageNumber, page, err)
			}
			if event := page.Items[0]; event.InstanceKind != "occurrence" || event.Start.TimeZone != "Europe/Belgrade" {
				t.Fatalf("unexpected occurrence: %+v", event)
			}
			request.PageToken = page.NextPageToken
		}
		if masterReads.Load() != snapshot || metadataReads.Load() != 0 {
			t.Fatalf("after snapshot %d: master GETs=%d metadata GETs=%d", snapshot, masterReads.Load(), metadataReads.Load())
		}
	}
}

func TestGatewayGooglePublicationUsesFullPageSizeWithoutChangingLiveListing(t *testing.T) {
	var mu sync.Mutex
	var sizes []string
	provider, closeServer := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sizes = append(sizes, r.URL.Query().Get("maxResults"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("singleEvents") == "false" && r.URL.Query().Get("pageToken") == "" {
			_, _ = io.WriteString(w, `{"items":[],"nextPageToken":"series-continuation"}`)
			return
		}
		_, _ = io.WriteString(w, `{"items":[]}`)
	})
	defer closeServer()
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	request := calendar.ListEventsRequestV2{CalendarID: "primary", Start: start,
		End: start.AddDate(0, 0, 1), View: calendar.RecurrenceBoth, MaxResults: 250, AvailabilityStrict: true}
	list := provider.NewGatewayEventListing()
	first, err := list(t.Context(), request)
	if err != nil || !first.Complete || first.NextPageToken == "" {
		t.Fatalf("empty first page must continue: %+v err=%v", first, err)
	}
	request.PageToken = first.NextPageToken
	last, err := list(t.Context(), request)
	if err != nil || !last.Complete || last.NextPageToken != "" {
		t.Fatalf("expected end of both streams: %+v err=%v", last, err)
	}
	request.PageToken = ""
	request.AvailabilityStrict = false
	if _, err := provider.ListEventsV2(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(sizes, ","); got != "250,250,250,125,125" {
		t.Fatalf("provider request sizes = %s", got)
	}
}
