package storage

import (
	"errors"
	"testing"
	"time"

	"calendar-mcp/internal/calendar"
)

func TestPublicationGrace(t *testing.T) {
	due := time.Now()
	for _, state := range []string{"ready", "syncing", "degraded", "failed", "pending", "parked"} {
		for _, delay := range []int{0, 29, 30, 31} {
			now := due.Add(time.Duration(delay) * time.Second)
			if publicationFresh(state, "", due, now) != ((state == "ready" || state == "syncing") && delay <= 30) || publicationFresh(state, "auth", due, now) || publicationFresh(state, "", time.Time{}, now) {
				t.Fatal(state, delay)
			}
		}
	}
}

func TestSharedPublicationSQLite(t *testing.T) { exercisePublication(t, openSQLiteForMigration(t, 30)) }
func exercisePublication(t *testing.T, db *Store) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Migrate(ctx))
	must(db.ConfigurePublications("shared", true))
	now := time.Now().UTC().Truncate(time.Second)
	bounds := SyncWindow{Start: now.Add(-48 * time.Hour), End: now.Add(48 * time.Hour)}
	const account = "test"
	id := calendar.AccountCalendarID("apple", account, "demo")
	must(db.CreateConnection(ctx, Connection{ID: account, Provider: "apple", Status: "connected", EncryptedCredentials: []byte("synthetic"), CredentialVersion: 1, ScopesJSON: "[]", CreatedAt: now, UpdatedAt: now}))
	lease, err := db.ClaimGatewayAuthorityCheck(ctx, account, now, time.Minute)
	must(err)
	proof := GatewayCalendarProof{Metadata: calendar.Calendar{ID: id, Provider: "apple", Timezone: "UTC"}, Capabilities: calendar.CalendarCapabilities{CalendarID: id, Provider: "apple"}, Class: GatewayEventAccess}
	must(db.PublishGatewayAuthority(ctx, lease, []GatewayCalendarProof{proof}, now.Add(time.Second)))
	must(db.EnsureCalendarSyncStates(ctx, now, bounds))
	claim := func(at time.Time) CalendarSyncState {
		st, err := db.ClaimDueCalendarSync(ctx, "sync", at, at.Add(2*time.Minute))
		must(err)
		if st == nil {
			t.Fatal("no sync")
		}
		return *st
	}
	st := claim(now)
	due := now.Add(time.Minute)
	e := cachedTimedEvent("a", now.Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339))
	e.Provider = "apple"
	e.CalendarID = id
	e.Title = "first"
	e.Visibility = "public"
	private := e
	private.ID = "private"
	private.Visibility = "private"
	must(db.ApplyEventSyncPage(ctx, st, EventSyncBatch{Upserts: []CachedEventUpsert{{Event: e}, {Event: private}}, NextSyncAt: &due}, true, now.Add(time.Second)))
	input, err := db.PreparePublication(ctx, id)
	must(err)
	ids, err := db.PublicationCandidates(ctx)
	must(err)
	if len(ids) != 1 || ids[0] != id {
		t.Fatal("missing candidate")
	}
	must(db.ClaimPublication(ctx, input, now, time.Minute))
	ids, err = db.PublicationCandidates(ctx)
	must(err)
	if len(ids) != 0 {
		t.Fatal("leased candidate still eligible")
	}
	if err := db.ClaimPublication(ctx, input, now.Add(time.Second), time.Minute); !errors.Is(err, ErrAuthorityChanged) {
		t.Fatal("duplicate claim", err)
	}
	must(db.PublishCalendar(ctx, input, now.Add(2*time.Second)))
	bad := input
	first := e
	first.ID = "/a%40b"
	second := first
	second.ID = "/a@b"
	bad.Events = []calendar.EventV2{first, second}
	if db.PublishCalendar(ctx, bad, now) == nil {
		t.Fatal("ambiguous CalDAV paths")
	}
	initial, err := db.publishedRevisionForTest(t, id)
	must(err)
	must(db.PublishCalendar(ctx, input, now.Add(3*time.Second)))
	current, err := db.publishedRevisionForTest(t, id)
	must(err)
	if current == "" || current != initial {
		t.Fatal("unstable revision")
	}
	query := GatewayEventQuery{CalendarIDs: []string{id}, Window: SyncWindow{Start: now.Add(-time.Hour), End: now.Add(2 * time.Hour)}, CivilStart: now.Format(calendar.DateLayout), CivilEnd: now.Add(24 * time.Hour).Format(calendar.DateLayout)}
	check := func(at time.Time, title string, stale bool) {
		t.Helper()
		events, meta, err := db.listPublications(ctx, query.CalendarIDs, query.Window.Start, query.Window.End, "", at)
		must(err)
		if len(events) != 2 || (events[0].Title != title && events[1].Title != title) || len(meta) != 1 || meta[0].Stale != stale {
			t.Fatalf("native %v %+v", len(events), meta)
		}
		gw, err := db.ReadGatewayEvents(ctx, query, at, false)
		must(err)
		if len(gw.Items) != 1 || gw.Items[0].Event.Title != title || gw.Incomplete != stale || gw.Sources[0].Version != meta[0].Revision {
			t.Fatalf("gateway rows %d incomplete %v metadata %+v", len(gw.Items), gw.Incomplete, gw.Sources)
		}
	}
	check(now.Add(3*time.Second), "first", false)
	point := GatewayEventQuery{CalendarIDs: query.CalendarIDs, EventID: "apple:a"}
	single, err := db.ReadGatewayEvents(ctx, point, now.Add(4*time.Second), false)
	must(err)
	if single.Incomplete || len(single.Items) != 1 {
		t.Fatal("point read incomplete")
	}
	point.EventID = "private"
	single, err = db.ReadGatewayEvents(ctx, point, now.Add(4*time.Second), false)
	must(err)
	if len(single.Items) != 0 {
		t.Fatal("private point visible")
	}
	expired, err := db.ReadGatewayEvents(ctx, query, now.Add(GatewayAuthorityLifetime+time.Second), false)
	must(err)
	if len(expired.Items) != 0 || !expired.Incomplete {
		t.Fatal("expired proof accepted")
	}
	st = claim(due)
	e.Title = "second"
	must(db.ApplyEventSyncPage(ctx, st, EventSyncBatch{Upserts: []CachedEventUpsert{{Event: e}}}, false, due.Add(time.Second)))
	check(due.Add(30*time.Second), "first", false)
	check(due.Add(31*time.Second), "first", true)
	if err = db.PublishCalendar(ctx, input, due); !errors.Is(err, ErrAuthorityChanged) {
		t.Fatal("accepted old generation", err)
	}
	next := due.Add(2 * time.Minute)
	must(db.ApplyEventSyncPage(ctx, st, EventSyncBatch{NextSyncAt: &next}, true, due.Add(32*time.Second)))
	input, err = db.PreparePublication(ctx, id)
	must(err)
	must(db.PublishCalendar(ctx, input, due.Add(33*time.Second)))
	check(due.Add(34*time.Second), "second", false)
	ticket, err := db.CaptureWriterTicket(ctx, id)
	must(err)
	e.Title = "write"
	must(db.UpsertCachedEventWithTicket(ctx, ticket, e, due.Add(35*time.Second)))
	check(due.Add(36*time.Second), "write", true)
	e.Start.DateTime = now.Add(6 * time.Hour).Format(time.RFC3339)
	e.End.DateTime = now.Add(7 * time.Hour).Format(time.RFC3339)
	must(db.UpsertCachedEventWithTicket(ctx, ticket, e, due.Add(37*time.Second)))
	gw, err := db.ReadGatewayEvents(ctx, query, due.Add(38*time.Second), false)
	must(err)
	if len(gw.Items) != 0 {
		t.Fatal("old time visible")
	}
	moved := query
	moved.Window = SyncWindow{Start: now.Add(5 * time.Hour), End: now.Add(8 * time.Hour)}
	gw, err = db.ReadGatewayEvents(ctx, moved, due.Add(38*time.Second), false)
	must(err)
	if len(gw.Items) != 1 || gw.Items[0].Event.Title != "write" {
		t.Fatal("missing move")
	}
	must(db.DeleteCachedEventWithTicket(ctx, ticket, calendar.EventRef{CalendarID: id, EventID: e.ID}, due.Add(39*time.Second)))
	gw, err = db.ReadGatewayEvents(ctx, moved, due.Add(40*time.Second), false)
	must(err)
	if len(gw.Items) != 0 {
		t.Fatal("deleted event visible")
	}
	point.EventID = "a"
	single, err = db.ReadGatewayEvents(ctx, point, due.Add(40*time.Second), false)
	must(err)
	if len(single.Items) != 1 || !single.Items[0].Cancelled {
		t.Fatal("missing native deletion")
	}
	must(db.SetCalendarEnabled(ctx, id, false, due.Add(41*time.Second)))
	events, statuses, err := db.ListVisibleCachedEvents(ctx, []string{id}, bounds.Start, bounds.End)
	must(err)
	if len(events) != 0 || statuses[0].Status != "unavailable" {
		t.Fatal("revoked publication visible")
	}
}

func (s *Store) publishedRevisionForTest(t *testing.T, id string) (string, error) {
	var revision string
	err := s.db.QueryRowContext(t.Context(), s.query("SELECT revision FROM calendar_publications WHERE calendar_id=?"), id).Scan(&revision)
	return revision, err
}

func TestPublicationComparisonNormalizesLegacyIDs(t *testing.T) {
	for _, provider := range []string{"google", "apple", "microsoft"} {
		raw := cachedTimedEvent("a", "2026-12-14T10:00:00Z", "2026-12-14T11:00:00Z")
		raw.CalendarID = provider + ":demo"
		raw.Provider = ""
		raw.RecurringEventID = "parent"
		published := raw
		published.Provider = provider
		published.ID = provider + ":a"
		published.RecurringEventID = provider + ":parent"
		statuses := []CachedSourceStatus{{CalendarID: raw.CalendarID, Provider: provider}}
		key := raw.CalendarID + "\x00" + published.ID
		hash := func(e calendar.EventV2) string {
			return publicationComparisonIndex([]calendar.EventV2{e}, statuses)[key]
		}
		if hash(raw) == "" || hash(raw) != hash(published) {
			t.Fatal(provider, "identity mismatch")
		}
		published.Title += "edited"
		if hash(raw) == hash(published) {
			t.Fatal(provider, "edit missed")
		}
	}
}
