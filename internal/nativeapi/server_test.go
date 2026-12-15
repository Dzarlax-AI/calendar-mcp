package nativeapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"calendar-mcp/internal/application"
	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/storage"
)

type testProvider struct {
	attendees     []calendar.AttendeeV2
	createRequest calendar.CreateEventRequestV2
	updateRequest calendar.UpdateEventRequestV2
	listCalls     int
	calendarCalls int
}

func (*testProvider) Name() string { return "google" }
func (p *testProvider) ListCalendars(context.Context) ([]calendar.Calendar, error) {
	p.calendarCalls++
	return nil, nil
}
func (*testProvider) GetEvents(context.Context, string, time.Time, time.Time) ([]calendar.Event, error) {
	return nil, nil
}
func (*testProvider) CreateEvent(context.Context, string, calendar.EventCreate) (*calendar.Event, error) {
	return nil, nil
}
func (*testProvider) UpdateEvent(context.Context, string, string, calendar.EventUpdate) (*calendar.Event, error) {
	return nil, nil
}
func (*testProvider) DeleteEvent(context.Context, string, string) error { return nil }
func (*testProvider) Capabilities(context.Context, string) (calendar.CalendarCapabilities, error) {
	return calendar.CalendarCapabilities{
		Operations:           calendar.OperationCapabilities{List: true, Create: true, Update: true},
		MutationScopes:       []calendar.MutationScope{calendar.ScopeSingle},
		NotificationPolicies: []calendar.NotificationPolicy{calendar.NotificationsNone},
	}, nil
}
func (p *testProvider) ListEventsV2(context.Context, calendar.ListEventsRequestV2) (calendar.Page[calendar.EventV2], error) {
	p.listCalls++
	return calendar.Page[calendar.EventV2]{Items: []calendar.EventV2{{ID: "event-1", Attendees: p.attendees, CalendarID: "google:primary", Provider: "google", Title: "Planning", Start: calendar.EventTime{DateTime: "2026-08-28T09:00:00Z", TimeZone: "UTC"}, End: calendar.EventTime{DateTime: "2026-08-28T10:00:00Z", TimeZone: "UTC"}}}, Complete: true}, nil
}
func (*testProvider) GetEventV2(_ context.Context, ref calendar.EventRef) (*calendar.EventV2, error) {
	return &calendar.EventV2{ID: ref.EventID, CalendarID: ref.CalendarID, Provider: "google", ETag: "created-etag", Start: calendar.EventTime{DateTime: "2026-08-29T09:00:00Z", TimeZone: "UTC"}, End: calendar.EventTime{DateTime: "2026-08-29T10:00:00Z", TimeZone: "UTC"}}, nil
}
func (p *testProvider) CreateEventV2(_ context.Context, request calendar.CreateEventRequestV2) (*calendar.EventV2, error) {
	p.createRequest = request
	return &calendar.EventV2{ID: "created", CalendarID: request.CalendarID, Provider: "google", ETag: "created-etag", Title: request.Event.Title, Description: request.Event.Description, Location: request.Event.Location, Start: request.Event.Start, End: request.Event.End}, nil
}
func (p *testProvider) UpdateEventV2(_ context.Context, request calendar.UpdateEventRequestV2) (*calendar.OperationResult, error) {
	p.updateRequest = request
	if request.ExpectedETag == "conflict" {
		return nil, calendar.NewAPIError(calendar.ErrorConflict, "event ETag does not match expected_etag")
	}
	if request.ExpectedETag == "rate-limited" {
		return nil, calendar.NewAPIError(calendar.ErrorRateLimited, "provider rate limit reached")
	}
	return &calendar.OperationResult{Status: "updated", Event: &calendar.EventV2{ID: request.Ref.EventID, CalendarID: request.Ref.CalendarID, Provider: "google", ETag: "updated-etag"}}, nil
}
func (*testProvider) DeleteEventV2(context.Context, calendar.DeleteEventRequestV2) (*calendar.OperationResult, error) {
	return nil, nil
}

func testHandler(t *testing.T, writesEnabled bool) (http.Handler, *testProvider, *storage.Store) {
	t.Helper()
	ctx := context.Background()
	store, err := storage.Open(ctx, "sqlite://"+filepath.Join(t.TempDir(), "calendar.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := store.CreateConnection(ctx, storage.Connection{ID: "account", Provider: "google", AccountFingerprint: "account", DisplayName: "Personal", Status: "connected", EncryptedCredentials: []byte("test"), CredentialVersion: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertCalendar(ctx, storage.Calendar{ID: "google:primary", ConnectionID: "account", ProviderCalendarID: "primary", Name: "Primary", Timezone: "UTC", CanRead: true, CanWrite: true, DiscoveredAt: now}); err != nil {
		t.Fatal(err)
	}
	provider := &testProvider{}
	app := application.New(calendar.NewRegistry([]calendar.Provider{provider}))
	cachedEventsApp := app.CloneWithEventReadModel(store, storage.SyncWindow{Start: now.AddDate(0, 0, -7), End: now.AddDate(0, 0, 7)})
	return New(Config{App: app, CachedEventsApp: cachedEventsApp, Store: store, Token: "native-token", ReadOnlyToken: "read-only-token", WritesEnabled: writesEnabled}).Handler(), provider, store
}

func request(handler http.Handler, method, path, token string, body ...string) *httptest.ResponseRecorder {
	var reader *strings.Reader
	if len(body) > 0 {
		reader = strings.NewReader(body[0])
	} else {
		reader = strings.NewReader("")
	}
	r := httptest.NewRequest(method, path, reader)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func TestNativeAPIRequiresDedicatedToken(t *testing.T) {
	handler, _, _ := testHandler(t, false)
	if got := request(handler, http.MethodGet, "/bootstrap", "").Code; got != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", got, http.StatusUnauthorized)
	}
	if got := request(handler, http.MethodGet, "/bootstrap", "wrong").Code; got != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", got, http.StatusUnauthorized)
	}
	if got := request(handler, http.MethodGet, "/bootstrap", "native-token").Code; got != http.StatusOK {
		t.Fatalf("status = %d, want %d", got, http.StatusOK)
	}
	if got := request(handler, http.MethodGet, "/cached-events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z", "").Code; got != http.StatusUnauthorized {
		t.Fatalf("cached events status = %d, want %d", got, http.StatusUnauthorized)
	}
	if got := request(handler, http.MethodGet, "/cached-events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z", "native-token").Code; got != http.StatusUnauthorized {
		t.Fatalf("cached events with native token status = %d, want %d", got, http.StatusUnauthorized)
	}
	if got := request(handler, http.MethodGet, "/cached-events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z", "read-only-token").Code; got != http.StatusOK {
		t.Fatalf("cached events with read-only token status = %d, want %d", got, http.StatusOK)
	}
	if got := request(handler, http.MethodPost, "/events", "read-only-token", `{}`).Code; got != http.StatusMethodNotAllowed {
		t.Fatalf("write with read-only token status = %d, want %d", got, http.StatusMethodNotAllowed)
	}
}

func TestReadOnlyCalendarCatalog(t *testing.T) {
	handler, provider, store := testHandler(t, true)
	now := time.Now().UTC()
	for _, item := range []storage.Calendar{
		{ID: "google:unicode", ConnectionID: "account", ProviderCalendarID: "unicode", Name: "Календарь", Timezone: "Europe/Belgrade", CanRead: true, DiscoveredAt: now},
		{ID: "google:first", ConnectionID: "account", ProviderCalendarID: "first", Name: "Alpha", CanRead: true, CanWrite: true, DiscoveredAt: now},
		{ID: "google:hidden", ConnectionID: "account", ProviderCalendarID: "hidden", Name: "Hidden", CanRead: false, CanWrite: true, DiscoveredAt: now},
	} {
		if err := store.UpsertCalendar(t.Context(), item); err != nil {
			t.Fatal(err)
		}
	}
	for _, token := range []string{"", "wrong", "native-token", "mcp-token"} {
		if got := request(handler, http.MethodGet, "/calendars", token).Code; got != http.StatusUnauthorized {
			t.Fatalf("token %q: status %d", token, got)
		}
	}
	if got := request(handler, http.MethodPost, "/calendars", "read-only-token").Code; got != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d", got)
	}
	if got := request(handler, http.MethodPost, "/events", "read-only-token", `{}`).Code; got != http.StatusUnauthorized {
		t.Fatalf("write status = %d", got)
	}
	if got := request(handler, http.MethodGet, "/bootstrap", "read-only-token").Code; got != http.StatusUnauthorized {
		t.Fatalf("bootstrap status = %d", got)
	}
	w := request(handler, http.MethodGet, "/calendars", "read-only-token")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var response struct {
		Calendars []calendarResponse `json:"calendars"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Calendars) != 3 || response.Calendars[0].Name != "Alpha" || response.Calendars[1].Name != "Primary" || response.Calendars[2].Name != "Календарь" || response.Calendars[2].TimeZone != "Europe/Belgrade" {
		t.Fatalf("catalog = %#v", response.Calendars)
	}
	for _, item := range response.Calendars {
		if !item.CanRead || item.CanWrite || !item.ReadOnly {
			t.Fatalf("permissions = %#v", item)
		}
	}
	if provider.calendarCalls != 0 || provider.listCalls != 0 || provider.createRequest.CalendarID != "" || provider.updateRequest.Ref.CalendarID != "" {
		t.Fatal("catalog invoked provider")
	}
	if got := New(Config{Store: store, Token: "native-token"}).Handler(); request(got, http.MethodGet, "/calendars", "native-token").Code != http.StatusNotFound {
		t.Fatal("catalog enabled without read-only token")
	}
	if got := request(New(Config{ReadOnlyToken: "read-only-token"}).Handler(), http.MethodGet, "/calendars", "read-only-token").Code; got != http.StatusServiceUnavailable {
		t.Fatalf("missing store status = %d", got)
	}
}

func TestReadOnlyCalendarCatalogLimit(t *testing.T) {
	handler, _, store := testHandler(t, false)
	now := time.Now().UTC()
	for i := 0; i < 1999; i++ {
		id := fmt.Sprintf("google:test-%04d", i)
		if err := store.UpsertCalendar(t.Context(), storage.Calendar{ID: id, ConnectionID: "account", ProviderCalendarID: id, Name: id, CanRead: true, DiscoveredAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if got := request(handler, http.MethodGet, "/calendars", "read-only-token").Code; got != http.StatusOK {
		t.Fatalf("2000 entries status = %d", got)
	}
	if err := store.UpsertCalendar(t.Context(), storage.Calendar{ID: "google:overflow", ConnectionID: "account", ProviderCalendarID: "overflow", Name: "overflow", CanRead: true, DiscoveredAt: now}); err != nil {
		t.Fatal(err)
	}
	w := request(handler, http.MethodGet, "/calendars", "read-only-token")
	if w.Code != http.StatusServiceUnavailable || strings.TrimSpace(w.Body.String()) != `{"error":"catalog_too_large"}` {
		t.Fatalf("overflow status = %d, body = %s", w.Code, w.Body.String())
	}
}

func TestNativeAPICachedEventsUsesProjectionAndReportsPartialFreshness(t *testing.T) {
	handler, provider, store := testHandler(t, false)
	prepareCachedCalendar(t, store, "google:primary")
	now := time.Now().UTC()
	if err := store.UpsertCalendar(t.Context(), storage.Calendar{ID: "google:unwarmed", ConnectionID: "account", ProviderCalendarID: "unwarmed", Name: "Unwarmed", Timezone: "UTC", CanRead: true, CanWrite: false, DiscoveredAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, event := range []calendar.EventV2{
		{ID: "timed", CalendarID: "google:primary", Provider: "google", Title: "Planning", Description: "must not leave the cache endpoint", Status: "confirmed", Start: calendar.EventTime{DateTime: "2026-08-28T09:00:00Z", TimeZone: "UTC"}, End: calendar.EventTime{DateTime: "2026-08-28T10:00:00Z", TimeZone: "UTC"}},
		{ID: "all-day", CalendarID: "google:primary", Provider: "google", Title: "Holiday", Start: calendar.EventTime{Date: "2026-08-28"}, End: calendar.EventTime{Date: "2026-08-29"}},
	} {
		if err := store.UpsertCachedEvent(t.Context(), event, now); err != nil {
			t.Fatal(err)
		}
	}

	w := request(handler, http.MethodGet, "/cached-events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z&calendar_id=google:primary&calendar_id=google:unwarmed", "read-only-token")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if provider.listCalls != 0 {
		t.Fatalf("cached endpoint called provider ListEventsV2 %d times", provider.listCalls)
	}
	if strings.Contains(w.Body.String(), "description") || strings.Contains(w.Body.String(), "time_zone") || strings.Contains(w.Body.String(), "provider") {
		t.Fatalf("cached response exposes fields outside the narrow DTO: %s", w.Body.String())
	}
	var response cachedEventsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Complete || len(response.Items) != 2 || len(response.Sources) != 2 {
		t.Fatalf("response = %#v, body = %s", response, w.Body.String())
	}
	if response.Items[0].Start.Date != "2026-08-28" || response.Items[0].End.Date != "2026-08-29" {
		t.Fatalf("all-day event = %#v", response.Items[0])
	}
	if response.Items[1].Start.DateTime != "2026-08-28T09:00:00Z" || response.Items[1].End.DateTime != "2026-08-28T10:00:00Z" {
		t.Fatalf("timed event = %#v", response.Items[1])
	}
	if source := response.Sources[0]; source.CalendarID != "google:primary" || source.Status != "ready" || source.Stale || source.LastSuccessAt == nil || source.NextSyncAt == nil || source.CoverageComplete == nil {
		t.Fatalf("ready source = %#v", response.Sources[0])
	}
	if source := response.Sources[1]; source.CalendarID != "google:unwarmed" || source.Status != "pending" || !source.Stale || source.LastSuccessAt != nil || source.NextSyncAt != nil || source.CoverageComplete != nil {
		t.Fatalf("pending source = %#v", response.Sources[1])
	}
	for _, bounds := range []string{
		"start=2026-08-28T09:30:00Z&end=2026-08-28T09:45:00Z",
		"start=2026-08-28T11:30:00%2B02:00&end=2026-08-28T11:45:00%2B02:00",
		"start=2026-08-28T04:00:00-05:30&end=2026-08-28T04:15:00-05:30",
	} {
		result := request(handler, http.MethodGet, "/cached-events?calendar_id=google:primary&"+bounds, "read-only-token")
		var page cachedEventsResponse
		if err := json.Unmarshal(result.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if result.Code != http.StatusOK || len(page.Items) != 2 ||
			page.Items[1].Start.DateTime != "2026-08-28T09:00:00Z" {
			t.Fatalf("equivalent cached range %s: %d %s", bounds, result.Code, result.Body.String())
		}
	}
	if provider.listCalls != 0 {
		t.Fatalf("equivalent cached ranges called provider: %d", provider.listCalls)
	}
}

func TestNativeCachedEventsKnownUnreadableSource(t *testing.T) {
	handler, provider, store := testHandler(t, false)
	prepareCachedCalendar(t, store, "google:primary")
	now := time.Now().UTC()
	ctx := t.Context()
	if err := store.UpsertCalendar(t.Context(), storage.Calendar{ID: "google:revoked", ConnectionID: "account", ProviderCalendarID: "revoked", Name: "private name", DiscoveredAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateConnection(ctx, storage.Connection{ID: "ms", Provider: "microsoft", DisplayName: "Synthetic", Status: "connected", EncryptedCredentials: []byte("test"), CredentialVersion: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	const reconnecting = "microsoft:ms:cal"
	if err := store.UpsertCalendar(ctx, storage.Calendar{ID: reconnecting, ConnectionID: "ms", ProviderCalendarID: "cal", Name: "Synthetic", CanRead: true, DiscoveredAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginAuthorization(ctx, "ms", []byte("test-reconnect"), now); err != nil {
		t.Fatal(err)
	}
	event := calendar.EventV2{ID: "keep", CalendarID: "google:primary", Provider: "google", Title: "keep", Start: calendar.EventTime{DateTime: "2026-08-28T09:00:00Z", TimeZone: "UTC"}, End: calendar.EventTime{DateTime: "2026-08-28T10:00:00Z", TimeZone: "UTC"}}
	if err := store.UpsertCachedEvent(t.Context(), event, now); err != nil {
		t.Fatal(err)
	}
	base := "/cached-events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z"
	w := request(handler, http.MethodGet, base+"&calendar_id=google:primary&calendar_id=google:revoked", "read-only-token")
	var response cachedEventsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || response.Complete || len(response.Items) != 1 || len(response.Sources) != 2 || response.Sources[1] != (cachedSource{CalendarID: "google:revoked", Status: "unavailable", Stale: true}) || strings.Contains(w.Body.String(), "private name") {
		t.Fatalf("mixed response: %d %s", w.Code, w.Body.String())
	}
	if got := request(handler, http.MethodGet, base+"&calendar_id=google:unknown", "read-only-token").Code; got != http.StatusForbidden {
		t.Fatalf("unknown status = %d", got)
	}
	w = request(handler, http.MethodGet, base, "read-only-token")
	if strings.Contains(w.Body.String(), "google:revoked") || strings.Contains(w.Body.String(), reconnecting) || provider.listCalls != 0 {
		t.Fatalf("implicit response: %s, provider calls=%d", w.Body.String(), provider.listCalls)
	}
	w = request(handler, http.MethodGet, base+"&calendar_id="+reconnecting, "read-only-token")
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || response.Complete || len(response.Items) != 0 || len(response.Sources) != 1 ||
		response.Sources[0] != (cachedSource{CalendarID: reconnecting, Status: "unavailable", Stale: true}) {
		t.Fatalf("explicit reconnecting source: %s", w.Body.String())
	}
}

func TestNativeCachedSourceErrorCodeIsAllowlisted(t *testing.T) {
	for _, code := range []string{"transient", "rate_limited", "auth", "permission", "unsupported", "protocol"} {
		if got := safeNativeSyncErrorCode(code); got != code {
			t.Fatalf("safeNativeSyncErrorCode(%q) = %q", code, got)
		}
	}
	for _, code := range []string{"provider_down", "https://private.example/token", "raw error"} {
		if got := safeNativeSyncErrorCode(code); got != "" {
			t.Fatalf("unsafe error code %q escaped as %q", code, got)
		}
	}
}

func TestNativeAPICachedEventsIsIncompleteOutsideProjectionWindow(t *testing.T) {
	handler, _, store := testHandler(t, false)
	prepareCachedCalendar(t, store, "google:primary")
	w := request(handler, http.MethodGet, "/cached-events?start=2030-08-28T00:00:00Z&end=2030-08-29T00:00:00Z&calendar_id=google:primary", "read-only-token")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var response cachedEventsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Complete {
		t.Fatalf("response outside projection window must be incomplete: %#v", response)
	}
	if source := response.Sources[0]; source.CoverageComplete == nil || *source.CoverageComplete {
		t.Fatalf("coverage outside the stored window = %#v, want false", source.CoverageComplete)
	}
}

func TestNativeAPICachedSourceProjectsWindowBoundaryTimesAndSafeError(t *testing.T) {
	handler, provider, store := testHandler(t, false)
	window := storage.SyncWindow{Start: mustNativeTime(t, "2026-08-28T00:00:00Z"), End: mustNativeTime(t, "2026-08-29T00:00:00Z")}
	expected := prepareCachedCalendarWithWindow(t, store, "google:primary", window, "protocol")
	path := "/cached-events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z&calendar_id=google:primary"
	w := request(handler, http.MethodGet, path, "read-only-token")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var response cachedEventsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if provider.listCalls != 0 {
		t.Fatalf("cached diagnostics called provider ListEventsV2 %d times", provider.listCalls)
	}
	if len(response.Sources) != 1 {
		t.Fatalf("sources = %#v", response.Sources)
	}
	source := response.Sources[0]
	if source.Status != "degraded" || source.ErrorCode != "protocol" || source.LastSuccessAt == nil || source.NextSyncAt == nil {
		t.Fatalf("diagnostic source = %#v", source)
	}
	if *source.LastSuccessAt != expected.LastSuccessAt.UTC().Format(time.RFC3339) || *source.NextSyncAt != expected.NextSyncAt.UTC().Format(time.RFC3339) {
		t.Fatalf("UTC timestamps = last:%q next:%q, expected %#v", *source.LastSuccessAt, *source.NextSyncAt, expected)
	}
	if source.CoverageComplete == nil || !*source.CoverageComplete {
		t.Fatalf("exact window boundary coverage = %#v, want true", source.CoverageComplete)
	}
	outside := request(handler, http.MethodGet, "/cached-events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:01Z&calendar_id=google:primary", "read-only-token")
	if outside.Code != http.StatusOK {
		t.Fatalf("outside boundary status = %d, body = %s", outside.Code, outside.Body.String())
	}
	if err := json.Unmarshal(outside.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if source := response.Sources[0]; source.CoverageComplete == nil || *source.CoverageComplete {
		t.Fatalf("coverage past the stored boundary = %#v, want false", source.CoverageComplete)
	}
	if provider.listCalls != 0 {
		t.Fatalf("diagnostic range check called provider ListEventsV2 %d times", provider.listCalls)
	}
}

func TestNativeAPICachedEventsReturnsServiceUnavailableWithoutReadModel(t *testing.T) {
	handler, _, store := testHandler(t, false)
	provider := &testProvider{}
	app := application.New(calendar.NewRegistry([]calendar.Provider{provider}))
	handler = New(Config{App: app, Store: store, Token: "native-token", ReadOnlyToken: "read-only-token"}).Handler()
	if got := request(handler, http.MethodGet, "/cached-events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z", "read-only-token").Code; got != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", got, http.StatusServiceUnavailable)
	}
}

func prepareCachedCalendar(t *testing.T, store *storage.Store, calendarID string) {
	t.Helper()
	now := time.Now().UTC()
	if err := store.EnsureCalendarSyncStates(t.Context(), now, storage.SyncWindow{Start: now.AddDate(0, 0, -7), End: now.AddDate(0, 0, 7)}); err != nil {
		t.Fatal(err)
	}
	state, err := store.ClaimDueCalendarSync(t.Context(), "warm-worker", now, now.Add(time.Minute))
	if err != nil || state == nil || state.CalendarID != calendarID {
		t.Fatalf("claim cached calendar state=%#v err=%v", state, err)
	}
	next := now.Add(time.Hour)
	if err := store.ApplyEventSyncPage(t.Context(), *state, storage.EventSyncBatch{NextSyncAt: &next}, true, now); err != nil {
		t.Fatal(err)
	}
}

func prepareCachedCalendarWithWindow(t *testing.T, store *storage.Store, calendarID string, window storage.SyncWindow, errorCode string) storage.CachedSourceStatus {
	t.Helper()
	now := time.Now().UTC()
	if err := store.EnsureCalendarSyncStates(t.Context(), now, window); err != nil {
		t.Fatal(err)
	}
	state, err := store.ClaimDueCalendarSync(t.Context(), "diagnostic-worker", now, now.Add(time.Minute))
	if err != nil || state == nil || state.CalendarID != calendarID {
		t.Fatalf("claim diagnostic calendar state=%#v err=%v", state, err)
	}
	next := now.Add(time.Hour)
	batch := storage.EventSyncBatch{NextSyncAt: &next}
	if errorCode != "" {
		batch.Degraded = true
		batch.ErrorCode = errorCode
	}
	if err := store.ApplyEventSyncPage(t.Context(), *state, batch, true, now); err != nil {
		t.Fatal(err)
	}
	_, statuses, err := store.ListCachedEvents(t.Context(), []string{calendarID}, window.Start, window.End)
	if err != nil || len(statuses) != 1 {
		t.Fatalf("diagnostic statuses=%#v err=%v", statuses, err)
	}
	return statuses[0]
}

func mustNativeTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestNativeAPIListsReadOnlyDataAndWritesOrdinaryEventsWithoutNotifications(t *testing.T) {
	handler, provider, _ := testHandler(t, true)
	w := request(handler, http.MethodGet, "/events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z", "native-token")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var response struct {
		Items    []calendar.EventV2 `json:"items"`
		Complete bool               `json:"complete"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !response.Complete || len(response.Items) != 1 || response.Items[0].Title != "Planning" {
		t.Fatalf("response = %#v, body = %s", response, w.Body.String())
	}
	body := `{"calendar_id":"google:primary","title":"Focus time","description":"Private note","location":"Home","start":{"date_time":"2026-08-29T09:00:00Z","time_zone":"UTC"},"end":{"date_time":"2026-08-29T10:00:00Z","time_zone":"UTC"},"all_day":false}`
	if got := request(handler, http.MethodPost, "/events", "native-token", body).Code; got != http.StatusCreated {
		t.Fatalf("create status = %d", got)
	}
	if provider.createRequest.Notifications != calendar.NotificationsNone || provider.createRequest.Event.Title != "Focus time" {
		t.Fatalf("create request = %#v", provider.createRequest)
	}
	update := `{"calendar_id":"google:primary","title":"Updated focus time","description":"","location":"Desk","start":{"date_time":"2026-08-29T10:00:00Z","time_zone":"UTC"},"end":{"date_time":"2026-08-29T11:00:00Z","time_zone":"UTC"},"all_day":false,"expected_etag":"created-etag"}`
	if got := request(handler, http.MethodPatch, "/events/google:primary/created", "native-token", update).Code; got != http.StatusOK {
		t.Fatalf("update status = %d", got)
	}
	if provider.updateRequest.Notifications != calendar.NotificationsNone || provider.updateRequest.Scope != calendar.ScopeSingle || provider.updateRequest.ExpectedETag != "created-etag" {
		t.Fatalf("update request = %#v", provider.updateRequest)
	}
	conflict := `{"calendar_id":"google:primary","title":"Updated focus time","description":"","location":"Desk","start":{"date_time":"2026-08-29T10:00:00Z","time_zone":"UTC"},"end":{"date_time":"2026-08-29T11:00:00Z","time_zone":"UTC"},"all_day":false,"expected_etag":"conflict"}`
	if got := request(handler, http.MethodPatch, "/events/google:primary/created", "native-token", conflict).Code; got != http.StatusConflict {
		t.Fatalf("conflict status = %d, want %d", got, http.StatusConflict)
	}
	rateLimited := `{"title":"Updated focus time","expected_etag":"rate-limited"}`
	if got := request(handler, http.MethodPatch, "/events/google:primary/created", "native-token", rateLimited).Code; got != http.StatusTooManyRequests {
		t.Fatalf("rate-limited status = %d, want %d", got, http.StatusTooManyRequests)
	}
}

func TestNativeAPIWritesRequireExplicitOptIn(t *testing.T) {
	handler, _, _ := testHandler(t, false)
	if got := request(handler, http.MethodPost, "/events", "native-token", `{}`).Code; got != http.StatusMethodNotAllowed {
		t.Fatalf("create status = %d, want %d", got, http.StatusMethodNotAllowed)
	}
	if got := request(handler, http.MethodPatch, "/events/google:primary/event-1", "native-token", `{}`).Code; got != http.StatusNotFound {
		t.Fatalf("update status = %d, want %d", got, http.StatusNotFound)
	}
	w := request(handler, http.MethodGet, "/bootstrap", "native-token")
	if w.Code != http.StatusOK {
		t.Fatalf("bootstrap status = %d, body = %s", w.Code, w.Body.String())
	}
	var response struct {
		Calendars []calendarResponse `json:"calendars"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Calendars) != 1 || response.Calendars[0].CanWrite || !response.Calendars[0].ReadOnly {
		t.Fatalf("calendars = %#v", response.Calendars)
	}
}

func TestNativeAPIPatchPreservesOmittedFields(t *testing.T) {
	handler, provider, _ := testHandler(t, true)
	if got := request(handler, http.MethodPatch, "/events/google:primary/event-1", "native-token", `{"title":"Retitled"}`).Code; got != http.StatusOK {
		t.Fatalf("update status = %d", got)
	}
	patch := provider.updateRequest.Patch
	if !patch.Title.Present || patch.Title.Value != "Retitled" {
		t.Fatalf("title patch = %#v", patch.Title)
	}
	if patch.Description.Present || patch.Location.Present || patch.Start.Present || patch.End.Present {
		t.Fatalf("omitted fields must not be patched: %#v", patch)
	}
}

func TestAppleOrdinaryUpdatesUseSeriesScopeWithoutETag(t *testing.T) {
	scope, expectedETag := ordinaryUpdateScope("apple", "existing-etag")
	if scope != calendar.ScopeSeries || expectedETag != "" {
		t.Fatalf("scope = %q, expected_etag = %q", scope, expectedETag)
	}
}

func TestSortEventsByStartUsesInstantsAndPlacesAllDayFirstOnATie(t *testing.T) {
	items := []calendar.EventV2{
		{ID: "later", CalendarID: "google:primary", Start: calendar.EventTime{DateTime: "2026-08-22T09:00:00+02:00", TimeZone: "Europe/Belgrade"}},
		{ID: "earlier", CalendarID: "google:primary", Start: calendar.EventTime{DateTime: "2026-08-22T08:30:00+03:00", TimeZone: "Europe/Moscow"}},
	}
	sortEventsByStart(items)
	if items[0].ID != "earlier" {
		t.Fatalf("first event = %q, want earlier instant", items[0].ID)
	}
	items = []calendar.EventV2{
		{ID: "timed", CalendarID: "google:primary", Start: calendar.EventTime{DateTime: "2026-08-22T00:00:00Z", TimeZone: "UTC"}},
		{ID: "all-day", CalendarID: "google:primary", Start: calendar.EventTime{Date: "2026-08-22"}},
	}
	sortEventsByStart(items)
	if items[0].ID != "all-day" {
		t.Fatalf("first equal-instant event = %q, want all-day", items[0].ID)
	}
}

func TestNativeCachedCoverageUnknownUntilChangedWindowFinishes(t *testing.T) {
	handler, provider, store := testHandler(t, false)
	oldWindow := storage.SyncWindow{Start: mustNativeTime(t, "2026-08-28T00:00:00Z"), End: mustNativeTime(t, "2026-08-29T00:00:00Z")}
	prepareCachedCalendarWithWindow(t, store, "google:primary", oldWindow, "")
	now := time.Now().UTC().Add(time.Second)
	newWindow := storage.SyncWindow{Start: oldWindow.Start.Add(-24 * time.Hour), End: oldWindow.End.Add(24 * time.Hour)}
	if err := store.EnsureCalendarSyncStates(t.Context(), now, newWindow); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"pending", "failed"} {
		if expected == "failed" {
			claim, err := store.ClaimDueCalendarSync(t.Context(), "changed-window-worker", now, now.Add(time.Minute))
			if err != nil || claim == nil {
				t.Fatalf("claim=%#v err=%v", claim, err)
			}
			if err := store.FailCalendarSync(t.Context(), *claim, "transient", now.Add(time.Second), now.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		w := request(handler, http.MethodGet, "/cached-events?start=2026-08-27T00:00:00Z&end=2026-08-28T00:00:00Z&calendar_id=google:primary", "read-only-token")
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d", w.Code)
		}
		var response cachedEventsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if len(response.Sources) != 1 {
			t.Fatalf("sources=%#v", response.Sources)
		}
		source := response.Sources[0]
		if response.Complete || source.Status != expected || source.LastSuccessAt == nil || source.CoverageComplete != nil {
			t.Fatalf("changed window falsely considered synchronized: complete=%t source=%#v", response.Complete, source)
		}
	}
	if provider.listCalls != 0 {
		t.Fatalf("read-only diagnostics invoked provider %d times", provider.listCalls)
	}
}

func TestCachedSelfResponseStatus(t *testing.T) {
	self := func(status string) calendar.AttendeeV2 {
		return calendar.AttendeeV2{PersonV2: calendar.PersonV2{Self: true}, Status: status}
	}
	for _, tt := range []struct {
		name, id, provider, want string
		attendees                []calendar.AttendeeV2
	}{
		{"accepted", "google:primary", "google", "accepted", []calendar.AttendeeV2{self("accepted")}},
		{"declined", "google:primary", "google", "declined", []calendar.AttendeeV2{self("declined")}},
		{"tentative", "google:primary", "", "tentative", []calendar.AttendeeV2{self("tentative")}},
		{"needs action", "google:primary", "google", "needsAction", []calendar.AttendeeV2{self("needsAction")}},
		{"no self", "google:primary", "google", "", []calendar.AttendeeV2{{Status: "declined"}}},
		{"duplicate self", "google:primary", "google", "", []calendar.AttendeeV2{self("declined"), self("accepted")}},
		{"unknown", "google:primary", "google", "", []calendar.AttendeeV2{self("other")}},
		{"empty", "google:primary", "google", "", []calendar.AttendeeV2{self("")}},
		{"microsoft", "microsoft:primary", "microsoft", "", []calendar.AttendeeV2{self("declined")}},
		{"apple", "apple:primary", "apple", "", []calendar.AttendeeV2{self("declined")}},
		{"mismatch", "google:primary", "apple", "", []calendar.AttendeeV2{self("declined")}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := cachedSelfResponseStatus(calendar.EventV2{CalendarID: tt.id, Provider: tt.provider, Attendees: tt.attendees}, true); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCachedEventsSelfResponseProjection(t *testing.T) {
	handler, provider, store := testHandler(t, false)
	prepareCachedCalendar(t, store, "google:primary")
	event := calendar.EventV2{ID: "instance", CalendarID: "google:primary", Provider: "google", Title: "Instance", Status: "confirmed", RecurringEventID: "series", Start: calendar.EventTime{DateTime: "2026-08-28T09:00:00Z", TimeZone: "UTC"}, End: calendar.EventTime{DateTime: "2026-08-28T10:00:00Z", TimeZone: "UTC"}, Attendees: []calendar.AttendeeV2{{PersonV2: calendar.PersonV2{Self: true, Email: "secret@example.com"}, Status: "declined"}}}
	path := "/cached-events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z&calendar_id=google:primary"
	if err := store.UpsertCachedEvent(t.Context(), event, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if w := request(handler, http.MethodGet, path, "read-only-token"); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "self_response_status") {
		t.Fatalf("unverified primary: %d %s", w.Code, w.Body.String())
	}
	if err := store.SetGooglePrimaryCalendar(t.Context(), "account", "primary"); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"declined", "accepted", ""} {
		if status == "" {
			event.Attendees = nil
		} else {
			event.Attendees = []calendar.AttendeeV2{{PersonV2: calendar.PersonV2{Self: true, Email: "secret@example.com"}, Status: status}}
		}
		if err := store.UpsertCachedEvent(t.Context(), event, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		w := request(handler, http.MethodGet, path, "read-only-token")
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		var raw struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		if len(raw.Items) != 1 {
			t.Fatalf("items = %#v", raw.Items)
		}
		got, present := raw.Items[0]["self_response_status"]
		if status == "" && present || status != "" && got != status {
			t.Fatalf("status %q: %s", status, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "attendees") || strings.Contains(w.Body.String(), "secret@example.com") {
			t.Fatalf("private data: %s", w.Body.String())
		}
	}
	if err := store.ClearGooglePrimaryCalendars(t.Context(), "account"); err != nil {
		t.Fatal(err)
	}
	event.Attendees = []calendar.AttendeeV2{{PersonV2: calendar.PersonV2{Self: true}, Status: "declined"}}
	if err := store.UpsertCachedEvent(t.Context(), event, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if w := request(handler, http.MethodGet, path, "read-only-token"); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "self_response_status") {
		t.Fatalf("cleared primary: %d %s", w.Code, w.Body.String())
	}
	if provider.listCalls != 0 {
		t.Fatalf("provider called %d times", provider.listCalls)
	}
}

func TestCachedEventsOmitsSharedCalendarResponse(t *testing.T) {
	handler, _, store := testHandler(t, false)
	now := time.Now().UTC()
	if err := store.UpsertCalendar(t.Context(), storage.Calendar{ID: "google:account:shared", ConnectionID: "account", ProviderCalendarID: "shared@example.com", Name: "Shared", CanRead: true, DiscoveredAt: now}); err != nil {
		t.Fatal(err)
	}
	prepareCachedCalendar(t, store, "google:account:shared")
	event := calendar.EventV2{ID: "shared-event", CalendarID: "google:account:shared", Provider: "google", Start: calendar.EventTime{Date: "2026-08-28"}, End: calendar.EventTime{Date: "2026-08-29"}, Attendees: []calendar.AttendeeV2{{PersonV2: calendar.PersonV2{Self: true}, Status: "declined"}}}
	if err := store.UpsertCachedEvent(t.Context(), event, now); err != nil {
		t.Fatal(err)
	}
	w := request(handler, http.MethodGet, "/cached-events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z&calendar_id=google:account:shared", "read-only-token")
	var response cachedEventsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || len(response.Items) != 1 || strings.Contains(w.Body.String(), "self_response_status") {
		t.Fatalf("response = %d %s", w.Code, w.Body.String())
	}
}

func TestCachedEventsDiscoveredGooglePrimary(t *testing.T) {
	handler, _, store := testHandler(t, false)
	now := time.Now().UTC()
	for _, c := range []storage.Calendar{
		{ID: "google:account:owner@example.test", ConnectionID: "account", ProviderCalendarID: "owner@example.test", GooglePrimary: true, Name: "Owner", CanRead: true, DiscoveredAt: now},
		{ID: "google:account:shared@example.test", ConnectionID: "account", ProviderCalendarID: "shared@example.test", Name: "Shared", CanRead: true, DiscoveredAt: now},
	} {
		if err := store.UpsertCalendar(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		if err := store.EnsureCalendarSyncStates(t.Context(), now, storage.SyncWindow{Start: now.AddDate(0, 0, -7), End: now.AddDate(0, 0, 7)}); err != nil {
			t.Fatal(err)
		}
		event := calendar.EventV2{ID: "event", CalendarID: c.ID, Provider: "google", Start: calendar.EventTime{Date: "2026-08-28"}, End: calendar.EventTime{Date: "2026-08-29"}, Attendees: []calendar.AttendeeV2{{PersonV2: calendar.PersonV2{Self: true}, Status: "declined"}}}
		if err := store.UpsertCachedEvent(t.Context(), event, now); err != nil {
			t.Fatal(err)
		}
	}
	w := request(handler, http.MethodGet, "/cached-events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z", "read-only-token")
	var result cachedEventsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, item := range result.Items {
		got[item.CalendarID] = item.SelfResponseStatus
	}
	if w.Code != http.StatusOK || len(got) != 2 || got["google:account:owner@example.test"] != "declined" || got["google:account:shared@example.test"] != "" {
		t.Fatalf("response: %s", w.Body.String())
	}
}

func TestCachedEventsDisabledSourceIsNeutralAndPrivate(t *testing.T) {
	handler, _, store := testHandler(t, false)
	prepareCachedCalendar(t, store, "google:primary")
	event := calendar.EventV2{ID: "event", CalendarID: "google:primary", Provider: "google", Title: "must not be exposed", Start: calendar.EventTime{Date: "2026-08-28"}, End: calendar.EventTime{Date: "2026-08-29"}}
	if err := store.UpsertCachedEvent(t.Context(), event, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := store.SetCalendarEnabled(t.Context(), "google:primary", false, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	path := "/cached-events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z&calendar_id=google:primary"
	w := request(handler, http.MethodGet, path, "read-only-token")
	var result cachedEventsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || !result.Complete || len(result.Items) != 0 || len(result.Sources) != 1 || result.Sources[0].Status != "disabled" || result.Sources[0].Stale {
		t.Fatalf("response=%s", w.Body.String())
	}
	if result.Sources[0].LastSuccessAt != nil || result.Sources[0].NextSyncAt != nil || result.Sources[0].CoverageComplete != nil {
		t.Fatalf("disabled metadata=%#v", result.Sources[0])
	}
	if got := request(handler, http.MethodGet, path+"&calendar_id=google:unknown", "read-only-token").Code; got != http.StatusForbidden {
		t.Fatalf("unknown id status=%d", got)
	}
	if err := store.SetCalendarEnabled(t.Context(), "google:primary", true, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	w = request(handler, http.MethodGet, path, "read-only-token")
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Complete || len(result.Sources) != 1 || result.Sources[0].Status != "pending" {
		t.Fatalf("reenabled response=%s", w.Body.String())
	}
}

type cachedReadHook struct {
	*storage.Store
	beforeRead func(context.Context) error
}

func (r cachedReadHook) ListVisibleCachedEvents(ctx context.Context, ids []string, start, end time.Time) ([]calendar.EventV2, []storage.CachedSourceStatus, error) {
	if err := r.beforeRead(ctx); err != nil {
		return nil, nil, err
	}
	return r.Store.ListVisibleCachedEvents(ctx, ids, start, end)
}

func TestCachedEventsUsesPrimaryFlagFromValidatedProjection(t *testing.T) {
	_, provider, store := testHandler(t, false)
	ctx := t.Context()
	now := time.Now().UTC()
	const id = "google:account:owner@example.test"
	err := store.UpsertCalendar(ctx, storage.Calendar{
		ID: id, ConnectionID: "account", ProviderCalendarID: "owner@example.test",
		Name: "Previously primary", GooglePrimary: true, CanRead: true, DiscoveredAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureCalendarSyncStates(ctx, now, storage.SyncWindow{Start: now.AddDate(0, 0, -7), End: now.AddDate(0, 0, 7)}); err != nil {
		t.Fatal(err)
	}
	event := calendar.EventV2{
		ID: "event", CalendarID: id, Provider: "google",
		Start: calendar.EventTime{Date: "2026-08-28"}, End: calendar.EventTime{Date: "2026-08-29"},
		Attendees: []calendar.AttendeeV2{{PersonV2: calendar.PersonV2{Self: true}, Status: "declined"}},
	}
	if err := store.UpsertCachedEvent(ctx, event, now); err != nil {
		t.Fatal(err)
	}
	app := application.New(calendar.NewRegistry([]calendar.Provider{provider}), application.WithEventReadModel(cachedReadHook{
		Store: store,
		beforeRead: func(ctx context.Context) error {
			return store.ClearGooglePrimaryCalendars(ctx, "account")
		},
	}))
	handler := New(Config{CachedEventsApp: app, Store: store, ReadOnlyToken: "read-only-token"}).Handler()
	w := request(handler, http.MethodGet, "/cached-events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z&calendar_id="+id, "read-only-token")
	var response cachedEventsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || len(response.Items) != 1 || response.Items[0].CalendarID != id || strings.Contains(w.Body.String(), "self_response_status") {
		t.Fatalf("response: %d %s", w.Code, w.Body.String())
	}
}

func TestListedEventUsesVerifiedAccountResponse(t *testing.T) {
	handler, provider, store := testHandler(t, true)
	path := "/events?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z"
	self := calendar.AttendeeV2{PersonV2: calendar.PersonV2{Self: true}, Status: "declined"}
	other := calendar.AttendeeV2{Status: "declined"}
	check := func(want string, guests ...calendar.AttendeeV2) {
		t.Helper()
		provider.attendees = guests
		w := request(handler, http.MethodGet, path, "native-token")
		var response struct {
			Items []struct {
				calendar.EventV2
				Response *string `json:"self_response_status"`
			} `json:"items"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil || len(response.Items) != 1 {
			t.Fatalf("unexpected response: %s", w.Body.String())
		}
		e := response.Items[0]
		if e.Title != "Planning" || len(e.Attendees) != len(guests) || (want == "" && e.Response != nil) || (want != "" && (e.Response == nil || *e.Response != want)) {
			t.Fatalf("expected %q, got %s", want, w.Body.String())
		}
	}
	check("", self)
	if err := store.SetGooglePrimaryCalendar(t.Context(), "account", "primary"); err != nil {
		t.Fatal(err)
	}
	check("", other)
	check("", self, self)
	check("")
	for _, status := range []string{"accepted", "declined", "tentative", "needsAction"} {
		self.Status = status
		check(status, other, self)
	}
	self.Status = "unrecognized"
	check("", self)
}

func TestAgendaProjection(t *testing.T) {
	handler, p, store := testHandler(t, true)
	const path = "/agenda?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z"
	get := func(url string, want int) string {
		t.Helper()
		w := request(handler, "GET", url, "native-token")
		if w.Code != want {
			t.Fatalf("%s: %d %s", url, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if request(handler, "GET", path, "read-only-token").Code != 401 {
		t.Fatal("wrong token accepted")
	}
	get(path+"&calendar_id=unknown", 403)
	get(path+"&view=other", 400)
	if !strings.Contains(get(path, 200), `"complete":false`) {
		t.Fatal("unwarmed source complete")
	}
	prepareCachedCalendarWithWindow(t, store, "google:primary", storage.SyncWindow{Start: time.Date(2026, 8, 27, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)}, "")
	event := calendar.EventV2{ID: "timed", CalendarID: "google:primary", Provider: "google", Title: "Planning", Description: "details", ETag: "revision", Start: calendar.EventTime{TimeZone: "UTC", DateTime: "2026-08-28T09:00:00Z"}, End: calendar.EventTime{TimeZone: "UTC", DateTime: "2026-08-28T10:00:00Z"}}
	if err := store.UpsertCachedEvent(t.Context(), event, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	full := get(path, 200)
	summary := get(path+"&view=summary", 200)
	if !strings.Contains(full, "details") || !strings.Contains(full, "revision") || strings.Contains(full, `"complete":false`) || !strings.Contains(summary, "google:timed") || strings.Contains(summary, "details") || strings.Contains(summary, "revision") {
		t.Fatalf("full=%s summary=%s", full, summary)
	}
	if !strings.Contains(get(strings.Replace(path, "08-29", "09-03", 1), 200), `"complete":false`) {
		t.Fatal("uncovered range complete")
	}
	if err := store.SetCalendarEnabled(t.Context(), "google:primary", false, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	get(path+"&calendar_id=google:primary", 403)
	if p.listCalls+p.calendarCalls != 0 {
		t.Fatal("provider called")
	}
}

func TestSharedNativeRoutes(t *testing.T) {
	h, p, db := testHandler(t, true)
	ctx := t.Context()
	const id = "google:primary"
	if err := db.ConfigurePublications("shared", true); err != nil {
		t.Fatal(err)
	}
	prepareCachedCalendarWithWindow(t, db, id, storage.SyncWindow{Start: time.Date(2026, 8, 27, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)}, "")
	in, err := db.PreparePublication(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	in.Events = []calendar.EventV2{{ID: "e", Title: "Snapshot", Start: calendar.EventTime{Date: "2026-08-28"}, End: calendar.EventTime{Date: "2026-08-29"}}}
	if err = db.PublishCalendar(ctx, in, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"/agenda", "/cached-events", "/events"} {
		token := "native-token"
		if route == "/cached-events" {
			token = "read-only-token"
		}
		w := request(h, "GET", route+"?start=2026-08-28T00:00:00Z&end=2026-08-29T00:00:00Z&calendar_id=google:primary", token)
		body := w.Body.String()
		if w.Code != 200 || !strings.Contains(body, "Snapshot") || !strings.Contains(body, `"complete":true`) || route != "/cached-events" && (!strings.Contains(body, "valid_until") || !strings.Contains(body, "revision")) {
			t.Fatalf("%s %d %s", route, w.Code, body)
		}
	}
	if p.listCalls+p.calendarCalls != 0 {
		t.Fatal("unexpected provider call")
	}
}

func TestInvitationRequiresWriteToken(t *testing.T) {
	handler, _, _ := testHandler(t, true)
	if got := request(handler, http.MethodPost, "/events/respond", "read-only-token", "{}").Code; got != http.StatusUnauthorized {
		t.Fatal(got)
	}
	if got := request(handler, http.MethodPost, "/events/respond", "native-token", "{}").Code; got != http.StatusBadRequest {
		t.Fatal(got)
	}
}
