package storage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/credentials"
)

func TestPublicationBoundaries(t *testing.T) {
	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	w := SyncWindow{Start: start, End: start.Add(24 * time.Hour)}
	e := cachedTimedEvent("test", "2026-12-15T00:00:00Z", "2026-12-15T01:00:00Z")
	check := func(zone string, want bool) {
		t.Helper()
		b, _ := json.Marshal(e)
		if outsidePublicationWindow(string(b), w, "apple", zone) != want {
			t.Fatal("wrong window decision", zone, e.InstanceKind)
		}
	}
	check("", true)
	e.RecurringEventID = "parent"
	check("", false)
	e.RecurringEventID = ""
	e.Start = calendar.EventTime{Date: "2026-12-15"}
	e.End = calendar.EventTime{Date: "2026-12-16"}
	check("", false)
	check("UTC", true)
	check("Europe/Belgrade", false)
	e.Provider = "apple"
	e.ID = "apple:/a%2540%40b%2Fc"
	e.ETag = "\"abc\""
	x := gatewayPresentation(e)
	if x.ID != "apple:/a%2540@b%2Fc" || x.ETag != "abc" || e.ETag == x.ETag {
		t.Fatal("lossy presentation")
	}
}
func TestSharedPublicationMutationsSQLite(t *testing.T) {
	exercisePublicationMutations(t, openSQLiteForMigration(t, 30))
}
func exercisePublicationMutations(t *testing.T, db *Store) {
	ctx, now, id, w, e, other, must := mutationFixture(t, db, false)
	must(db.ConfigurePublications("shadow", true))
	ticket, err := db.CaptureGatewayPublication(ctx, id, now)
	must(err)
	must(db.PublishGatewayEvents(ctx, ticket, []calendar.EventV2{e, other}, true, now, now, nil))
	must(db.ClassifyShadowSeries(ctx, ticket, func(rows []calendar.EventV2) bool { return len(rows) == 2 }, now))
	must(db.CompareShadowGateway(ctx, id, now))
	must(db.ConfigurePublications("shared", true))
	query := GatewayEventQuery{CalendarIDs: []string{id}, Window: w, CivilStart: now.Format(calendar.DateLayout), CivilEnd: now.Add(24 * time.Hour).Format(calendar.DateLayout)}
	write := func(kind, key string, scope calendar.MutationScope, result *calendar.EventV2) {
		t.Helper()
		r, err := db.BeginGatewayWrite(ctx, []string{id}, calendar.GatewayWriteScope{Kind: kind, CalendarID: id, EventID: key, Scope: scope})
		must(err)
		must(r.Authorize(ctx))
		must(r.Complete(ctx, &calendar.OperationResult{Status: "completed", Event: result}, false))
	}
	e.Title = "edited"
	write("update", "child", calendar.ScopeSingle, &e)
	write("delete", "other", calendar.ScopeSingle, nil)
	point := GatewayEventQuery{CalendarIDs: query.CalendarIDs, EventID: "other"}
	gw, err := db.ReadGatewayEvents(ctx, point, time.Now(), false)
	must(err)
	if len(gw.Items) != 1 || !gw.Items[0].Cancelled {
		t.Fatal("missing delete receipt")
	}
	gw, err = db.ReadGatewayEvents(ctx, query, time.Now(), false)
	must(err)
	if len(gw.Items) != 1 || gw.Items[0].Event.Title != "edited" {
		t.Fatalf("single change lost, items %d", len(gw.Items))
	}
	write("delete", "parent", calendar.ScopeSeries, nil)
	gw, err = db.ReadGatewayEvents(ctx, query, time.Now(), false)
	must(err)
	if len(gw.Items) != 0 || !gw.Incomplete {
		t.Fatal("series still visible")
	}
	var n int
	must(db.db.QueryRowContext(ctx, db.query("SELECT count(*) FROM calendar_publication_changes WHERE calendar_id=? AND event_id='google:child'"), id).Scan(&n))
	if n != 0 {
		t.Fatal("earlier edit could revive deleted occurrence")
	}

	refresh := func(at time.Time) {
		t.Helper()
		st, err := db.ClaimDueCalendarSync(ctx, "next", at, at.Add(time.Minute))
		must(err)
		if st == nil {
			t.Fatal("expected pending sync")
		}
		next := at.Add(time.Minute)
		must(db.ApplyEventSyncPage(ctx, *st, EventSyncBatch{FullSync: true, Upserts: []CachedEventUpsert{{Event: e}}, NextSyncAt: &next}, true, at))
		in, err := db.PreparePublication(ctx, id)
		must(err)
		must(db.PublishCalendar(ctx, in, at))
	}
	e.ID = "new-child"
	e.RecurringEventID = "new-parent"
	refresh(now.Add(10 * time.Second))
	other.ID = "outside"
	other.Start.DateTime = now.Add(6 * time.Hour).Format(time.RFC3339)
	other.End.DateTime = now.Add(7 * time.Hour).Format(time.RFC3339)
	write("update", "outside", calendar.ScopeSingle, &other)
	write("delete", e.ID, calendar.ScopeFollowing, nil)
	gw, err = db.ReadGatewayEvents(ctx, query, time.Now(), false)
	must(err)
	if len(gw.Items) != 0 || !gw.Incomplete {
		t.Fatal("following change did not fence snapshot")
	}
	count := func(want int) {
		t.Helper()
		must(db.db.QueryRowContext(ctx, db.query("SELECT count(*) FROM calendar_publication_changes WHERE calendar_id=? AND event_id='google:outside'"), id).Scan(&n))
		if n != want {
			t.Fatal("unexpected outside overlay count", n)
		}
	}
	count(1)
	e.ID = "unrelated"
	e.RecurringEventID = ""
	refresh(now.Add(20 * time.Second))
	count(0)
}

func mutationFixture(t *testing.T, db *Store, primary bool) (context.Context, time.Time, string, SyncWindow, calendar.EventV2, calendar.EventV2, func(error)) {
	t.Helper()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Migrate(ctx))
	must(db.ConfigurePublications("shared", true))
	cipher, err := credentials.NewCipher(base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))
	must(err)
	db.SetArtifactCipher(cipher)
	now := time.Now().UTC().Truncate(time.Second)
	const account = "series"
	id := calendar.AccountCalendarID("google", account, "demo")
	must(db.CreateConnection(ctx, Connection{ID: account, Provider: "google", Status: "connected", EncryptedCredentials: []byte("fixture"), CredentialVersion: 1, ScopesJSON: "[]", CreatedAt: now, UpdatedAt: now}))
	receipt := seedOrdinaryGoogleReceipt(t, db, account, id, "demo", now, primary)
	lease, err := db.ClaimGatewayAuthorityCheck(ctx, account, now, time.Minute)
	must(err)
	proof := GatewayCalendarProof{Metadata: calendar.Calendar{ID: id, Provider: "google", Timezone: "UTC"}, Capabilities: calendar.CalendarCapabilities{CalendarID: id, Provider: "google"}, Class: GatewayPrivateAccess, GoogleRole: "owner", DetailReceipt: receipt}
	must(db.PublishGatewayAuthority(ctx, lease, []GatewayCalendarProof{proof}, now))
	w := SyncWindow{Start: now.Add(-time.Hour), End: now.Add(4 * time.Hour)}
	must(db.EnsureCalendarSyncStates(ctx, now, w))
	st, err := db.ClaimDueCalendarSync(ctx, "test", now, now.Add(time.Minute))
	must(err)
	due := now.Add(time.Minute)
	e := cachedTimedEvent("child", now.Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339))
	e.CalendarID = id
	e.Provider = "google"
	e.RecurringEventID = "parent"
	e.InstanceKind = "occurrence"
	e.Visibility = "public"
	e.Status = "confirmed"
	e.ETag = "v1"
	e.Attendees = []calendar.AttendeeV2{{PersonV2: calendar.PersonV2{Self: true}, Status: "needsAction"}}
	other := e
	other.ID = "other"
	other.RecurringEventID = ""
	other.InstanceKind = ""
	must(db.ApplyEventSyncPage(ctx, *st, EventSyncBatch{Upserts: []CachedEventUpsert{{Event: e}, {Event: other}}, NextSyncAt: &due}, true, now))
	in, err := db.PreparePublication(ctx, id)
	must(err)
	must(db.PublishCalendar(ctx, in, now))
	return ctx, now, id, w, e, other, must
}
func TestInvitationSnapshotSQLite(t *testing.T) {
	exerciseInvitationSnapshot(t, openSQLiteForMigration(t, 30))
}
func exerciseInvitationSnapshot(t *testing.T, db *Store) {
	ctx, now, id, w, e, other, must := mutationFixture(t, db, true)
	query := GatewayEventQuery{CalendarIDs: []string{id}, Window: w, CivilStart: now.Format(calendar.DateLayout), CivilEnd: now.Add(24 * time.Hour).Format(calendar.DateLayout)}
	check := func(at time.Time, count int, stale bool, status string) {
		t.Helper()
		events, sources, err := db.listPublications(ctx, query.CalendarIDs, w.Start, w.End, "", at)
		must(err)
		gw, err := db.ReadGatewayEvents(ctx, query, at, false)
		must(err)
		if len(events) != count || len(gw.Items) != count || len(sources) != 1 || sources[0].Stale != stale || stale && !gw.Incomplete {
			t.Fatalf("native=%d gateway=%d stale=%v incomplete=%v", len(events), len(gw.Items), sources[0].Stale, gw.Incomplete)
		}
		if count == 0 {
			return
		}
		seen := map[string]string{}
		for _, item := range events {
			seen[item.ID] = calendar.SelfResponseStatus(item, true)
		}
		if seen["google:child"] != status || seen["google:other"] != "needsAction" {
			t.Fatal(seen)
		}
	}
	check(now, 2, false, "needsAction")
	finish, err := db.BeginInvitationDispatch(ctx, id)
	must(err)
	check(now, 2, true, "needsAction")
	if _, err := db.BeginWriteDispatch(ctx, []string{id}); err == nil {
		t.Fatal("concurrent writer admitted")
	}
	old := e
	e.Attendees = append([]calendar.AttendeeV2(nil), e.Attendees...)
	e.ETag = "v2"
	e.Attendees[0].Status = "declined"
	must(finish(ctx, &e))
	check(now, 2, true, "declined")
	check(now.Add(GatewayAuthorityLifetime+time.Second), 0, true, "")
	// A series response or a proven pre-dispatch failure has no instance to insert.
	finish, err = db.BeginInvitationDispatch(ctx, id)
	must(err)
	must(finish(ctx, nil))
	check(now, 2, true, "declined")
	refresh := func(at time.Time, event calendar.EventV2) {
		t.Helper()
		st, err := db.ClaimDueCalendarSync(ctx, "next", at, at.Add(time.Minute))
		must(err)
		if st == nil {
			t.Fatal("expected pending sync")
		}
		next := at.Add(time.Minute)
		must(db.ApplyEventSyncPage(ctx, *st, EventSyncBatch{FullSync: true, Upserts: []CachedEventUpsert{{Event: event}, {Event: other}}, NextSyncAt: &next}, true, at))
		in, err := db.PreparePublication(ctx, id)
		must(err)
		must(db.PublishCalendar(ctx, in, at))
	}
	at := now.Add(10 * time.Second)
	refresh(at, old)
	check(at, 2, true, "declined")
	at = at.Add(2 * time.Minute)
	refresh(at, e)
	check(at, 2, false, "declined")
	release, err := db.BeginWriteDispatch(ctx, []string{id})
	must(err)
	check(at, 0, true, "")
	must(release(ctx))
	finish, err = db.BeginInvitationDispatch(ctx, id)
	must(err)
	must(finish(ctx, nil))
	check(at, 0, true, "")

}

func TestInvitationAccessRevokedDuringResponse(t *testing.T) {
	db := openSQLiteForMigration(t, 30)
	ctx, now, id, w, e, _, must := mutationFixture(t, db, true)
	finish, err := db.BeginInvitationDispatch(ctx, id)
	must(err)
	_, err = db.db.ExecContext(ctx, db.query("DELETE FROM gateway_calendar_grants WHERE calendar_id=?"), id)
	must(err)
	hidden := func() {
		t.Helper()
		events, sources, err := db.listPublications(ctx, []string{id}, w.Start, w.End, "", now)
		must(err)
		if len(events) != 0 || len(sources) != 1 || !sources[0].Stale {
			t.Fatal("revoked snapshot exposed")
		}
	}
	hidden()
	must(finish(ctx, &e))
	hidden()
}
