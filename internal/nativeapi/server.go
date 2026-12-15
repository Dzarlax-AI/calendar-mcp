// Package nativeapi exposes the narrow, token-authenticated API used by
// calendar-app. It has no provider setup and only supports deliberate ordinary
// event creates and edits with provider notifications forced off.
package nativeapi

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"calendar-mcp/internal/application"
	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/storage"
)

type Config struct {
	App             *application.Service
	CachedEventsApp *application.Service
	Store           *storage.Store
	DeviceAdmins    []string
	Token           string // NATIVE_APP_TOKEN
	ReadOnlyToken   string // READ_ONLY_TOKEN
	WritesEnabled   bool
}

type Server struct {
	app             *application.Service
	cachedEventsApp *application.Service
	store           *storage.Store
	token           string
	deviceAdmins    []string
	readOnlyToken   string
	writesEnabled   bool
}

func New(cfg Config) *Server {
	return &Server{deviceAdmins: cfg.DeviceAdmins, app: cfg.App, cachedEventsApp: cfg.CachedEventsApp, store: cfg.Store, token: cfg.Token, readOnlyToken: cfg.ReadOnlyToken, writesEnabled: cfg.WritesEnabled}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	if s.token != "" {
		mux.Handle("GET /bootstrap", s.authorized(s.token, true, http.HandlerFunc(s.bootstrap)))
		mux.Handle("GET /agenda", s.authorized(s.token, true, http.HandlerFunc(s.agenda)))
		mux.Handle("GET /events", s.authorized(s.token, true, http.HandlerFunc(s.events)))
		if s.writesEnabled {
			mux.Handle("PUT /display", s.authorized(s.token, true, http.HandlerFunc(s.updateDisplay)))
			mux.Handle("POST /events/respond", s.authorized(s.token, true, http.HandlerFunc(s.respond)))
			mux.Handle("POST /events", s.authorized(s.token, true, http.HandlerFunc(s.createEvent)))
			mux.Handle("PATCH /events/{calendar_id}/{event_id}", s.authorized(s.token, true, http.HandlerFunc(s.updateEvent)))
		}
	}
	if s.readOnlyToken != "" {
		mux.Handle("GET /cached-events", s.authorized(s.readOnlyToken, false, http.HandlerFunc(s.cachedEvents)))
		mux.Handle("GET /calendars", s.authorized(s.readOnlyToken, false, http.HandlerFunc(s.readOnlyCalendars)))
	}
	return mux
}

// readOnlyCalendars serves only the stored catalog, without provider discovery.
func (s *Server) readOnlyCalendars(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "calendar data is unavailable")
		return
	}
	items, err := s.calendars(r, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "calendar data is unavailable")
		return
	}
	if len(items) > 2000 {
		writeError(w, http.StatusServiceUnavailable, "catalog_too_large")
		return
	}
	for i := range items {
		items[i].CanWrite = false
		items[i].ReadOnly = true
	}
	writeJSON(w, http.StatusOK, map[string]any{"calendars": items})
}

// nativeEventTime is intentionally narrower than calendar.EventTime. The
// dashboard only needs a provider-normalized all-day date or RFC3339 instant;
// exposing a timezone or other provider metadata would not change rendering.
type nativeEventTime struct {
	Date     string `json:"date,omitempty"`
	DateTime string `json:"date_time,omitempty"`
}

type nativeEvent struct {
	CalendarID         string          `json:"calendar_id"`
	Title              string          `json:"title,omitempty"`
	Status             string          `json:"status,omitempty"`
	SelfResponseStatus string          `json:"self_response_status,omitempty"`
	Start              nativeEventTime `json:"start"`
	End                nativeEventTime `json:"end"`
}

type cachedSource struct {
	CalendarID       string  `json:"calendar_id"`
	Status           string  `json:"status"`
	Stale            bool    `json:"stale"`
	LastSuccessAt    *string `json:"last_success_at"`
	NextSyncAt       *string `json:"next_sync_at"`
	CoverageComplete *bool   `json:"coverage_complete"`
	ErrorCode        string  `json:"error_code,omitempty"`
}

func nativeStatusTime(value *time.Time) *string {
	if value == nil || value.IsZero() {
		return nil
	}
	formatted := value.UTC().Format(time.RFC3339)
	return &formatted
}

func safeNativeSyncErrorCode(code string) string {
	switch code {
	case "transient", "rate_limited", "auth", "permission", "unsupported", "protocol":
		return code
	default:
		return ""
	}
}

type cachedEventsResponse struct {
	Items    []nativeEvent  `json:"items"`
	Sources  []cachedSource `json:"sources"`
	Complete bool           `json:"complete"`
}

func (s *Server) authorized(token string, allowDevices bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provided := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		valid := token != "" && provided != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(token)) == 1
		if !valid && allowDevices && token != "" && s.store != nil && len(s.deviceAdmins) > 0 && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			owner, err := s.store.DeviceOwner(r.Context(), provided)
			if err != nil {
				writeError(w, http.StatusServiceUnavailable, "device verification unavailable")
				return
			}
			valid = owner != "" && slices.Contains(s.deviceAdmins, owner)
		}
		if !valid {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type calendarResponse struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	TimeZone           string `json:"time_zone,omitempty"`
	Color              string `json:"color,omitempty"`
	CanRead            bool   `json:"can_read"`
	CanWrite           bool   `json:"can_write"`
	ReadOnly           bool   `json:"read_only"`
	HiddenByDefault    bool   `json:"hidden_by_default"`
	invitationEligible bool
	googlePrimary      bool `json:"-"`
	enabled            bool `json:"-"`
}

func (s *Server) calendars(r *http.Request, includeDisabled bool) ([]calendarResponse, error) {
	items, err := s.store.ListAllCalendars(r.Context())
	if err != nil {
		return nil, err
	}
	result := make([]calendarResponse, 0, len(items))
	for _, item := range items {
		if !item.CanRead || (!includeDisabled && !item.Enabled) {
			continue
		}
		canWrite := s.writesEnabled && item.CanWrite
		result = append(result, calendarResponse{HiddenByDefault: item.HiddenByDefault, invitationEligible: item.InvitationEligible(), ID: item.ID, Name: item.Name, TimeZone: item.Timezone, CanRead: true, CanWrite: canWrite, ReadOnly: !canWrite, googlePrimary: strings.HasPrefix(item.ID, "google:") && item.GooglePrimary, enabled: item.Enabled})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

type createEventPayload struct {
	CalendarID   string             `json:"calendar_id"`
	Title        string             `json:"title"`
	Description  string             `json:"description"`
	Location     string             `json:"location"`
	Start        calendar.EventTime `json:"start"`
	End          calendar.EventTime `json:"end"`
	AllDay       bool               `json:"all_day"`
	ExpectedETag string             `json:"expected_etag"`
}

func (payload createEventPayload) validate() error {
	if strings.TrimSpace(payload.Title) == "" {
		return errors.New("title is required")
	}
	if err := calendar.ValidateEventTimeRangeV2(payload.Start, payload.End); err != nil {
		return err
	}
	if payload.AllDay != payload.Start.IsAllDay() {
		return errors.New("all_day must match start and end")
	}
	return nil
}

type updateEventPayload struct {
	CalendarID   calendar.PatchField[string]             `json:"calendar_id"`
	Title        calendar.PatchField[string]             `json:"title"`
	Description  calendar.PatchField[string]             `json:"description"`
	Location     calendar.PatchField[string]             `json:"location"`
	Start        calendar.PatchField[calendar.EventTime] `json:"start"`
	End          calendar.PatchField[calendar.EventTime] `json:"end"`
	AllDay       calendar.PatchField[bool]               `json:"all_day"`
	ExpectedETag string                                  `json:"expected_etag"`
}

func decodeJSONPayload(w http.ResponseWriter, r *http.Request, payload any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(payload); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errors.New("request body must contain one JSON object")
	}
	return nil
}

func decodeCreateEventPayload(w http.ResponseWriter, r *http.Request, payload *createEventPayload) error {
	if err := decodeJSONPayload(w, r, payload); err != nil {
		return err
	}
	return payload.validate()
}

func (s *Server) requireWritableCalendar(w http.ResponseWriter, r *http.Request, calendarID string) bool {
	items, err := s.store.ListAllCalendars(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "calendar data is unavailable")
		return false
	}
	for _, item := range items {
		if item.ID == calendarID && item.CanRead && item.CanWrite && item.Enabled {
			return true
		}
	}
	writeError(w, http.StatusForbidden, "calendar is not writable")
	return false
}

func (s *Server) createEvent(w http.ResponseWriter, r *http.Request) {
	if s.app == nil || s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "native API is unavailable")
		return
	}
	var payload createEventPayload
	if err := decodeCreateEventPayload(w, r, &payload); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.requireWritableCalendar(w, r, payload.CalendarID) {
		return
	}
	event, err := s.writer().CreateEvent(r.Context(), calendar.CreateEventRequestV2{
		CalendarID: payload.CalendarID,
		Event: calendar.EventCreateV2{
			Title: payload.Title, Description: payload.Description, Location: payload.Location,
			Start: payload.Start, End: payload.End,
		},
		Notifications: calendar.NotificationsNone,
	})
	if err != nil {
		writeApplicationError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, event)
}

func (s *Server) respond(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.writer() == nil {
		writeError(w, 503, "unavailable")
		return
	}
	var in application.InvitationRequest
	if decodeJSONPayload(w, r, &in) != nil {
		writeError(w, 400, "invalid invitation")
		return
	}
	result, err := s.writer().Invitation(r.Context(), s.store, in)
	if err != nil {
		writeApplicationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) updateEvent(w http.ResponseWriter, r *http.Request) {
	if s.app == nil || s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "native API is unavailable")
		return
	}
	calendarID, eventID := r.PathValue("calendar_id"), r.PathValue("event_id")
	if calendarID == "" || eventID == "" {
		writeError(w, http.StatusBadRequest, "calendar_id and event_id are required")
		return
	}
	var payload updateEventPayload
	if err := decodeJSONPayload(w, r, &payload); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if payload.CalendarID.Present && (payload.CalendarID.Null || payload.CalendarID.Value != calendarID) {
		writeError(w, http.StatusBadRequest, "calendar_id cannot be changed")
		return
	}
	if !hasEventPatch(payload) {
		writeError(w, http.StatusBadRequest, "at least one editable event field is required")
		return
	}
	if payload.Title.Present && (payload.Title.Null || strings.TrimSpace(payload.Title.Value) == "") {
		writeError(w, http.StatusBadRequest, "title cannot be empty")
		return
	}
	if !s.requireWritableCalendar(w, r, calendarID) {
		return
	}
	existing, err := s.app.GetEvent(r.Context(), calendar.EventRef{CalendarID: calendarID, EventID: eventID})
	if err != nil {
		writeApplicationError(w, err)
		return
	}
	if existing.RecurringEventID != "" || len(existing.Recurrence) > 0 {
		writeError(w, http.StatusUnprocessableEntity, "recurring events cannot be edited")
		return
	}
	if err := validateUpdateTimeRange(payload, *existing); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	scope, expectedETag := ordinaryUpdateScope(existing.Provider, payload.ExpectedETag)
	result, err := s.writer().UpdateEvent(r.Context(), calendar.UpdateEventRequestV2{
		Ref: calendar.EventRef{CalendarID: calendarID, EventID: eventID},
		Patch: calendar.EventPatchV2{
			Title: payload.Title, Description: payload.Description, Location: payload.Location,
			Start: payload.Start, End: payload.End,
		},
		Scope: scope, ExpectedETag: expectedETag, Notifications: calendar.NotificationsNone,
	})
	if err != nil {
		writeApplicationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func hasEventPatch(payload updateEventPayload) bool {
	return payload.Title.Present || payload.Description.Present || payload.Location.Present || payload.Start.Present || payload.End.Present
}

func validateUpdateTimeRange(payload updateEventPayload, existing calendar.EventV2) error {
	start, end := existing.Start, existing.End
	if payload.Start.Present {
		if payload.Start.Null {
			return errors.New("start cannot be null")
		}
		start = payload.Start.Value
	}
	if payload.End.Present {
		if payload.End.Null {
			return errors.New("end cannot be null")
		}
		end = payload.End.Value
	}
	if payload.Start.Present || payload.End.Present {
		if err := calendar.ValidateEventTimeRangeV2(start, end); err != nil {
			return err
		}
	}
	if payload.AllDay.Present && (payload.AllDay.Null || payload.AllDay.Value != start.IsAllDay() || payload.AllDay.Value != end.IsAllDay()) {
		return errors.New("all_day must match start and end")
	}
	return nil
}

func ordinaryUpdateScope(provider, expectedETag string) (calendar.MutationScope, string) {
	if strings.EqualFold(provider, "apple") {
		return calendar.ScopeSeries, ""
	}
	return calendar.ScopeSingle, expectedETag
}

func (s *Server) bootstrap(w http.ResponseWriter, r *http.Request) {
	if s.app == nil || s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "native API is unavailable")
		return
	}
	items, err := s.calendars(r, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "calendar data is unavailable")
		return
	}
	s.writeWithDisplay(w, r, map[string]any{"calendars": items})
}

type agendaSource struct {
	Revision   string     `json:"revision,omitempty"`
	ValidUntil *time.Time `json:"valid_until,omitempty"`
	CalendarID string     `json:"calendar_id"`
	Provider   string     `json:"provider"`
	Complete   bool       `json:"complete"`
	Stale      bool       `json:"stale"`
	Status     string     `json:"status"`
}

type listedEvent struct {
	CanRespond bool `json:"can_respond,omitempty"`
	*calendar.EventV2
	SelfResponseStatus string `json:"self_response_status,omitempty"`
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	if s.store.SharedReads() {
		s.agenda(w, r)
		return
	}
	if s.app == nil || s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "native API is unavailable")
		return
	}
	start, err := time.Parse(time.RFC3339, r.URL.Query().Get("start"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "start must be RFC3339")
		return
	}
	end, err := time.Parse(time.RFC3339, r.URL.Query().Get("end"))
	if err != nil || !end.After(start) {
		writeError(w, http.StatusBadRequest, "end must be RFC3339 and after start")
		return
	}
	allowed, err := s.calendars(r, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "calendar data is unavailable")
		return
	}
	eligible := make(map[string]bool, len(allowed))
	primaryByID := make(map[string]bool, len(allowed))
	for _, item := range allowed {
		eligible[item.ID] = item.invitationEligible
		primaryByID[item.ID] = item.googlePrimary
	}
	ids := unique(r.URL.Query()["calendar_id"])
	if len(ids) == 0 {
		for _, item := range allowed {
			ids = append(ids, item.ID)
		}
	}
	items := make([]calendar.EventV2, 0)
	sources := make([]calendar.SourceStatus, 0)
	complete := true
	for _, id := range ids {
		if _, ok := primaryByID[id]; !ok {
			writeError(w, http.StatusForbidden, "calendar is unavailable")
			return
		}
		page, err := s.app.ListEvents(r.Context(), calendar.ListEventsRequestV2{CalendarID: id, Start: start, End: end, View: calendar.RecurrenceExpanded})
		if err != nil {
			complete = false
			sources = append(sources, calendar.SourceStatus{CalendarID: id, Complete: false})
			continue
		}
		items = append(items, page.Items...)
		sources = append(sources, page.Sources...)
		complete = complete && page.Complete
	}
	sortEventsByStart(items)
	result := make([]listedEvent, len(items))
	for i := range items {
		event := &items[i]
		result[i] = listedEvent{CanRespond: s.writesEnabled && application.CanRespond(*event, eligible[event.CalendarID]), EventV2: event, SelfResponseStatus: calendar.SelfResponseStatus(*event, primaryByID[event.CalendarID])}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": result, "sources": sources, "complete": complete})
}

// cachedEvents reads only the locally synchronized event projection. It must
// not fall back to app.ListEvents: a display request cannot trigger provider
// network I/O or wait on a slow CalDAV read.
func (s *Server) cachedEvents(w http.ResponseWriter, r *http.Request) {
	s.readProjection(w, r, false)
}

func (s *Server) writer() *application.Service {
	if s.cachedEventsApp != nil {
		return s.cachedEventsApp
	}
	return s.app
}

func (s *Server) agenda(w http.ResponseWriter, r *http.Request) {
	if view := r.URL.Query().Get("view"); view != "" && view != "summary" {
		writeError(w, http.StatusBadRequest, "unsupported agenda view")
		return
	}
	s.readProjection(w, r, true)
}

func (s *Server) readProjection(w http.ResponseWriter, r *http.Request, agenda bool) {
	if s.cachedEventsApp == nil || s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "cached events are unavailable")
		return
	}
	start, end, ok := parseNativeEventRange(w, r)
	if !ok {
		return
	}
	catalog, err := s.store.CachedCalendarCatalog(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "calendar data is unavailable")
		return
	}
	knownIDs := make(map[string]storage.CachedCalendarCatalogEntry, len(catalog))
	ids := unique(r.URL.Query()["calendar_id"])
	implicit := len(ids) == 0
	if implicit {
		sort.Slice(catalog, func(i, j int) bool { return catalog[i].Name < catalog[j].Name })
	}
	for _, item := range catalog {
		knownIDs[item.ID] = item
		if implicit && item.Available && item.Enabled {
			ids = append(ids, item.ID)
		}
	}
	readableIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		entry, ok := knownIDs[id]
		if !ok || (agenda && (!entry.Available || !entry.Enabled)) {
			writeError(w, http.StatusForbidden, "calendar is unavailable")
			return
		}
		if entry.Available && entry.Enabled {
			readableIDs = append(readableIDs, id)
		}
	}

	events, statuses, err := s.cachedEventsApp.ListCachedEvents(r.Context(), readableIDs, start, end)
	if err != nil {
		writeApplicationError(w, err)
		return
	}
	statusByCalendar := make(map[string]storage.CachedSourceStatus, len(statuses))
	for _, status := range statuses {
		statusByCalendar[status.CalendarID] = status
	}
	sortEventsByStart(events)
	if agenda {
		sources := make([]agendaSource, 0, len(ids))
		complete := true
		for _, id := range ids {
			st, found := statusByCalendar[id]
			if !found || st.Status == "unavailable" {
				writeError(w, http.StatusForbidden, "calendar is unavailable")
				return
			}
			ready := st.Status == "ready" && !st.Stale && st.LastSuccessAt != nil && !st.WindowStart.IsZero() && !st.WindowStart.After(start) && !st.WindowEnd.Before(end)
			sources = append(sources, agendaSource{Revision: st.Revision, ValidUntil: st.ValidUntil(), CalendarID: id, Provider: st.Provider, Status: st.Status, Stale: st.Stale, Complete: ready})
			complete = complete && ready
		}
		summary := r.URL.Query().Get("view") == "summary"
		items := make([]listedEvent, 0, len(events))
		for i := range events {
			e := &events[i]
			st, ok := statusByCalendar[e.CalendarID]
			if !ok || !knownIDs[e.CalendarID].Enabled {
				continue
			}
			if e.Provider == "" {
				e.Provider, _, _ = strings.Cut(e.CalendarID, ":")
			}
			for _, field := range []*string{&e.ID, &e.RecurringEventID} {
				if *field != "" && e.Provider != "" && !strings.HasPrefix(*field, e.Provider+":") {
					*field = e.Provider + ":" + *field
				}
			}
			response := cachedSelfResponseStatus(*e, st.GooglePrimary)
			if summary {
				e = &calendar.EventV2{ID: e.ID, CalendarID: e.CalendarID, Provider: e.Provider, Title: e.Title, Start: e.Start, End: e.End, Status: e.Status, Transparency: e.Transparency, ReadOnly: true}
			}
			items = append(items, listedEvent{CanRespond: !summary && s.writesEnabled && application.CanRespond(*e, st.GooglePrimary && knownIDs[e.CalendarID].InvitationEligible), EventV2: e, SelfResponseStatus: response})
		}
		s.writeWithDisplay(w, r, map[string]any{"items": items, "sources": sources, "complete": complete})
		return
	}
	items := make([]nativeEvent, 0, len(events))
	for _, event := range events {
		if !knownIDs[event.CalendarID].Enabled {
			continue
		}
		items = append(items, nativeEvent{
			CalendarID:         event.CalendarID,
			Title:              event.Title,
			Status:             event.Status,
			SelfResponseStatus: cachedSelfResponseStatus(event, statusByCalendar[event.CalendarID].GooglePrimary),
			Start:              nativeEventTime{Date: event.Start.Date, DateTime: event.Start.DateTime},
			End:                nativeEventTime{Date: event.End.Date, DateTime: event.End.DateTime},
		})
	}
	response := cachedEventsResponse{
		Items:    items,
		Sources:  make([]cachedSource, 0, len(ids)),
		Complete: true,
	}
	for _, id := range ids {
		if knownIDs[id].Available && !knownIDs[id].Enabled {
			response.Sources = append(response.Sources, cachedSource{CalendarID: id, Status: "disabled", Stale: false})
			continue
		}
		status, found := statusByCalendar[id]
		if !found {
			response.Sources = append(response.Sources, cachedSource{CalendarID: id, Status: "unavailable", Stale: true})
			response.Complete = false
			continue
		}
		var coverageComplete *bool
		if (status.Status == "ready" || status.Status == "degraded") && status.LastSuccessAt != nil && !status.LastSuccessAt.IsZero() && !status.WindowStart.IsZero() && !status.WindowEnd.IsZero() {
			coverage := !status.WindowStart.After(start) && !status.WindowEnd.Before(end)
			coverageComplete = &coverage
		}
		response.Sources = append(response.Sources, cachedSource{
			CalendarID: id, Status: status.Status, Stale: status.Stale,
			LastSuccessAt: nativeStatusTime(status.LastSuccessAt), NextSyncAt: nativeStatusTime(status.NextSyncAt),
			CoverageComplete: coverageComplete, ErrorCode: safeNativeSyncErrorCode(status.ErrorCode),
		})
		if status.Status != "ready" || status.Stale || status.WindowStart.After(start) || status.WindowEnd.Before(end) {
			response.Complete = false
		}
	}
	writeJSON(w, http.StatusOK, response)
}

// cachedSelfResponseStatus trusts self only for the connected account's primary calendar.
func cachedSelfResponseStatus(event calendar.EventV2, primary bool) string {
	return calendar.SelfResponseStatus(event, primary)
}

func parseNativeEventRange(w http.ResponseWriter, r *http.Request) (time.Time, time.Time, bool) {
	start, err := time.Parse(time.RFC3339, r.URL.Query().Get("start"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "start must be RFC3339")
		return time.Time{}, time.Time{}, false
	}
	end, err := time.Parse(time.RFC3339, r.URL.Query().Get("end"))
	if err != nil || !end.After(start) {
		writeError(w, http.StatusBadRequest, "end must be RFC3339 and after start")
		return time.Time{}, time.Time{}, false
	}
	return start, end, true
}

func sortEventsByStart(items []calendar.EventV2) {
	sort.SliceStable(items, func(i, j int) bool {
		left, right := items[i], items[j]
		leftStart, leftErr := left.Start.Instant()
		rightStart, rightErr := right.Start.Instant()
		if leftErr == nil && rightErr == nil && !leftStart.Equal(rightStart) {
			return leftStart.Before(rightStart)
		}
		if leftErr == nil && rightErr == nil && left.Start.IsAllDay() != right.Start.IsAllDay() {
			return left.Start.IsAllDay()
		}
		if leftErr == nil && rightErr != nil {
			return true
		}
		if leftErr != nil && rightErr == nil {
			return false
		}
		leftValue, rightValue := left.Start.Date+left.Start.DateTime, right.Start.Date+right.Start.DateTime
		if leftValue != rightValue {
			return leftValue < rightValue
		}
		if left.CalendarID != right.CalendarID {
			return left.CalendarID < right.CalendarID
		}
		return left.ID < right.ID
	})
}

func unique(values []string) []string {
	seen := map[string]struct{}{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" {
			if _, ok := seen[value]; !ok {
				seen[value] = struct{}{}
				result = append(result, value)
			}
		}
	}
	return result
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeApplicationError(w http.ResponseWriter, err error) {
	var protected *calendar.ProviderMutationProtectionError
	if errors.As(err, &protected) {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": protected.Error(), "code": calendar.ErrorProviderUnavailable, "retryable": false})
		return
	}
	if errors.Is(err, calendar.ErrProviderMutationOutcomeUnknown) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": calendar.MutationOutcomeUnknownMessage, "code": calendar.ErrorMutationOutcomeUnknown, "retryable": false})
		return
	}
	var apiError *calendar.APIError
	if !errors.As(err, &apiError) {
		writeError(w, http.StatusInternalServerError, "calendar operation failed")
		return
	}
	status := http.StatusBadRequest
	switch apiError.Code {
	case calendar.ErrorConflict:
		status = http.StatusConflict
	case calendar.ErrorPermissionDenied:
		status = http.StatusForbidden
	case calendar.ErrorNotFound:
		status = http.StatusNotFound
	case calendar.ErrorUnsupportedCapability:
		status = http.StatusUnprocessableEntity
	case calendar.ErrorRateLimited:
		status = http.StatusTooManyRequests
	case calendar.ErrorProviderUnavailable, calendar.ErrorPartialFailure:
		status = http.StatusBadGateway
	}
	writeJSON(w, status, map[string]any{"error": apiError.Message, "code": apiError.Code})
}
