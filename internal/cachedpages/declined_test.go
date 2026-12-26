package cachedpages

import (
	"bytes"
	"encoding/base64"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/calendarprojection"
	"calendar-mcp/internal/credentials"
	"calendar-mcp/internal/storage"
)

func TestGatewayListsHideDeclinedInvitationsAndTheirCopies(t *testing.T) {
	ctx := verifiedContext(t, "key", "")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	db, err := storage.Open(ctx, "sqlite://"+filepath.Join(t.TempDir(), "declined.db"))
	must(err)
	t.Cleanup(func() { _ = db.Close() })
	must(db.Migrate(ctx))
	must(db.ConfigurePublications("shared", true))
	cipher, err := credentials.NewCipher(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	must(err)
	db.SetArtifactCipher(cipher)

	const account = "acc"
	work, copies := calendar.AccountCalendarID("google", account, "work"), calendar.AccountCalendarID("google", account, "copies")
	must(db.CreateConnection(ctx, storage.Connection{ID: account, Provider: "google", Status: "connected", EncryptedCredentials: []byte("synthetic"), CredentialVersion: 1, ScopesJSON: "[]", CreatedAt: now, UpdatedAt: now}))
	snapshot, err := db.BeginAuthorization(ctx, account, nil, now)
	must(err)
	var staged []storage.DiscoveredDetailCalendar
	for id, raw := range map[string]string{work: "work", copies: "copies"} {
		staged = append(staged, storage.DiscoveredDetailCalendar{AccessRole: "owner", Calendar: storage.Calendar{ID: id, ConnectionID: account, ProviderCalendarID: raw, Name: "Synthetic", GooglePrimary: id == work}})
	}
	must(db.CompleteGoogleAuthorization(ctx, snapshot, staged, now))
	stored, err := db.ListCalendars(ctx, account)
	must(err)
	lease, err := db.ClaimGatewayAuthorityCheck(ctx, account, now, time.Minute)
	must(err)
	var proofs []storage.GatewayCalendarProof
	for _, c := range stored {
		proofs = append(proofs, storage.GatewayCalendarProof{Metadata: calendar.Calendar{ID: c.ID, Provider: "google", Timezone: "UTC"}, Capabilities: calendar.CalendarCapabilities{CalendarID: c.ID, Provider: "google"}, Class: storage.GatewayPrivateAccess, GoogleRole: "owner", DetailReceipt: c.DetailReceipt})
	}
	must(db.PublishGatewayAuthority(ctx, lease, proofs, now))

	start := calendar.EventTime{DateTime: now.Add(time.Hour).Format(time.RFC3339), TimeZone: "UTC"}
	end := calendar.EventTime{DateTime: now.Add(2 * time.Hour).Format(time.RFC3339), TimeZone: "UTC"}
	source := func(id, response string) calendar.EventV2 {
		return calendar.EventV2{ID: id, CalendarID: work, Provider: "google", Title: "sync " + id, Status: "confirmed", Visibility: "public", Start: start, End: end,
			Attendees: []calendar.AttendeeV2{{PersonV2: calendar.PersonV2{Self: true}, Status: response}, {Status: "declined"}}}
	}
	copyOf := func(id string, event calendar.EventV2) calendar.EventV2 {
		identity, err := calendarprojection.Identity(work, event)
		must(err)
		return calendar.EventV2{ID: id, CalendarID: copies, Provider: "google", Title: event.Title, Status: "confirmed", Visibility: "public", Start: start, End: end,
			Google: &calendar.GoogleEventExtension{PrivateProperties: map[string]string{"calendar_sync_rule": "rule", "calendar_source_event": calendarprojection.CopyMarker(identity)}}}
	}
	accepted, declined, occurrence := source("accepted", "accepted"), source("declined", "declined"), source("series_1", "declined")
	occurrence.RecurringEventID, occurrence.InstanceKind, occurrence.OriginalStart = "series", "occurrence", &start
	// Declined by the calendar, not by the account owner.
	shared := source("shared", "declined")
	shared.CalendarID = copies
	events := map[string][]calendar.EventV2{
		work:   {accepted, declined, occurrence},
		copies: {copyOf("copy-accepted", accepted), copyOf("copy-declined", declined), copyOf("copy-series", occurrence), shared},
	}
	window := storage.SyncWindow{Start: now.Add(-time.Hour), End: now.Add(48 * time.Hour)}
	must(db.EnsureCalendarSyncStates(ctx, now, window))
	due := now.Add(time.Minute)
	for range events {
		state, err := db.ClaimDueCalendarSync(ctx, "test", now, now.Add(time.Minute))
		must(err)
		batch := storage.EventSyncBatch{NextSyncAt: &due}
		for _, event := range events[state.CalendarID] {
			batch.Upserts = append(batch.Upserts, storage.CachedEventUpsert{Event: event})
		}
		must(db.ApplyEventSyncPage(ctx, *state, batch, true, now))
		input, err := db.PreparePublication(ctx, state.CalendarID)
		must(err)
		must(db.PublishCalendar(ctx, input, now))
	}
	svc, err := NewService(db, cipher, Options{Window: window, Now: func() time.Time { return now }})
	must(err)

	list := func(calendars []string, size int) (ids []string) {
		t.Helper()
		token := ""
		for {
			page, _, err := svc.GatewayCoverage(ctx, Request{CalendarIDs: calendars, Start: now, End: now.Add(3 * time.Hour), PageSize: size}, token)
			must(err)
			for _, item := range page.Items {
				ids = append(ids, item.EventID)
			}
			if token = page.NextPageToken; token == "" {
				slices.Sort(ids)
				return ids
			}
		}
	}
	search := func(id string, deleted bool) (ids []string) {
		t.Helper()
		page, err := svc.GatewayDetails(ctx, "search_events", GatewayDetailsRequest{CalendarID: id, Query: "sync", Start: now, End: now.Add(3 * time.Hour), ShowDeleted: deleted})
		must(err)
		for _, item := range page.Items {
			ids = append(ids, item.ID)
		}
		slices.Sort(ids)
		return ids
	}
	visible := []string{"google:accepted", "google:copy-accepted", "google:shared"}
	for name, c := range map[string]struct{ got, want []string }{
		"all calendars":         {list(nil, 25), visible},
		"one event a page":      {list(nil, 1), visible},
		"only the copies":       {list([]string{copies}, 25), []string{"google:copy-accepted", "google:shared"}},
		"only the source":       {list([]string{work}, 25), []string{"google:accepted"}},
		"search":                {search("", false), visible},
		"search in the copies":  {search(copies, false), []string{"google:copy-accepted", "google:shared"}},
		"search with deletions": {search(work, true), []string{"google:accepted", "google:declined", "google:series_1"}},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s: got %v, want %v", name, c.got, c.want)
		}
	}
	if event, err := svc.GatewayEvent(ctx, calendar.EventRef{CalendarID: work, EventID: "google:declined"}); err != nil || event.ID != "google:declined" {
		t.Errorf("a declined event must stay readable by ID: %v", err)
	}
}
