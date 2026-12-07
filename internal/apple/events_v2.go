package apple

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"github.com/emersion/go-webdav/caldav"

	"calendar-mcp/internal/calendar"
)

const appleSyncMarkerProperty = "X-CALENDAR-MCP-SYNC-MARKER"

func (p *Provider) Capabilities(context.Context, string) (calendar.CalendarCapabilities, error) {
	return calendar.CalendarCapabilities{
		Operations:           calendar.OperationCapabilities{List: true, Get: true, Search: true, Create: true, Update: true, Delete: true},
		Fields:               calendar.FieldCapabilities{Recurrence: true},
		MutationScopes:       []calendar.MutationScope{calendar.ScopeSeries, calendar.ScopeSingle},
		NotificationPolicies: []calendar.NotificationPolicy{calendar.NotificationsNone},
		EventTypes:           []string{"default"},
		Reasons: map[string]string{
			"search":             "case-insensitive substring search in title, description, and location; both start and end are required",
			"instances":          "recurrence is expanded locally from the iCalendar object within the requested bounded window",
			"attendees":          "CalDAV scheduling side effects cannot be suppressed reliably, so V2 attendee writes are rejected",
			"optimistic_locking": "go-webdav PutCalendarObject does not expose an If-Match precondition",
		},
	}, nil
}

func (p *Provider) ValidateRecurrenceWrite(lines []string, _ calendar.EventTime) error {
	return calendar.ValidateRecurrence(lines)
}

func (p *Provider) FindEventBySyncMarkerV2(ctx context.Context, calendarID, ruleID, sourceEventID string) (*calendar.EventV2, error) {
	objects, err := p.getCalendarObjectsFallback(ctx, calendarID)
	if err != nil {
		return nil, err
	}
	want := calendar.SyncMarkerValue(ruleID, sourceEventID)
	var found *calendar.EventV2
	for _, object := range objects {
		for _, event := range object.Data.Events() {
			if event.Props.Get(ical.PropRecurrenceID) != nil {
				continue
			}
			value, _ := event.Props.Text(appleSyncMarkerProperty)
			if value != want {
				continue
			}
			if found != nil {
				return nil, fmt.Errorf("multiple target events share the same sync marker")
			}
			converted := appleEventV2(event, calendarID, object.Path, object.ETag)
			found = &converted
		}
	}
	return found, nil
}

func (p *Provider) ListEventsV2(ctx context.Context, request calendar.ListEventsRequestV2) (calendar.Page[calendar.EventV2], error) {
	return p.listEventsV2(ctx, request, false)
}

func (p *Provider) listEventsV2(ctx context.Context, request calendar.ListEventsRequestV2, requireComplete bool) (calendar.Page[calendar.EventV2], error) {
	if request.View != calendar.RecurrenceSeries && request.View != calendar.RecurrenceExpanded && request.View != calendar.RecurrenceBoth {
		return calendar.Page[calendar.EventV2]{}, unsupportedApple("unsupported Apple recurrence view")
	}
	query := &caldav.CalendarQuery{CompFilter: caldav.CompFilter{Name: "VCALENDAR", Comps: []caldav.CompFilter{{Name: "VEVENT", Start: request.Start, End: request.End}}}}
	var objects []caldav.CalendarObject
	var err error
	var fallback bool
	if request.AvailabilityStrict {
		objects, fallback, err = p.queryGatewayCalendar(ctx, request.CalendarID, query)
	} else {
		objects, err = p.client.QueryCalendar(ctx, request.CalendarID, query)
		fallback = err != nil && (strings.Contains(err.Error(), "XML syntax error") || strings.Contains(err.Error(), "unexpected EOF"))
	}
	if fallback {
		if request.AvailabilityStrict {
			ctx = context.WithValue(ctx, gatewayEventStatusKey{}, &discoveryStatus{})
		} else {
			log.Printf("apple: calendar %s V2 REPORT failed, trying PROPFIND+GET fallback: %v", request.CalendarID, err)
		}
		objects, err = p.getCalendarObjectsFallbackWithCompleteness(ctx, request.CalendarID, requireComplete || request.AvailabilityStrict)
	}
	if err != nil {
		return calendar.Page[calendar.EventV2]{}, err
	}
	items, skipped := appleEventsFromObjects(objects, request)
	if skipped > 0 {
		if requireComplete {
			return calendar.Page[calendar.EventV2]{}, fmt.Errorf("Apple search could not read %d malformed calendar object(s)", skipped)
		}
		log.Printf("apple: calendar %s skipped %d malformed object(s) while listing events", request.CalendarID, skipped)
		return calendar.Page[calendar.EventV2]{Items: items, Complete: false}, nil
	}
	return calendar.Page[calendar.EventV2]{Items: items, Complete: true}, nil
}

func (p *Provider) GetEventInstancesV2(ctx context.Context, request calendar.InstancesRequestV2) (calendar.Page[calendar.EventV2], error) {
	path, _, err := splitAppleInstanceID(request.Ref.EventID)
	if err != nil {
		return calendar.Page[calendar.EventV2]{}, invalidApple(err)
	}
	path, err = appleObjectPath(request.Ref.CalendarID, path)
	if err != nil {
		return calendar.Page[calendar.EventV2]{}, invalidApple(err)
	}
	objects, err := p.client.MultiGetCalendar(ctx, request.Ref.CalendarID, &caldav.CalendarMultiGet{Paths: []string{path}})
	if err != nil {
		return calendar.Page[calendar.EventV2]{}, err
	}
	if len(objects) == 0 {
		return calendar.Page[calendar.EventV2]{}, notFoundApple(request.Ref)
	}
	items, err := appleEventsFromObject(objects[0], calendar.ListEventsRequestV2{CalendarID: request.Ref.CalendarID, Start: request.Start, End: request.End, View: calendar.RecurrenceExpanded, ShowDeleted: request.ShowDeleted})
	if err != nil {
		return calendar.Page[calendar.EventV2]{}, err
	}
	return calendar.Page[calendar.EventV2]{Items: items, Complete: true}, nil
}

func (p *Provider) GetEventV2(ctx context.Context, ref calendar.EventRef) (*calendar.EventV2, error) {
	path, err := appleObjectPath(ref.CalendarID, ref.EventID)
	if err != nil {
		return nil, invalidApple(err)
	}
	objects, err := p.client.MultiGetCalendar(ctx, ref.CalendarID, &caldav.CalendarMultiGet{Paths: []string{path}})
	if err != nil {
		return nil, err
	}
	if len(objects) == 0 {
		return nil, notFoundApple(ref)
	}
	for _, event := range objects[0].Data.Events() {
		if event.Props.Get(ical.PropRecurrenceID) == nil {
			result := appleEventV2(event, ref.CalendarID, objects[0].Path, objects[0].ETag)
			return &result, nil
		}
	}
	return nil, notFoundApple(ref)
}

func (p *Provider) CreateEventV2(ctx context.Context, request calendar.CreateEventRequestV2) (*calendar.EventV2, error) {
	if err := validateAppleWrite(request.Event); err != nil {
		return nil, calendar.DefinitiveNoDispatch(err)
	}
	uid := request.Event.ICalUID
	if uid == "" {
		uid = fmt.Sprintf("%d@calendar-mcp", time.Now().UnixNano())
	}
	event, err := appleEventFromCreate(uid, request.Event)
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(invalidApple(err))
	}
	container := ical.NewCalendar()
	container.Props.SetText(ical.PropVersion, "2.0")
	container.Props.SetText(ical.PropProductID, "-//calendar-mcp//EN")
	container.Children = append(container.Children, event.Component)
	path, err := appleObjectPath(request.CalendarID, uid)
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(invalidApple(err))
	}
	object, err := p.client.PutCalendarObject(ctx, path, container)
	if err != nil {
		return nil, err
	}
	result := appleEventV2(*event, request.CalendarID, object.Path, object.ETag)
	return &result, nil
}

func (p *Provider) UpdateEventV2(ctx context.Context, request calendar.UpdateEventRequestV2) (*calendar.OperationResult, error) {
	if request.PreviewOnly {
		return nil, calendar.DefinitiveNoDispatch(unsupportedApple("preview is not available for this provider mutation"))
	}
	if request.Scope != calendar.ScopeSeries && request.Scope != calendar.ScopeSingle {
		return nil, calendar.DefinitiveNoDispatch(unsupportedApple("Apple V2 supports series and single-instance mutations"))
	}
	if request.ExpectedETag != "" {
		return nil, calendar.DefinitiveNoDispatch(unsupportedApple("Apple V2 optimistic locking is unavailable"))
	}
	if request.Patch.Attendees.Present || request.Patch.Reminders.Present || request.Patch.Attachments.Present || request.Patch.ColorID.Present || request.Patch.Conference.Present || request.Patch.GuestPermissions.Present || request.Patch.Google.Present {
		return nil, calendar.DefinitiveNoDispatch(unsupportedApple("the patch contains fields not supported safely by Apple V2"))
	}
	eventID, original, err := splitAppleInstanceID(request.Ref.EventID)
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(invalidApple(err))
	}
	if request.Scope == calendar.ScopeSingle && original == nil {
		return nil, calendar.DefinitiveNoDispatch(invalidApple(fmt.Errorf("single-instance mutation requires an instance event id")))
	}
	path, err := appleObjectPath(request.Ref.CalendarID, eventID)
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(invalidApple(err))
	}
	objects, err := p.client.MultiGetCalendar(ctx, request.Ref.CalendarID, &caldav.CalendarMultiGet{Paths: []string{path}})
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(err)
	}
	if len(objects) == 0 {
		return nil, calendar.DefinitiveNoDispatch(notFoundApple(request.Ref))
	}
	if appleHasScheduling(objects[0].Data) {
		return nil, calendar.DefinitiveNoDispatch(errAppleScheduledEvent)
	}
	var master, selected *ical.Event
	for _, value := range objects[0].Data.Events() {
		if value.Props.Get(ical.PropRecurrenceID) == nil {
			copy := value
			master = &copy
		} else if original != nil && sameAppleEventTime(appleEventTimeV2(value.Props.Get(ical.PropRecurrenceID)), *original) {
			copy := value
			selected = &copy
		}
	}
	if master == nil {
		return nil, calendar.DefinitiveNoDispatch(notFoundApple(request.Ref))
	}
	if request.Scope == calendar.ScopeSeries {
		selected = master
	} else if selected == nil {
		selected = cloneAppleEvent(master)
		for _, name := range []string{ical.PropRecurrenceRule, ical.PropRecurrenceDates, ical.PropExceptionDates} {
			selected.Props.Del(name)
		}
		if err := setAppleEventTimeV2(selected, ical.PropRecurrenceID, *original); err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(err))
		}
		masterStart := appleEventTimeV2(master.Props.Get(ical.PropDateTimeStart))
		masterEnd := appleEventTimeV2(master.Props.Get(ical.PropDateTimeEnd))
		startInstant, err := masterStart.Instant()
		if err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(fmt.Errorf("parse master start: %w", err)))
		}
		endInstant, err := masterEnd.Instant()
		if err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(fmt.Errorf("parse master end: %w", err)))
		}
		originalInstant, err := original.Instant()
		if err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(fmt.Errorf("parse instance original start: %w", err)))
		}
		if err := setAppleEventTimeV2(selected, ical.PropDateTimeStart, *original); err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(err))
		}
		if err := setAppleEventTimeV2(selected, ical.PropDateTimeEnd, appleTimeLikeMaster(originalInstant.Add(endInstant.Sub(startInstant)), masterEnd)); err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(err))
		}
		objects[0].Data.Children = append(objects[0].Data.Children, selected.Component)
	}
	start := appleEventTimeV2(selected.Props.Get(ical.PropDateTimeStart))
	end := appleEventTimeV2(selected.Props.Get(ical.PropDateTimeEnd))
	if request.Patch.Start.Present && !request.Patch.Start.Null {
		start = request.Patch.Start.Value
	}
	if request.Patch.End.Present && !request.Patch.End.Null {
		end = request.Patch.End.Value
	}
	if request.Patch.Start.Present || request.Patch.End.Present {
		if err := calendar.ValidateEventTimeRangeV2(start, end); err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(err))
		}
	}
	applyAppleTextPatch(selected, ical.PropSummary, request.Patch.Title)
	applyAppleTextPatch(selected, ical.PropDescription, request.Patch.Description)
	applyAppleTextPatch(selected, ical.PropLocation, request.Patch.Location)
	applyAppleTextPatch(selected, ical.PropClass, request.Patch.Visibility)
	applyAppleTextPatch(selected, ical.PropTransparency, request.Patch.Transparency)
	if request.Patch.Start.Present {
		if request.Patch.Start.Null {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(fmt.Errorf("start cannot be null")))
		}
		if err := setAppleEventTimeV2(selected, ical.PropDateTimeStart, request.Patch.Start.Value); err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(err))
		}
	}
	if request.Patch.End.Present {
		if request.Patch.End.Null {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(fmt.Errorf("end cannot be null")))
		}
		if err := setAppleEventTimeV2(selected, ical.PropDateTimeEnd, request.Patch.End.Value); err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(err))
		}
	}
	if request.Patch.Recurrence.Present {
		if request.Scope != calendar.ScopeSeries {
			return nil, calendar.DefinitiveNoDispatch(unsupportedApple("single Apple instances cannot carry recurrence rules"))
		}
		if err := setAppleRecurrence(selected, request.Patch.Recurrence.Value); err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(err))
		}
	}
	if id := calendar.GatewayUpdateDispatchID(ctx); id != "" {
		selected.Props.SetText(appleGatewayWriteProperty, id)
	}
	object, err := p.client.PutCalendarObject(ctx, path, objects[0].Data)
	if err != nil {
		return nil, err
	}
	resultID := object.Path
	if request.Scope == calendar.ScopeSingle {
		resultID = appleInstanceID(object.Path, *original)
	}
	result := appleEventV2(*selected, request.Ref.CalendarID, resultID, object.ETag)
	if request.Scope == calendar.ScopeSingle {
		result.RecurringEventID, result.OriginalStart, result.InstanceKind = object.Path, original, "exception"
	}
	return &calendar.OperationResult{Status: "completed", Event: &result}, nil
}

func (p *Provider) DeleteEventV2(ctx context.Context, request calendar.DeleteEventRequestV2) (*calendar.OperationResult, error) {
	if request.PreviewOnly {
		return nil, calendar.DefinitiveNoDispatch(unsupportedApple("preview is not available for this provider mutation"))
	}
	if request.Scope != calendar.ScopeSeries && request.Scope != calendar.ScopeSingle {
		return nil, calendar.DefinitiveNoDispatch(unsupportedApple("Apple V2 supports series and single-instance mutations"))
	}
	if request.ExpectedETag != "" {
		return nil, calendar.DefinitiveNoDispatch(unsupportedApple("Apple V2 optimistic locking is unavailable"))
	}
	eventID, original, err := splitAppleInstanceID(request.Ref.EventID)
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(invalidApple(err))
	}
	if request.Scope == calendar.ScopeSingle && original == nil {
		return nil, calendar.DefinitiveNoDispatch(invalidApple(fmt.Errorf("single-instance deletion requires an instance event id")))
	}
	path, err := appleObjectPath(request.Ref.CalendarID, eventID)
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(invalidApple(err))
	}
	if request.Scope == calendar.ScopeSeries {
		// Escape like RemoveAll does, so "#" or "%" in a decoded path reach
		// the same resource that will be deleted.
		object, notFound, malformed, _, err := p.fetchEventSyncObject(ctx, (&url.URL{Path: path}).EscapedPath(), "")
		if err != nil {
			return nil, calendar.DefinitiveNoDispatch(err)
		}
		if notFound {
			return nil, calendar.DefinitiveNoDispatch(notFoundApple(request.Ref))
		}
		if malformed || object == nil || object.Data == nil {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(fmt.Errorf("event %q could not be read before deletion", request.Ref.EventID)))
		}
		if appleHasScheduling(object.Data) {
			return nil, calendar.DefinitiveNoDispatch(errAppleScheduledEvent)
		}
		if err := p.client.RemoveAll(ctx, path); err != nil {
			return nil, err
		}
		return &calendar.OperationResult{Status: "completed"}, nil
	}
	objects, err := p.client.MultiGetCalendar(ctx, request.Ref.CalendarID, &caldav.CalendarMultiGet{Paths: []string{path}})
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(err)
	}
	if len(objects) == 0 {
		return nil, calendar.DefinitiveNoDispatch(notFoundApple(request.Ref))
	}
	if appleHasScheduling(objects[0].Data) {
		return nil, calendar.DefinitiveNoDispatch(errAppleScheduledEvent)
	}
	var master *ical.Event
	children := objects[0].Data.Children[:0]
	for _, child := range objects[0].Data.Children {
		if child.Name != ical.CompEvent {
			children = append(children, child)
			continue
		}
		event := ical.Event{Component: child}
		recurrenceID := event.Props.Get(ical.PropRecurrenceID)
		if recurrenceID == nil {
			master = &event
			children = append(children, child)
			continue
		}
		if !sameAppleEventTime(appleEventTimeV2(recurrenceID), *original) {
			children = append(children, child)
		}
	}
	if master == nil {
		return nil, calendar.DefinitiveNoDispatch(notFoundApple(request.Ref))
	}
	exdate := ical.NewProp(ical.PropExceptionDates)
	if original.IsAllDay() {
		parsed, err := time.Parse(calendar.DateLayout, original.Date)
		if err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(fmt.Errorf("parse all-day exception date: %w", err)))
		}
		exdate.SetDate(parsed)
	} else {
		parsed, err := original.Instant()
		if err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidApple(fmt.Errorf("parse exception date: %w", err)))
		}
		if original.TimeZone != "UTC" {
			location, err := time.LoadLocation(original.TimeZone)
			if err != nil {
				return nil, calendar.DefinitiveNoDispatch(invalidApple(fmt.Errorf("load exception time zone: %w", err)))
			}
			parsed = parsed.In(location)
			exdate.Params.Set("TZID", original.TimeZone)
		}
		exdate.SetDateTime(parsed)
	}
	master.Props.Add(exdate)
	objects[0].Data.Children = children
	if _, err := p.client.PutCalendarObject(ctx, path, objects[0].Data); err != nil {
		return nil, err
	}
	return &calendar.OperationResult{Status: "completed"}, nil
}

func notFoundApple(ref calendar.EventRef) error {
	return &calendar.APIError{Code: calendar.ErrorNotFound, Message: "event not found", Provider: "apple", CalendarID: ref.CalendarID, EventID: ref.EventID}
}

func validateAppleWrite(event calendar.EventCreateV2) error {
	if len(event.Attendees) > 0 {
		return unsupportedApple("Apple V2 attendee writes are disabled because scheduling notifications cannot be suppressed reliably")
	}
	if event.Reminders != nil || len(event.Attachments) > 0 || event.ColorID != "" || event.Conference != nil || event.GuestPermissions != nil || event.Google != nil {
		return unsupportedApple("the event contains fields not supported safely by Apple V2")
	}
	return nil
}

func appleEventFromCreate(uid string, input calendar.EventCreateV2) (*ical.Event, error) {
	event := ical.NewEvent()
	event.Props.SetText(ical.PropUID, uid)
	event.Props.SetText(ical.PropSummary, input.Title)
	if err := setAppleEventTimeV2(event, ical.PropDateTimeStart, input.Start); err != nil {
		return nil, err
	}
	if err := setAppleEventTimeV2(event, ical.PropDateTimeEnd, input.End); err != nil {
		return nil, err
	}
	if input.Description != "" {
		event.Props.SetText(ical.PropDescription, input.Description)
	}
	if input.Location != "" {
		event.Props.SetText(ical.PropLocation, input.Location)
	}
	if input.Visibility != "" {
		event.Props.SetText(ical.PropClass, input.Visibility)
	}
	if input.Transparency != "" {
		event.Props.SetText(ical.PropTransparency, input.Transparency)
	}
	if input.SyncMarker != nil {
		event.Props.SetText(appleSyncMarkerProperty, calendar.SyncMarkerValue(input.SyncMarker.RuleID, input.SyncMarker.SourceEventID))
	}
	if input.GatewayWriteID != "" {
		event.Props.SetText(appleGatewayWriteProperty, input.GatewayWriteID)
	}
	if err := setAppleRecurrence(event, input.Recurrence); err != nil {
		return nil, err
	}
	return event, nil
}

func setAppleEventTimeV2(event *ical.Event, name string, value calendar.EventTime) error {
	if err := value.Validate(); err != nil {
		return err
	}
	if value.IsAllDay() {
		parsed, _ := time.Parse(calendar.DateLayout, value.Date)
		event.Props.SetDate(name, parsed)
		return nil
	}
	parsed, _ := value.Instant()
	location, _ := time.LoadLocation(value.TimeZone)
	event.Props.SetDateTime(name, parsed.In(location))
	prop := event.Props.Get(name)
	if value.TimeZone != "UTC" {
		prop.Params.Set("TZID", value.TimeZone)
	}
	return nil
}

func setAppleRecurrence(event *ical.Event, lines []string) error {
	if err := calendar.ValidateRecurrence(lines); err != nil {
		return err
	}
	for _, name := range []string{ical.PropRecurrenceRule, ical.PropRecurrenceDates, ical.PropExceptionDates} {
		event.Props.Del(name)
	}
	for _, line := range lines {
		name, value, _ := strings.Cut(line, ":")
		parts := strings.Split(name, ";")
		property := strings.ToUpper(parts[0])
		prop := ical.NewProp(property)
		prop.Value = value
		for _, parameter := range parts[1:] {
			key, values, ok := strings.Cut(parameter, "=")
			if !ok {
				return fmt.Errorf("malformed recurrence parameter %q", parameter)
			}
			for _, item := range strings.Split(values, ",") {
				prop.Params.Add(key, item)
			}
		}
		event.Props.Add(prop)
	}
	return nil
}

func appleEventV2(event ical.Event, calendarID, path, etag string) calendar.EventV2 {
	uid, _ := event.Props.Text(ical.PropUID)
	title, _ := event.Props.Text(ical.PropSummary)
	description, _ := event.Props.Text(ical.PropDescription)
	location, _ := event.Props.Text(ical.PropLocation)
	visibility, _ := event.Props.Text(ical.PropClass)
	transparency, _ := event.Props.Text(ical.PropTransparency)
	status, _ := event.Props.Text(ical.PropStatus)
	result := calendar.EventV2{ID: path, CalendarID: calendarID, ICalUID: uid, ETag: etag, Title: title, Description: description, Location: location, Visibility: visibility, Transparency: transparency, Status: status, Start: appleEventTimeV2(event.Props.Get(ical.PropDateTimeStart)), End: appleEventTimeV2(event.Props.Get(ical.PropDateTimeEnd))}
	// RFC 5545 permits DURATION or an implicit end when DTEND is absent.
	// Preserve malformed explicit ends as errors rather than replacing them.
	if event.Props.Get(ical.PropDateTimeEnd) == nil && result.Start.Validate() == nil {
		if end, err := event.DateTimeEnd(nil); err == nil && !end.IsZero() {
			result.End = appleTimeLikeMaster(end, result.Start)
		}
	}
	for _, name := range []string{ical.PropRecurrenceRule, ical.PropRecurrenceDates, ical.PropExceptionDates} {
		for _, prop := range event.Props.Values(name) {
			result.Recurrence = append(result.Recurrence, recurrenceLine(&prop))
		}
	}
	for _, attendee := range parseAttendees(event) {
		result.Attendees = append(result.Attendees, calendar.AttendeeV2{PersonV2: calendar.PersonV2{Email: attendee.Email, Name: attendee.Name}, Status: attendee.Status, Optional: attendee.Optional})
	}
	return result
}

func recurrenceLine(prop *ical.Prop) string {
	name := prop.Name
	keys := make([]string, 0, len(prop.Params))
	for key := range prop.Params {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		name += ";" + key + "=" + strings.Join(prop.Params.Values(key), ",")
	}
	return name + ":" + prop.Value
}

func appleEventTimeV2(prop *ical.Prop) calendar.EventTime {
	if prop == nil {
		return calendar.EventTime{}
	}
	value, err := prop.DateTime(nil)
	if err != nil {
		return calendar.EventTime{}
	}
	if prop.ValueType() == ical.ValueDate {
		return calendar.EventTime{Date: value.Format(calendar.DateLayout)}
	}
	zone := prop.Params.Get("TZID")
	if zone == "" {
		zone = "UTC"
	}
	if location, err := time.LoadLocation(zone); err == nil {
		value = value.In(location)
	}
	return calendar.EventTime{DateTime: value.Format(time.RFC3339), TimeZone: zone}
}
func applyAppleTextPatch(event *ical.Event, name string, patch calendar.PatchField[string]) {
	if !patch.Present {
		return
	}
	if patch.Null || patch.Value == "" {
		event.Props.Del(name)
	} else {
		event.Props.SetText(name, patch.Value)
	}
}

var _ calendar.EventProviderV2 = (*Provider)(nil)
var _ calendar.InstanceProviderV2 = (*Provider)(nil)

func invalidApple(err error) *calendar.APIError {
	return &calendar.APIError{Code: calendar.ErrorInvalidArgument, Message: err.Error(), Provider: "apple", Cause: err}
}

// errAppleScheduledEvent refuses mutations of iCloud events that carry
// scheduling data: iCloud emails attendees (or the organizer) about any change
// to such an event, and CalDAV offers no reliable way to suppress it.
var errAppleScheduledEvent = unsupportedApple("Apple V2 cannot change or delete events with attendees or an organizer without notifying them")

func appleHasScheduling(container *ical.Calendar) bool {
	if container == nil {
		return false
	}
	for _, event := range container.Events() {
		if event.Props.Get(ical.PropAttendee) != nil || event.Props.Get(ical.PropOrganizer) != nil {
			return true
		}
	}
	return false
}

func unsupportedApple(message string) *calendar.APIError {
	return &calendar.APIError{Code: calendar.ErrorUnsupportedCapability, Message: message, Provider: "apple"}
}

var _ calendar.EventProviderV2 = (*Provider)(nil)
