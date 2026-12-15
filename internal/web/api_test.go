package web

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"calendar-mcp/internal/application"
	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/connections"
	"calendar-mcp/internal/credentials"
	"calendar-mcp/internal/storage"
	"calendar-mcp/internal/syncengine"
)

func TestSafeRunSummaryShowsOnlyBoundedStandaloneWarning(t *testing.T) {
	for _, tt := range []struct {
		name string
		run  storage.Run
		want string
	}{
		{"combined legacy preview", storage.Run{Outcome: "succeeded", WarningCount: 1, ErrorSummary: syncengine.LegacyIncompleteParticipantsWarning + " " + syncengine.SourceOnlyPreviewWarning}, syncengine.IncompleteParticipantsWarning + " " + syncengine.SourceOnlyPreviewWarning},
		{"preview without warning count", storage.Run{Outcome: "succeeded", ErrorSummary: syncengine.SourceOnlyPreviewWarning}, syncengine.SourceOnlyPreviewWarning},
		{"successful preview with stale error code", storage.Run{Outcome: "succeeded", ErrorCode: "sync_failed", ErrorSummary: syncengine.SourceOnlyPreviewWarning}, syncengine.SourceOnlyPreviewWarning},
		{"injected suffix", storage.Run{Outcome: "succeeded", ErrorSummary: syncengine.SourceOnlyPreviewWarning + " secret"}, "Run completed; some details are unavailable."},
		{"standalone", storage.Run{Outcome: "succeeded", WarningCount: 1, ErrorSummary: syncengine.DetachedSeriesWarning}, syncengine.DetachedSeriesWarning},
		{"cancellation and missing mapping", storage.Run{Outcome: "succeeded", WarningCount: 2, ErrorSummary: syncengine.UnresolvedCancellationsWarning + " " + syncengine.MissingMappingsWarning}, syncengine.UnresolvedCancellationsWarning + " " + syncengine.MissingMappingsWarning},
		{"missing mapping and refused event", storage.Run{Outcome: "succeeded", WarningCount: 2, ErrorSummary: syncengine.MissingMappingsWarning + " " + syncengine.RefusedTargetEventsWarning}, syncengine.MissingMappingsWarning + " " + syncengine.RefusedTargetEventsWarning},
		{"untrusted summary", storage.Run{Outcome: "succeeded", WarningCount: 1, ErrorSummary: "provider payload secret"}, "Run completed; some details are unavailable."},
		{"failed run", storage.Run{Outcome: "failed", ErrorSummary: syncengine.DetachedSeriesWarning}, "Run failed; inspect server logs for details."},
		{"known failure", storage.Run{Outcome: "failed", ErrorCode: "sync_missing_series_mapping", ErrorSummary: "private-title token=secret"}, "A recurring event exception has no matching series in the sync mapping."},
		{"unknown failure", storage.Run{Outcome: "failed", ErrorCode: "private-token", ErrorSummary: "private-title"}, "Run failed; inspect server logs for details."},
		{"failure without stored details", storage.Run{Outcome: "failed"}, "Run failed; inspect server logs for details."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := safeRunSummary(tt.run); got != tt.want {
				t.Fatalf("summary = %q, want %q", got, tt.want)
			}
		})
	}
}

type uiAPIProvider struct {
	name               string
	capabilities       calendar.CalendarCapabilities
	events             []calendar.EventV2
	lastCreate         calendar.CreateEventRequestV2
	lastUpdate         calendar.UpdateEventRequestV2
	lastDelete         calendar.DeleteEventRequestV2
	lastGet            calendar.EventRef
	createCalls        int
	updateCalls        int
	deleteCalls        int
	listCalls          []calendar.ListEventsRequestV2
	pages              map[string]calendar.Page[calendar.EventV2]
	listErrors         map[string]error
	nextPageToken      string
	paginateUntilLimit bool
}

func (p *uiAPIProvider) Name() string { return p.name }
func (p *uiAPIProvider) ListCalendars(context.Context) ([]calendar.Calendar, error) {
	return []calendar.Calendar{{ID: "primary", Name: "Primary"}}, nil
}
func (p *uiAPIProvider) GetEvents(context.Context, string, time.Time, time.Time) ([]calendar.Event, error) {
	return nil, nil
}
func (p *uiAPIProvider) CreateEvent(context.Context, string, calendar.EventCreate) (*calendar.Event, error) {
	return nil, errors.New("legacy API must not be used")
}
func (p *uiAPIProvider) UpdateEvent(context.Context, string, string, calendar.EventUpdate) (*calendar.Event, error) {
	return nil, errors.New("legacy API must not be used")
}
func (p *uiAPIProvider) DeleteEvent(context.Context, string, string) error {
	return errors.New("legacy API must not be used")
}
func (p *uiAPIProvider) Capabilities(context.Context, string) (calendar.CalendarCapabilities, error) {
	return p.capabilities, nil
}
func (p *uiAPIProvider) ListEventsV2(_ context.Context, request calendar.ListEventsRequestV2) (calendar.Page[calendar.EventV2], error) {
	p.listCalls = append(p.listCalls, request)
	key := uiPageKey(request)
	if err, ok := p.listErrors[key]; ok {
		return calendar.Page[calendar.EventV2]{}, err
	}
	if page, ok := p.pages[key]; ok {
		return page, nil
	}
	if request.CalendarID == "broken" {
		return calendar.Page[calendar.EventV2]{}, errors.New("provider credential-token-should-not-leak failed")
	}
	nextPageToken := p.nextPageToken
	if p.paginateUntilLimit {
		nextPageToken = strings.Repeat("n", len(p.listCalls))
	}
	return calendar.Page[calendar.EventV2]{Items: append([]calendar.EventV2(nil), p.events...), NextPageToken: nextPageToken, Complete: true}, nil
}
func (p *uiAPIProvider) GetEventV2(_ context.Context, ref calendar.EventRef) (*calendar.EventV2, error) {
	p.lastGet = ref
	if len(p.events) == 0 {
		return nil, calendar.NewAPIError(calendar.ErrorNotFound, "not found")
	}
	event := p.events[0]
	event.ID = ref.EventID
	return &event, nil
}
func (p *uiAPIProvider) CreateEventV2(_ context.Context, request calendar.CreateEventRequestV2) (*calendar.EventV2, error) {
	p.createCalls++
	p.lastCreate = request
	return &calendar.EventV2{ID: "created", CalendarID: request.CalendarID, Title: request.Event.Title, Start: request.Event.Start, End: request.Event.End}, nil
}
func (p *uiAPIProvider) UpdateEventV2(_ context.Context, request calendar.UpdateEventRequestV2) (*calendar.OperationResult, error) {
	p.updateCalls++
	p.lastUpdate = request
	return &calendar.OperationResult{Status: "completed"}, nil
}
func (p *uiAPIProvider) DeleteEventV2(_ context.Context, request calendar.DeleteEventRequestV2) (*calendar.OperationResult, error) {
	p.deleteCalls++
	p.lastDelete = request
	return &calendar.OperationResult{Status: "completed"}, nil
}

func uiPageKey(request calendar.ListEventsRequestV2) string {
	return request.CalendarID + "\x00" + request.PageToken
}

func newUIAPIHandler(t *testing.T, cfg Config, provider *uiAPIProvider) http.Handler {
	handler, _ := newUIAPIHandlerWithStore(t, cfg, provider)
	return handler
}

func newUIAPIHandlerWithStore(t *testing.T, cfg Config, provider *uiAPIProvider) (http.Handler, *storage.Store) {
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
	now := time.Date(2026, 8, 21, 9, 0, 0, 0, time.UTC)
	if err := store.CreateConnection(ctx, storage.Connection{ID: "account", Provider: provider.name, AccountFingerprint: "account", DisplayName: "Personal account", Status: "connected", EncryptedCredentials: []byte("credential-secret"), CredentialVersion: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertCalendar(ctx, storage.Calendar{ID: provider.name + ":primary", ConnectionID: "account", ProviderCalendarID: "primary", Name: "Primary", Timezone: "Europe/Belgrade", CanRead: true, CanWrite: true, SupportsRecurrence: true, DiscoveredAt: now}); err != nil {
		t.Fatal(err)
	}
	cipher, err := credentials.NewCipher(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	registry := calendar.NewRegistry([]calendar.Provider{provider})
	cfg.ApplicationService = application.New(registry)
	if cfg.PublicURL == "" {
		cfg.PublicURL = "https://calendar.example"
	}
	if cfg.AppleCalDAVURL == "" {
		cfg.AppleCalDAVURL = "https://caldav.icloud.com"
	}
	server, err := New(store, connections.New(store, cipher), nil, func(context.Context) ([]calendar.Provider, error) { return []calendar.Provider{provider}, nil }, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return server.Handler(), store
}

func uiProvider() *uiAPIProvider {
	return &uiAPIProvider{name: "google", capabilities: calendar.CalendarCapabilities{
		Operations:           calendar.OperationCapabilities{List: true, Get: true, Create: true, Update: true, Delete: true},
		MutationScopes:       []calendar.MutationScope{calendar.ScopeSingle, calendar.ScopeSeries, calendar.ScopeFollowing},
		NotificationPolicies: []calendar.NotificationPolicy{calendar.NotificationsNone},
	}}
}

func TestUIAPIBootstrapIsProtectedSafeAndFlat(t *testing.T) {
	provider := uiProvider()
	handler := newUIAPIHandler(t, Config{TrustForwardAuth: true, MCPAPIKey: "primary-secret", LegacyAPIKeyConfigured: true}, provider)

	unauthenticated := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticated, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://calendar.example/api/ui/bootstrap", nil))
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", unauthenticated.Code)
	}
	if !strings.Contains(unauthenticated.Body.String(), `"code":"permission_denied"`) {
		t.Fatalf("unauthenticated response = %s", unauthenticated.Body.String())
	}
	var sessionError struct {
		Error uiError `json:"error"`
	}
	if err := json.Unmarshal(unauthenticated.Body.Bytes(), &sessionError); err != nil {
		t.Fatal(err)
	}
	if sessionError.Error.Origin != uiErrorOriginApplication {
		t.Fatalf("session error origin = %q, want %q", sessionError.Error.Origin, uiErrorOriginApplication)
	}

	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://calendar.example/api/ui/bootstrap", nil)
	request.Header.Set("X-authentik-username", "alexey")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("bootstrap status = %d: %s", response.Code, response.Body.String())
	}
	for _, secret := range []string{"primary-secret", "credential-secret"} {
		if strings.Contains(response.Body.String(), secret) {
			t.Fatalf("bootstrap leaks %q", secret)
		}
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"csrf_token", "calendars", "capabilities", "connections", "rules", "runs", "settings", "mcp_endpoint", "legacy_api_key_configured"} {
		if _, ok := payload[key]; !ok {
			t.Fatalf("bootstrap lacks top-level %q: %s", key, response.Body.String())
		}
	}
	if _, ok := payload["control_plane"]; ok {
		t.Fatal("bootstrap should remain flat")
	}
	cookies := response.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure {
		t.Fatalf("csrf cookie = %#v, want Secure cookie for HTTPS public URL", cookies)
	}
	assertNoStoreHeaders(t, response)
}

func TestDiagnosticsQuarantineRequiresOperatorAndSchedulesOneObject(t *testing.T) {
	provider := uiProvider()
	handler, store := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true, RawArtifactOperators: []string{"operator"}}, provider)
	now := time.Now().UTC()
	if err := store.EnsureCalendarSyncStates(t.Context(), now, storage.SyncWindow{Start: now.AddDate(0, 0, -7), End: now.AddDate(0, 0, 7)}); err != nil {
		t.Fatal(err)
	}
	state, err := store.ClaimDueCalendarSync(t.Context(), "test-worker", now, now.Add(time.Minute))
	if err != nil || state == nil {
		t.Fatalf("claim state = %#v, %v", state, err)
	}
	next := now.Add(time.Hour)
	if err := store.ApplyEventSyncPage(t.Context(), *state, storage.EventSyncBatch{Warnings: []storage.EventSyncWarning{{ObjectID: "broken.ics", ETag: "etag", ErrorCode: "protocol"}, {ObjectID: "corrected.ics", ETag: "before", ErrorCode: "protocol"}}, NextSyncAt: &next}, false, now); err != nil {
		t.Fatal(err)
	}

	denied := httptest.NewRecorder()
	deniedRequest := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://calendar.example/api/ui/diagnostics/quarantine", nil)
	deniedRequest.Header.Set("X-authentik-username", "alexey")
	handler.ServeHTTP(denied, deniedRequest)
	if denied.Code != http.StatusNotFound {
		t.Fatalf("non-operator status = %d", denied.Code)
	}

	list := httptest.NewRecorder()
	listRequest := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://calendar.example/api/ui/diagnostics/quarantine?limit=1", nil)
	listRequest.Header.Set("X-authentik-username", "operator")
	handler.ServeHTTP(list, listRequest)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `"object_id":"broken.ics"`) || !strings.Contains(list.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("operator diagnostics = %d %s cache=%q", list.Code, list.Body.String(), list.Header().Get("Cache-Control"))
	}
	detail := httptest.NewRecorder()
	detailRequest := newUIJSONRequest(t, http.MethodPost, "https://calendar.example/api/ui/diagnostics/quarantine/detail", `{"calendar_id":"google:primary","object_id":"broken.ics"}`, "token")
	detailRequest.Header.Set("X-authentik-username", "operator")
	handler.ServeHTTP(detail, detailRequest)
	if detail.Code != http.StatusOK || !strings.Contains(detail.Body.String(), `"object_id":"broken.ics"`) {
		t.Fatalf("operator diagnostic detail = %d %s", detail.Code, detail.Body.String())
	}
	if err := store.ApplyEventSyncObjectRepair(t.Context(), *state, storage.EventSyncRepairBatch{ObjectID: "corrected.ics", ETag: "repaired", Outcome: calendar.EventSyncObjectProviderCorrected, Upserts: []storage.CachedEventUpsert{{SourceObjectID: "corrected.ics", Event: calendar.EventV2{ID: "corrected", Provider: "google", Start: calendar.EventTime{Date: "2026-08-21"}, End: calendar.EventTime{Date: "2026-08-22"}}}}}, now); err != nil {
		t.Fatal(err)
	}
	corrections := httptest.NewRecorder()
	correctionsRequest := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://calendar.example/api/ui/diagnostics/corrections", nil)
	correctionsRequest.Header.Set("X-authentik-username", "operator")
	handler.ServeHTTP(corrections, correctionsRequest)
	if corrections.Code != http.StatusOK || !strings.Contains(corrections.Body.String(), `"object_id":"corrected.ics"`) || !strings.Contains(corrections.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("provider corrections = %d %s cache=%q", corrections.Code, corrections.Body.String(), corrections.Header().Get("Cache-Control"))
	}

	repair := httptest.NewRecorder()
	repairRequest := newUIJSONRequest(t, http.MethodPost, "https://calendar.example/api/ui/diagnostics/quarantine/repair", `{"calendar_id":"google:primary","object_id":"broken.ics","expected_etag":"etag"}`, "token")
	repairRequest.Header.Set("X-authentik-username", "operator")
	handler.ServeHTTP(repair, repairRequest)
	if repair.Code != http.StatusOK || !strings.Contains(repair.Body.String(), `"status":"already_queued"`) {
		t.Fatalf("repair status = %d: %s", repair.Code, repair.Body.String())
	}
}

func TestUIAPIBootstrapOmitsCalendarsFromInactiveConnections(t *testing.T) {
	provider := uiProvider()
	handler, store := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true}, provider)
	now := time.Date(2026, 8, 21, 9, 0, 0, 0, time.UTC)
	if err := store.CreateConnection(t.Context(), storage.Connection{
		ID: "pending-account", Provider: "google", DisplayName: "Pending account", Status: "pending",
		EncryptedCredentials: []byte("pending-credential"), CredentialVersion: 1, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertCalendar(t.Context(), storage.Calendar{
		ID: "google:pending-account:stale", ConnectionID: "pending-account", ProviderCalendarID: "stale",
		Name: "Stale", CanRead: true, CanWrite: true, DiscoveredAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://calendar.example/api/ui/bootstrap", nil)
	request.Header.Set("X-authentik-username", "alexey")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("bootstrap status = %d: %s", response.Code, response.Body.String())
	}
	var payload struct {
		Calendars []uiCalendar `json:"calendars"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Calendars) != 1 || payload.Calendars[0].ID != "google:primary" {
		t.Fatalf("bootstrap calendars = %#v, want only the connected calendar", payload.Calendars)
	}
}

func TestUIAPIEventMutationsRequireJSONCSRFAndForceNone(t *testing.T) {
	provider := uiProvider()
	handler := newUIAPIHandler(t, Config{TrustForwardAuth: true}, provider)
	body := `{"calendar_id":"google:primary","title":"Synthetic","start":{"date_time":"2026-08-22T09:00:00+02:00","time_zone":"Europe/Belgrade"},"end":{"date_time":"2026-08-22T10:00:00+02:00","time_zone":"Europe/Belgrade"}}`

	missingCSRF := newUIJSONRequest(t, http.MethodPost, "https://calendar.example/api/ui/events", body, "")
	missingResponse := httptest.NewRecorder()
	handler.ServeHTTP(missingResponse, missingCSRF)
	if missingResponse.Code != http.StatusForbidden {
		t.Fatalf("missing csrf status = %d", missingResponse.Code)
	}
	evilOrigin := newUIJSONRequest(t, http.MethodPost, "https://calendar.example/api/ui/events", body, "token")
	evilOrigin.Header.Set("Origin", "https://evil.example")
	evilOriginResponse := httptest.NewRecorder()
	handler.ServeHTTP(evilOriginResponse, evilOrigin)
	if evilOriginResponse.Code != http.StatusForbidden {
		t.Fatalf("evil origin status = %d", evilOriginResponse.Code)
	}

	unsafe := newUIJSONRequest(t, http.MethodPost, "https://calendar.example/api/ui/events", strings.Replace(body, `"title":"Synthetic",`, `"title":"Synthetic","attendees":[{"email":"guest@example.com"}],`, 1), "token")
	unsafeResponse := httptest.NewRecorder()
	handler.ServeHTTP(unsafeResponse, unsafe)
	if unsafeResponse.Code != http.StatusBadRequest || !strings.Contains(unsafeResponse.Body.String(), `"code":"invalid_argument"`) {
		t.Fatalf("unsafe response = %d %s", unsafeResponse.Code, unsafeResponse.Body.String())
	}
	if provider.createCalls != 0 {
		t.Fatal("unsafe mutation reached provider")
	}

	valid := newUIJSONRequest(t, http.MethodPost, "https://calendar.example/api/ui/events", body, "token")
	validResponse := httptest.NewRecorder()
	handler.ServeHTTP(validResponse, valid)
	if validResponse.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", validResponse.Code, validResponse.Body.String())
	}
	if provider.lastCreate.Notifications != calendar.NotificationsNone {
		t.Fatalf("notification policy = %q", provider.lastCreate.Notifications)
	}
	if strings.Contains(validResponse.Body.String(), "notification_policy") {
		t.Fatalf("browser response exposes notification policy: %s", validResponse.Body.String())
	}

	patch := newUIJSONRequest(t, http.MethodPatch, "https://calendar.example/api/ui/event?calendar_id=google%3Aprimary&event_id=google%3Aevent-1", `{"scope":"single","expected_etag":"etag-1","title":"Changed"}`, "token")
	patchResponse := httptest.NewRecorder()
	handler.ServeHTTP(patchResponse, patch)
	if patchResponse.Code != http.StatusOK {
		t.Fatalf("patch status = %d: %s", patchResponse.Code, patchResponse.Body.String())
	}
	if provider.lastUpdate.Notifications != calendar.NotificationsNone || provider.lastUpdate.Scope != calendar.ScopeSingle || provider.lastUpdate.ExpectedETag != "etag-1" || !provider.lastUpdate.Patch.Title.Present {
		t.Fatalf("update request = %#v", provider.lastUpdate)
	}

	deleteRequest := newUIJSONRequest(t, http.MethodDelete, "https://calendar.example/api/ui/event?calendar_id=google%3Aprimary&event_id=google%3Aevent-1", `{"scope":"series","expected_etag":"etag-2"}`, "token")
	deleteResponse := httptest.NewRecorder()
	handler.ServeHTTP(deleteResponse, deleteRequest)
	if deleteResponse.Code != http.StatusOK {
		t.Fatalf("delete status = %d: %s", deleteResponse.Code, deleteResponse.Body.String())
	}
	if provider.lastDelete.Notifications != calendar.NotificationsNone || provider.lastDelete.Scope != calendar.ScopeSeries || provider.lastDelete.ExpectedETag != "etag-2" {
		t.Fatalf("delete request = %#v", provider.lastDelete)
	}
}

func TestUIAPIRejectsMalformedOptionalMutationStrings(t *testing.T) {
	provider := uiProvider()
	handler := newUIAPIHandler(t, Config{TrustForwardAuth: true}, provider)
	for name, body := range map[string]string{
		"scope":         `{"scope":123,"title":"Changed"}`,
		"expected etag": `{"scope":"single","expected_etag":123,"title":"Changed"}`,
		"operation ID":  `{"scope":"single","operation_id":123,"title":"Changed"}`,
	} {
		t.Run(name, func(t *testing.T) {
			request := newUIJSONRequest(t, http.MethodPatch, "https://calendar.example/api/ui/event?calendar_id=google%3Aprimary&event_id=google%3Aevent-1", body, "token")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status = %d: %s", response.Code, response.Body.String())
			}
		})
	}
	if provider.updateCalls != 0 {
		t.Fatalf("malformed mutation reached provider %d times", provider.updateCalls)
	}
}

func TestUIAPICreatePreservesTimedAndAllDayEventTimes(t *testing.T) {
	provider := uiProvider()
	handler := newUIAPIHandler(t, Config{TrustForwardAuth: true}, provider)
	for name, input := range map[string]struct {
		body, wantStart, wantEnd string
	}{
		"timed": {
			body:      `{"calendar_id":"google:primary","title":"Timed","start":{"date_time":"2026-08-22T09:00:00+02:00","time_zone":"Europe/Belgrade"},"end":{"date_time":"2026-08-22T10:00:00+02:00","time_zone":"Europe/Belgrade"}}`,
			wantStart: "2026-08-22T09:00:00+02:00", wantEnd: "2026-08-22T10:00:00+02:00",
		},
		"all day": {
			body:      `{"calendar_id":"google:primary","title":"All day","start":{"date":"2026-08-22"},"end":{"date":"2026-08-23"}}`,
			wantStart: "2026-08-22", wantEnd: "2026-08-23",
		},
	} {
		t.Run(name, func(t *testing.T) {
			request := newUIJSONRequest(t, http.MethodPost, "https://calendar.example/api/ui/events", input.body, "token")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusCreated {
				t.Fatalf("status = %d: %s", response.Code, response.Body.String())
			}
			if got := provider.lastCreate.Event.Start.Date + provider.lastCreate.Event.Start.DateTime; got != input.wantStart {
				t.Fatalf("start = %q, want %q", got, input.wantStart)
			}
			if got := provider.lastCreate.Event.End.Date + provider.lastCreate.Event.End.DateTime; got != input.wantEnd {
				t.Fatalf("end = %q, want %q", got, input.wantEnd)
			}
		})
	}
}

func TestUIAPIRejectsOversizedJSONBody(t *testing.T) {
	provider := uiProvider()
	handler := newUIAPIHandler(t, Config{TrustForwardAuth: true}, provider)
	body := `{"calendar_id":"google:primary","title":"` + strings.Repeat("a", maxUIRequestBodyBytes) + `","start":{"date":"2026-08-22"},"end":{"date":"2026-08-23"}}`
	request := newUIJSONRequest(t, http.MethodPost, "https://calendar.example/api/ui/events", body, "token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	if provider.createCalls != 0 {
		t.Fatal("oversized request reached provider")
	}
}

func TestUIAPIEventRoutesAreSafeAndSupportPartialSources(t *testing.T) {
	provider := uiProvider()
	provider.events = []calendar.EventV2{{ID: "event-1", CalendarID: "primary", Title: "Private", Start: calendar.EventTime{DateTime: "2026-08-22T09:00:00Z", TimeZone: "UTC"}, End: calendar.EventTime{DateTime: "2026-08-22T10:00:00Z", TimeZone: "UTC"}, Attendees: []calendar.AttendeeV2{{PersonV2: calendar.PersonV2{Email: "guest-secret@example.com"}}}, Reminders: &calendar.ReminderSettings{UseDefault: true}}}
	handler := newUIAPIHandler(t, Config{TrustForwardAuth: true}, provider)

	get := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://calendar.example/api/ui/event?calendar_id=google%3Aprimary&event_id=google%3Aevent-1", nil)
	get.Header.Set("X-authentik-username", "alexey")
	getResponse := httptest.NewRecorder()
	handler.ServeHTTP(getResponse, get)
	if getResponse.Code != http.StatusOK {
		t.Fatalf("get status = %d: %s", getResponse.Code, getResponse.Body.String())
	}
	if provider.lastGet.CalendarID != "primary" || provider.lastGet.EventID != "event-1" {
		t.Fatalf("parsed ref = %#v", provider.lastGet)
	}
	for _, forbidden := range []string{"attendees", "guest-secret@example.com", "reminders"} {
		if strings.Contains(getResponse.Body.String(), forbidden) {
			t.Fatalf("event response leaks %q: %s", forbidden, getResponse.Body.String())
		}
	}

	list := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://calendar.example/api/ui/events?start=2026-08-22T00:00:00Z&end=2026-08-23T00:00:00Z&calendar_id=google:primary&calendar_id=google:broken", nil)
	list.Header.Set("X-authentik-username", "alexey")
	listResponse := httptest.NewRecorder()
	handler.ServeHTTP(listResponse, list)
	if listResponse.Code != http.StatusOK {
		t.Fatalf("list status = %d: %s", listResponse.Code, listResponse.Body.String())
	}
	if !strings.Contains(listResponse.Body.String(), `"complete":false`) || !strings.Contains(listResponse.Body.String(), `"calendar_id":"google:broken"`) {
		t.Fatalf("partial response = %s", listResponse.Body.String())
	}
	if strings.Contains(listResponse.Body.String(), "credential-token-should-not-leak") {
		t.Fatalf("partial response leaks provider error: %s", listResponse.Body.String())
	}
	var partial uiEventsResponse
	if err := json.Unmarshal(listResponse.Body.Bytes(), &partial); err != nil {
		t.Fatal(err)
	}
	if len(partial.Items) != 1 || partial.Items[0].ID != "google:event-1" {
		t.Fatalf("partial response dropped healthy event: %#v", partial.Items)
	}
}

func TestUIAPIEventListKeepsEarlierPagesWhenLaterPageFails(t *testing.T) {
	provider := uiProvider()
	provider.pages = map[string]calendar.Page[calendar.EventV2]{
		"primary\x00": {Items: []calendar.EventV2{{ID: "healthy", Title: "Healthy", Start: calendar.EventTime{DateTime: "2026-08-22T09:00:00Z", TimeZone: "UTC"}, End: calendar.EventTime{DateTime: "2026-08-22T10:00:00Z", TimeZone: "UTC"}}}, NextPageToken: "next", Complete: true},
	}
	provider.listErrors = map[string]error{"primary\x00next": errors.New("provider secret must not leak")}
	handler := newUIAPIHandler(t, Config{TrustForwardAuth: true}, provider)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://calendar.example/api/ui/events?start=2026-08-22T00:00:00Z&end=2026-08-23T00:00:00Z&calendar_id=google:primary", nil)
	request.Header.Set("X-authentik-username", "alexey")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	for _, want := range []string{`"id":"google:healthy"`, `"complete":false`, `"provider":"google"`} {
		if !strings.Contains(response.Body.String(), want) {
			t.Fatalf("response lacks %s: %s", want, response.Body.String())
		}
	}
	if strings.Contains(response.Body.String(), "provider secret") {
		t.Fatalf("response leaks provider error: %s", response.Body.String())
	}
}

func TestUIAPIEventListDrainsPagesAndRejectsRepeatedTokens(t *testing.T) {
	t.Run("drains all pages", func(t *testing.T) {
		provider := uiProvider()
		provider.pages = map[string]calendar.Page[calendar.EventV2]{
			"primary\x00":       {Items: []calendar.EventV2{{ID: "first", Start: calendar.EventTime{DateTime: "2026-08-22T09:00:00Z", TimeZone: "UTC"}, End: calendar.EventTime{DateTime: "2026-08-22T10:00:00Z", TimeZone: "UTC"}}}, NextPageToken: "second", Complete: true},
			"primary\x00second": {Items: []calendar.EventV2{{ID: "second", Start: calendar.EventTime{DateTime: "2026-08-22T11:00:00Z", TimeZone: "UTC"}, End: calendar.EventTime{DateTime: "2026-08-22T12:00:00Z", TimeZone: "UTC"}}}, Complete: true},
		}
		response := listUIEventsResponse(t, newUIAPIHandler(t, Config{TrustForwardAuth: true}, provider), "calendar_id=google:primary")
		if !strings.Contains(response, `"id":"google:first"`) || !strings.Contains(response, `"id":"google:second"`) || strings.Contains(response, `"complete":false`) {
			t.Fatalf("drained response = %s", response)
		}
	})

	t.Run("preserves items and reports repeated token", func(t *testing.T) {
		provider := uiProvider()
		provider.pages = map[string]calendar.Page[calendar.EventV2]{
			"primary\x00":       {Items: []calendar.EventV2{{ID: "first", Start: calendar.EventTime{DateTime: "2026-08-22T09:00:00Z", TimeZone: "UTC"}, End: calendar.EventTime{DateTime: "2026-08-22T10:00:00Z", TimeZone: "UTC"}}}, NextPageToken: "repeat", Complete: true},
			"primary\x00repeat": {NextPageToken: "repeat", Complete: true},
		}
		response := listUIEventsResponse(t, newUIAPIHandler(t, Config{TrustForwardAuth: true}, provider), "calendar_id=google:primary")
		if !strings.Contains(response, `"id":"google:first"`) || !strings.Contains(response, `"complete":false`) || strings.Contains(response, "repeated a page token") {
			t.Fatalf("repeated-token response = %s", response)
		}
	})
}

func TestUIAPIEventListStopsAtPageSafetyLimit(t *testing.T) {
	provider := uiProvider()
	provider.paginateUntilLimit = true
	response := listUIEventsResponse(t, newUIAPIHandler(t, Config{TrustForwardAuth: true}, provider), "calendar_id=google:primary")
	if !strings.Contains(response, `"complete":false`) || len(provider.listCalls) != maxUIEventPages || strings.Contains(response, "browser safety limit") {
		t.Fatalf("safety-limit response = %s; calls = %d", response, len(provider.listCalls))
	}
}

func TestUIAPIEventReadModelIsConfigDrivenAndUsesCacheWithoutProviderReads(t *testing.T) {
	t.Setenv("EVENT_READ_MODEL_ENABLED", "true")
	directProvider := uiProvider()
	directProvider.events = []calendar.EventV2{{ID: "provider", Start: calendar.EventTime{Date: "2026-08-22"}, End: calendar.EventTime{Date: "2026-08-23"}}}
	directHandler := newUIAPIHandler(t, Config{TrustForwardAuth: true}, directProvider)
	directResponse := listUIEventsResponse(t, directHandler, "calendar_id=google:primary")
	if len(directProvider.listCalls) != 1 || !strings.Contains(directResponse, `"id":"google:provider"`) {
		t.Fatalf("environment changed web behavior: calls=%d response=%s", len(directProvider.listCalls), directResponse)
	}

	provider := uiProvider()
	enabled := true
	handler, store := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true, EventReadModelEnabled: &enabled, EventReadModelWindow: testEventReadModelWindow()}, provider)
	prepareCachedCalendar(t, store, "google:primary")
	if err := store.UpsertCachedEvent(t.Context(), calendar.EventV2{ID: "cached", CalendarID: "google:primary", Provider: "google", Title: "Cached", Start: calendar.EventTime{DateTime: "2026-08-22T09:00:00Z", TimeZone: "UTC"}, End: calendar.EventTime{DateTime: "2026-08-22T10:00:00Z", TimeZone: "UTC"}}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	response := listUIEventsResponse(t, handler, "calendar_id=google:primary")
	if len(provider.listCalls) != 0 {
		t.Fatalf("cache mode called provider ListEventsV2 %d times", len(provider.listCalls))
	}
	if !strings.Contains(response, `"id":"google:cached"`) || !strings.Contains(response, `"status":"ready"`) || !strings.Contains(response, `"complete":true`) {
		t.Fatalf("cached response = %s", response)
	}
	for _, bounds := range []string{
		"start=2026-08-22T09:30:00Z&end=2026-08-22T09:45:00Z",
		"start=2026-08-22T11:30:00%2B02:00&end=2026-08-22T11:45:00%2B02:00",
		"start=2026-08-22T04:00:00-05:30&end=2026-08-22T04:15:00-05:30",
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/ui/events?calendar_id=google:primary&"+bounds, nil)
		req.Header.Set("X-authentik-username", "alexey")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":"google:cached"`) {
			t.Fatalf("equivalent cached range %s: %d %s", bounds, rec.Code, rec.Body.String())
		}
	}
	if len(provider.listCalls) != 0 {
		t.Fatalf("equivalent cached ranges called provider: %d", len(provider.listCalls))
	}
}

func TestCachedUISourceReportsUnavailableGrant(t *testing.T) {
	source := toCachedUISource(storage.CachedSourceStatus{CalendarID: "google:revoked", Status: "unavailable", Stale: true})
	if source.Status != "unavailable" || source.Complete || !source.Stale {
		t.Fatalf("unavailable source was not reported as incomplete: %+v", source)
	}
}

func TestUIAPIDisabledReadModelLeavesMutationsProjectionFree(t *testing.T) {
	provider := uiProvider()
	disabled := false
	handler, store := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true, EventReadModelEnabled: &disabled}, provider)
	prepareCachedCalendar(t, store, "google:primary")
	request := newUIJSONRequest(t, http.MethodPost, "https://calendar.example/api/ui/events", `{"calendar_id":"google:primary","title":"Synthetic","start":{"date":"2026-08-22"},"end":{"date":"2026-08-23"}}`, "token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated || strings.Contains(response.Body.String(), "warnings") {
		t.Fatalf("disabled mutation response = %d %s", response.Code, response.Body.String())
	}
	claimed, err := store.ClaimDueCalendarSync(t.Context(), "test-worker", time.Now().UTC(), time.Now().UTC().Add(time.Minute))
	if err != nil || claimed != nil {
		t.Fatalf("disabled mutation scheduled projection: state=%#v err=%v", claimed, err)
	}
}

func TestUIAPIEventReadModelShowsUnwarmedAndPartialSources(t *testing.T) {
	provider := uiProvider()
	enabled := true
	handler, store := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true, EventReadModelEnabled: &enabled, EventReadModelWindow: testEventReadModelWindow()}, provider)
	prepareCachedCalendar(t, store, "google:primary")
	now := time.Now().UTC()
	if err := store.UpsertCalendar(t.Context(), storage.Calendar{ID: "google:unwarmed", ConnectionID: "account", ProviderCalendarID: "unwarmed", Name: "Unwarmed", CanRead: true, CanWrite: true, DiscoveredAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertCachedEvent(t.Context(), calendar.EventV2{ID: "healthy", CalendarID: "google:primary", Provider: "google", Start: calendar.EventTime{Date: "2026-08-22"}, End: calendar.EventTime{Date: "2026-08-23"}}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	response := listUIEventsResponse(t, handler, "calendar_id=google:primary&calendar_id=google:unwarmed")
	if len(provider.listCalls) != 0 {
		t.Fatalf("cache mode called provider ListEventsV2 %d times", len(provider.listCalls))
	}
	for _, want := range []string{`"id":"google:healthy"`, `"calendar_id":"google:unwarmed"`, `"status":"pending"`, `"stale":true`, `"complete":false`} {
		if !strings.Contains(response, want) {
			t.Fatalf("cached partial response missing %s: %s", want, response)
		}
	}
}

func TestUIAPICachedDisabledCalendarIsNeutral(t *testing.T) {
	provider := uiProvider()
	enabled := true
	handler, store := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true, EventReadModelEnabled: &enabled, EventReadModelWindow: testEventReadModelWindow()}, provider)
	prepareCachedCalendar(t, store, "google:primary")
	if err := store.SetCalendarEnabled(t.Context(), "google:primary", false, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	response := listUIEventsResponse(t, handler, "calendar_id=google:primary")
	for _, want := range []string{`"status":"disabled"`, `"stale":false`, `"complete":true`, `"items":[]`} {
		if !strings.Contains(response, want) {
			t.Fatalf("disabled response missing %s: %s", want, response)
		}
	}
}

func TestUIAPIEventReadModelReportsPreviouslyRevokedSource(t *testing.T) {
	provider := uiProvider()
	enabled := true
	handler, store := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true, EventReadModelEnabled: &enabled, EventReadModelWindow: testEventReadModelWindow()}, provider)
	prepareCachedCalendar(t, store, "google:primary")
	now := time.Now().UTC()
	if err := store.UpsertCalendar(t.Context(), storage.Calendar{ID: "google:revoked", ConnectionID: "account", ProviderCalendarID: "revoked", Name: "private name", DiscoveredAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertCachedEvent(t.Context(), calendar.EventV2{ID: "healthy", CalendarID: "google:primary", Provider: "google", Start: calendar.EventTime{Date: "2026-08-22"}, End: calendar.EventTime{Date: "2026-08-23"}}, now); err != nil {
		t.Fatal(err)
	}
	response := listUIEventsResponse(t, handler, "calendar_id=google:primary&calendar_id=google:revoked")
	for _, want := range []string{`"id":"google:healthy"`, `"calendar_id":"google:revoked"`, `"status":"unavailable"`, `"complete":false`} {
		if !strings.Contains(response, want) {
			t.Fatalf("response missing %s: %s", want, response)
		}
	}
	if strings.Contains(response, "private name") || len(provider.listCalls) != 0 {
		t.Fatalf("unexpected metadata or provider read: %s", response)
	}
}

func TestUIAPIRefreshEnqueuesWithoutProviderCall(t *testing.T) {
	provider := uiProvider()
	enabled := true
	handler, store := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true, EventReadModelEnabled: &enabled, EventReadModelWindow: testEventReadModelWindow()}, provider)
	prepareCachedCalendar(t, store, "google:primary")
	request := newUIJSONRequest(t, http.MethodPost, "https://calendar.example/api/ui/calendars/google:primary/refresh", `{}`, "token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || response.Body.String() != "{\"status\":\"accepted\"}\n" {
		t.Fatalf("refresh response = %d %s", response.Code, response.Body.String())
	}
	if len(provider.listCalls) != 0 || provider.createCalls != 0 || provider.updateCalls != 0 || provider.deleteCalls != 0 {
		t.Fatalf("refresh reached provider: list=%d create=%d update=%d delete=%d", len(provider.listCalls), provider.createCalls, provider.updateCalls, provider.deleteCalls)
	}
	claimed, err := store.ClaimDueCalendarSync(t.Context(), "test-worker", time.Now().UTC(), time.Now().UTC().Add(time.Minute))
	if err != nil || claimed == nil || claimed.CalendarID != "google:primary" {
		t.Fatalf("refresh did not enqueue sync: state=%#v err=%v", claimed, err)
	}
}

func TestUIAPIRefreshInitializesUnwarmedEligibleCalendar(t *testing.T) {
	provider := uiProvider()
	enabled := true
	handler, store := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true, EventReadModelEnabled: &enabled, EventReadModelWindow: testEventReadModelWindow()}, provider)
	request := newUIJSONRequest(t, http.MethodPost, "https://calendar.example/api/ui/calendars/google:primary/refresh", `{}`, "token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("unwarmed refresh response = %d %s", response.Code, response.Body.String())
	}
	claimed, err := store.ClaimDueCalendarSync(t.Context(), "test-worker", time.Now().UTC(), time.Now().UTC().Add(time.Minute))
	if err != nil || claimed == nil || claimed.CalendarID != "google:primary" {
		t.Fatalf("unwarmed refresh did not initialize and enqueue: state=%#v err=%v", claimed, err)
	}
	if len(provider.listCalls) != 0 {
		t.Fatalf("unwarmed refresh called provider ListEventsV2 %d times", len(provider.listCalls))
	}
}

func TestUIAPIEnabledReadModelRequiresValidWindow(t *testing.T) {
	provider := uiProvider()
	_, store := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true}, provider)
	cipher, err := credentials.NewCipher(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	_, err = New(store, connections.New(store, cipher), nil, func(context.Context) ([]calendar.Provider, error) { return []calendar.Provider{provider}, nil }, Config{
		PublicURL: "https://calendar.example", TrustForwardAuth: true, AppleCalDAVURL: "https://caldav.icloud.com",
		ApplicationService: application.New(calendar.NewRegistry([]calendar.Provider{provider})), EventReadModelEnabled: &enabled,
	})
	if err == nil || !strings.Contains(err.Error(), "valid sync window") {
		t.Fatalf("enabled server error = %v", err)
	}
}

func TestUIAPIRefreshRejectsIneligibleCalendarsWithoutProviderCall(t *testing.T) {
	for _, setup := range []struct {
		name  string
		apply func(*testing.T, *storage.Store)
	}{
		{
			name: "disconnected",
			apply: func(t *testing.T, store *storage.Store) {
				if err := store.UpdateConnectionVerification(t.Context(), "account", "disconnected", "", time.Now().UTC()); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unreadable",
			apply: func(t *testing.T, store *storage.Store) {
				if err := store.UpsertCalendar(t.Context(), storage.Calendar{ID: "google:primary", ConnectionID: "account", ProviderCalendarID: "primary", Name: "Primary", CanRead: false, CanWrite: true, SupportsRecurrence: true, DiscoveredAt: time.Now().UTC()}); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(setup.name, func(t *testing.T) {
			provider := uiProvider()
			enabled := true
			handler, store := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true, EventReadModelEnabled: &enabled, EventReadModelWindow: testEventReadModelWindow()}, provider)
			prepareCachedCalendar(t, store, "google:primary")
			setup.apply(t, store)
			request := newUIJSONRequest(t, http.MethodPost, "https://calendar.example/api/ui/calendars/google:primary/refresh", `{}`, "token")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "cursor") || strings.Contains(response.Body.String(), "disconnected") {
				t.Fatalf("ineligible refresh response = %d %s", response.Code, response.Body.String())
			}
			if len(provider.listCalls) != 0 || provider.createCalls != 0 || provider.updateCalls != 0 || provider.deleteCalls != 0 {
				t.Fatalf("refresh reached provider: list=%d create=%d update=%d delete=%d", len(provider.listCalls), provider.createCalls, provider.updateCalls, provider.deleteCalls)
			}
		})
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

func testEventReadModelWindow() storage.SyncWindow {
	now := time.Now().UTC()
	return storage.SyncWindow{Start: now.AddDate(0, 0, -7), End: now.AddDate(0, 0, 7)}
}

func listUIEventsResponse(t *testing.T, handler http.Handler, query string) string {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://calendar.example/api/ui/events?start=2026-08-22T00:00:00Z&end=2026-08-23T00:00:00Z&"+query, nil)
	request.Header.Set("X-authentik-username", "alexey")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	return response.Body.String()
}

func TestUIEventResponseSortsTimedEventsByInstant(t *testing.T) {
	response := uiEventsResponse{Items: []uiEvent{
		{ID: "later", CalendarID: "google:primary", Start: calendar.EventTime{DateTime: "2026-08-22T09:00:00+02:00", TimeZone: "Europe/Belgrade"}},
		{ID: "earlier", CalendarID: "google:primary", Start: calendar.EventTime{DateTime: "2026-08-22T08:30:00+03:00", TimeZone: "Europe/Moscow"}},
	}}
	response.sort()
	if response.Items[0].ID != "earlier" {
		t.Fatalf("first event = %q, want earlier instant", response.Items[0].ID)
	}
	response.Items = []uiEvent{
		{ID: "timed", CalendarID: "google:primary", Start: calendar.EventTime{DateTime: "2026-08-22T00:00:00Z", TimeZone: "UTC"}},
		{ID: "all-day", CalendarID: "google:primary", Start: calendar.EventTime{Date: "2026-08-22"}},
	}
	response.sort()
	if response.Items[0].ID != "all-day" {
		t.Fatalf("first equal-instant event = %q, want all-day", response.Items[0].ID)
	}
}

func TestCachedUISourceIncludesNextScheduledSync(t *testing.T) {
	next := time.Date(2026, 8, 28, 12, 5, 0, 0, time.UTC)
	source := toCachedUISource(storage.CachedSourceStatus{Provider: "google", CalendarID: "google:primary", Status: "failed", ErrorCode: "transient", NextSyncAt: &next})
	if source.NextSyncAt == nil || !source.NextSyncAt.Equal(next) {
		t.Fatalf("next_sync_at = %v, want %v", source.NextSyncAt, next)
	}
}

func TestDrainUIEventPagesDrainsDefaultCalendarRequest(t *testing.T) {
	pages := map[string]calendar.Page[calendar.EventV2]{
		"":     {Items: []calendar.EventV2{{ID: "first"}}, NextPageToken: "next", Complete: true},
		"next": {Items: []calendar.EventV2{{ID: "second"}}, Complete: true},
	}
	var requests []calendar.ListEventsRequestV2
	page, err := drainUIEventPages(t.Context(), calendar.ListEventsRequestV2{Start: time.Date(2026, 8, 22, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 8, 23, 0, 0, 0, 0, time.UTC), View: calendar.RecurrenceExpanded}, func(_ context.Context, request calendar.ListEventsRequestV2) (calendar.Page[calendar.EventV2], error) {
		requests = append(requests, request)
		return pages[request.PageToken], nil
	})
	if err != nil {
		t.Fatalf("drain default request: %v", err)
	}
	if len(page.Items) != 2 || len(requests) != 2 || requests[0].CalendarID != "" || requests[1].CalendarID != "" || requests[1].PageToken != "next" {
		t.Fatalf("default-calendar pagination page=%#v requests=%#v", page, requests)
	}
}

func TestSafeUIErrorDoesNotExposeProviderDetails(t *testing.T) {
	converted := safeUIError(&calendar.APIError{Code: calendar.ErrorConflict, Message: "provider secret", Provider: "private-provider", CalendarID: "private-calendar", EventID: "private-event"})
	if converted.Message != "The event changed elsewhere; refresh and try again" {
		t.Fatalf("message = %q", converted.Message)
	}
	if converted.Origin != uiErrorOriginApplication {
		t.Fatalf("error origin = %q, want %q", converted.Origin, uiErrorOriginApplication)
	}
	encoded, err := json.Marshal(map[string]uiError{"error": converted})
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"provider secret", "private-provider", "private-calendar", "private-event"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("safe error exposes %q: %s", secret, encoded)
		}
	}
}

func TestParseUIEventRangeRejectsExcessiveRange(t *testing.T) {
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://calendar.example/api/ui/events?start=2026-01-01T00:00:00Z&end=2026-04-05T00:00:00Z", nil)
	if _, _, err := parseUIEventRange(request); err == nil {
		t.Fatal("expected oversized range error")
	}
}

func TestUIAPIEventRoutePreservesAppleSlashIDs(t *testing.T) {
	provider := uiProvider()
	provider.name = "apple"
	provider.events = []calendar.EventV2{{ID: "placeholder", CalendarID: "calendars/family/", Title: "Family"}}
	handler := newUIAPIHandler(t, Config{TrustForwardAuth: true}, provider)

	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://calendar.example/api/ui/event?calendar_id=apple%3Acalendars%2Ffamily%2F&event_id=events%2Ffamily-dinner.ics", nil)
	request.Header.Set("X-authentik-username", "alexey")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("get status = %d: %s", response.Code, response.Body.String())
	}
	if provider.lastGet.CalendarID != "calendars/family/" || provider.lastGet.EventID != "events/family-dinner.ics" {
		t.Fatalf("parsed Apple ref = %#v", provider.lastGet)
	}
}

func TestUIAPIPublicAndOAuthRoutesStayOutsideForwardAuth(t *testing.T) {
	provider := uiProvider()
	handler := newUIAPIHandler(t, Config{TrustForwardAuth: true}, provider)
	for _, path := range []string{"/", "/privacy", "/terms"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://calendar.example"+path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, response.Code)
		}
	}
	oauth := httptest.NewRecorder()
	handler.ServeHTTP(oauth, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://calendar.example/oauth/google/callback?error=access_denied", nil))
	if oauth.Code != http.StatusSeeOther || oauth.Header().Get("Location") != "/connections?status=oauth_rejected" {
		t.Fatalf("OAuth callback status=%d location=%q", oauth.Code, oauth.Header().Get("Location"))
	}
}

func newUIJSONRequest(t *testing.T, method, target, body, token string) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://calendar.example")
	req.Header.Set("X-authentik-username", "alexey")
	if token != "" {
		req.Header.Set("X-CSRF-Token", token)
		req.AddCookie(&http.Cookie{Name: "calendar_csrf", Value: token})
	}
	return req
}

func TestUIAPIResumeThreeAppleCalendarsWithoutCredentialInput(t *testing.T) {
	provider := uiProvider()
	provider.name = "apple"
	enabled := true
	window := testEventReadModelWindow()
	handler, store := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true, EventReadModelEnabled: &enabled, EventReadModelWindow: window}, provider)
	now := time.Now().UTC()
	ids := []string{"apple:primary", "apple:family", "apple:personal"}
	for _, id := range ids[1:] {
		if err := store.UpsertCalendar(t.Context(), storage.Calendar{ID: id, ConnectionID: "account", ProviderCalendarID: strings.TrimPrefix(id, "apple:"), Name: "Synthetic", CanRead: true, DiscoveredAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EnsureCalendarSyncStates(t.Context(), now, window); err != nil {
		t.Fatal(err)
	}
	for range ids {
		state, err := store.ClaimDueCalendarSync(t.Context(), "park", now, now.Add(time.Hour))
		if err != nil || state == nil {
			t.Fatalf("claim=%#v err=%v", state, err)
		}
		if err := store.ParkCalendarSync(t.Context(), *state, "auth", now); err != nil {
			t.Fatal(err)
		}
	}
	before, err := store.ConnectionByID(t.Context(), "account")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		request := newUIJSONRequest(t, http.MethodPost, "https://calendar.example/api/ui/calendars/"+id+"/refresh", "", "token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusAccepted || response.Header().Get("Location") != "" {
			t.Fatalf("resume %s status=%d location=%s body=%s", id, response.Code, response.Header().Get("Location"), response.Body.String())
		}
	}
	_, sources, err := store.ListCachedEvents(t.Context(), ids, window.Start, window.End)
	if err != nil || len(sources) != 3 {
		t.Fatalf("sources=%#v err=%v", sources, err)
	}
	for _, source := range sources {
		if source.Status != "pending" || source.ErrorCode != "" {
			t.Fatalf("not queued: %#v", source)
		}
	}
	after, err := store.ConnectionByID(t.Context(), "account")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before.EncryptedCredentials, after.EncryptedCredentials) || before.CredentialVersion != after.CredentialVersion {
		t.Fatal("resume changed credentials")
	}
	if len(provider.listCalls) != 0 || provider.createCalls != 0 || provider.updateCalls != 0 || provider.deleteCalls != 0 {
		t.Fatal("resume called provider instead of queuing read-model sync")
	}
}

func TestCalendarSelectionRequiresCSRFAndUpdatesControlPlane(t *testing.T) {
	handler, store := newUIAPIHandlerWithStore(t, Config{AllowUnauthenticated: true}, &uiAPIProvider{name: "google"})
	call := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://calendar.example/connections/calendars/google:primary/selection", strings.NewReader("enabled=false&csrf_token="+token))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "https://calendar.example")
		req.AddCookie(&http.Cookie{Name: "calendar_csrf", Value: "expected"})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	if got := call("wrong").Code; got != http.StatusForbidden {
		t.Fatalf("bad CSRF status=%d", got)
	}
	if got := call("expected").Code; got != http.StatusSeeOther {
		t.Fatalf("valid status=%d", got)
	}
	calendars, err := store.ListAllCalendars(t.Context())
	if err != nil || len(calendars) != 1 || calendars[0].Enabled {
		t.Fatalf("calendars=%#v err=%v", calendars, err)
	}
	req := httptest.NewRequest(http.MethodGet, "https://calendar.example/api/ui/control-plane", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Fatalf("control plane %d %s", rec.Code, rec.Body.String())
	}
}

func TestCalendarDisplaySettingRequiresCSRFAndPersists(t *testing.T) {
	handler, store := newUIAPIHandlerWithStore(t, Config{AllowUnauthenticated: true}, uiProvider())
	call := func(token, value string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://calendar.example/settings/calendar-display", strings.NewReader("hide_declined_events="+value+"&csrf_token="+token))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "https://calendar.example")
		req.AddCookie(&http.Cookie{Name: "calendar_csrf", Value: "expected"})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	if got := call("wrong", "true").Code; got != http.StatusForbidden {
		t.Fatalf("CSRF=%d", got)
	}
	if got := call("expected", "invalid").Code; got != http.StatusBadRequest {
		t.Fatalf("invalid=%d", got)
	}
	if got := call("expected", "true").Code; got != http.StatusSeeOther {
		t.Fatalf("save=%d", got)
	}
	if hidden, err := store.HideDeclinedEvents(t.Context()); err != nil || !hidden {
		t.Fatalf("hidden=%v err=%v", hidden, err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://calendar.example/api/ui/bootstrap", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"hide_declined_events":true`) {
		t.Fatalf("bootstrap=%d %s", rec.Code, rec.Body.String())
	}
	if got := call("expected", "false").Code; got != http.StatusSeeOther {
		t.Fatalf("disable=%d", got)
	}
	if hidden, err := store.HideDeclinedEvents(t.Context()); err != nil || hidden {
		t.Fatalf("hidden=%v err=%v", hidden, err)
	}
}

func TestUIEventsExposeOnlyVerifiedSelfResponse(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(map[bool]string{false: "live", true: "cached"}[cached], func(t *testing.T) {
			provider := uiProvider()
			cfg := Config{TrustForwardAuth: true, EventReadModelEnabled: &cached, EventReadModelWindow: testEventReadModelWindow()}
			handler, store := newUIAPIHandlerWithStore(t, cfg, provider)
			if err := store.SetGooglePrimaryCalendar(t.Context(), "account", "primary"); err != nil {
				t.Fatal(err)
			}
			event := calendar.EventV2{ID: "event", CalendarID: "google:primary", Provider: "google", Title: "example", Start: calendar.EventTime{Date: "2026-08-22"}, End: calendar.EventTime{Date: "2026-08-23"}, Attendees: []calendar.AttendeeV2{{PersonV2: calendar.PersonV2{Email: "secret@example.com", Self: true}, Status: "declined"}}}
			if cached {
				prepareCachedCalendar(t, store, "google:primary")
				if err := store.UpsertCachedEvent(t.Context(), event, time.Now().UTC()); err != nil {
					t.Fatal(err)
				}
			} else {
				provider.events = []calendar.EventV2{event}
			}
			body := listUIEventsResponse(t, handler, "calendar_id=google:primary")
			if !strings.Contains(body, `"self_response_status":"declined"`) || strings.Contains(body, "secret@example.com") || strings.Contains(body, `"attendees"`) {
				t.Fatalf("response=%s", body)
			}
			if err := store.ClearGooglePrimaryCalendars(t.Context(), "account"); err != nil {
				t.Fatal(err)
			}
			body = listUIEventsResponse(t, handler, "calendar_id=google:primary")
			if strings.Contains(body, "self_response_status") {
				t.Fatalf("unverified response=%s", body)
			}
		})
	}
}

func TestSharedWebCalendar(t *testing.T) {
	provider := uiProvider()
	enabled := true
	h, db := newUIAPIHandlerWithStore(t, Config{TrustForwardAuth: true, EventReadModelEnabled: &enabled, EventReadModelWindow: testEventReadModelWindow()}, provider)
	ctx := t.Context()
	const id = "google:primary"
	if err := db.ConfigurePublications("shared", true); err != nil {
		t.Fatal(err)
	}
	prepareCachedCalendar(t, db, id)
	in, err := db.PreparePublication(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	in.Events = []calendar.EventV2{{ID: "e", Title: "Snapshot", Start: calendar.EventTime{TimeZone: "UTC", DateTime: now.Format(time.RFC3339)}, End: calendar.EventTime{TimeZone: "UTC", DateTime: now.Add(time.Hour).Format(time.RFC3339)}}}
	if err = db.PublishCalendar(ctx, in, now); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"events?calendar_id=google:primary&start=" + now.Format(time.RFC3339) + "&end=" + now.Add(2*time.Hour).Format(time.RFC3339), "event?calendar_id=google:primary&event_id=google:e"} {
		req := httptest.NewRequestWithContext(ctx, "GET", "/api/ui/"+path, nil)
		req.Header.Set("X-authentik-username", "test")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Snapshot") {
			t.Fatalf("%s %d %s", path, rec.Code, rec.Body)
		}
	}
	if len(provider.listCalls) != 0 {
		t.Fatal("provider called")
	}
}

func TestInvitationRequiresCSRF(t *testing.T) {
	handler := newUIAPIHandler(t, Config{TrustForwardAuth: true}, uiProvider())
	req := newUIJSONRequest(t, http.MethodPost, "https://calendar.example/api/ui/events/respond", "{}", "")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatal(rr.Code)
	}
}
