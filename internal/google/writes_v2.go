package google

import (
	"context"
	"fmt"
	"strings"
	"time"

	gcal "google.golang.org/api/calendar/v3"

	"calendar-mcp/internal/calendar"
)

// SupportsNoAttendeeMutations advertises a restrictive sync-only contract.
// Events with partial attendee data or unconfirmed ownership are blocked.
func (p *Provider) SupportsNoAttendeeMutations() bool { return true }

func validateGoogleNoAttendeeTarget(event *gcal.Event, expectedETag string) (string, error) {
	if event == nil || event.AttendeesOmitted || len(event.Attendees) != 0 || event.Organizer == nil || !event.Organizer.Self || event.Etag == "" {
		return "", unsupportedGoogle("safe sync requires a complete empty attendee list, confirmed organizer and ETag")
	}
	// Full PUT would resend conference/special-event state with effects the
	// no-invite contract cannot establish; preserve such targets untouched.
	if event.EventType != "default" || event.ConferenceData != nil || event.HangoutLink != "" || event.OutOfOfficeProperties != nil || event.FocusTimeProperties != nil || event.WorkingLocationProperties != nil || event.BirthdayProperties != nil {
		return "", unsupportedGoogle("safe sync requires a confirmed default event without conferencing")
	}
	// A series master can have exceptions with guests even when the master
	// attendee list is empty. An instance is also not a standalone copy.
	if len(event.Recurrence) != 0 || event.RecurringEventId != "" || event.OriginalStartTime != nil {
		return "", unsupportedGoogle("safe sync cannot mutate recurring series or instances")
	}
	if expectedETag != "" && expectedETag != event.Etag {
		return "", &calendar.APIError{Code: calendar.ErrorConflict, Message: "target event changed since preflight", Provider: "google"}
	}
	return event.Etag, nil
}

// validateGoogleSyncOwnership checks private marker and the previously
// confirmed ETag on the same fetched representation used for If-Match.
func validateGoogleSyncOwnership(event *gcal.Event, marker *calendar.SyncMarker, expectedETag string) error {
	if marker == nil {
		return nil
	}
	if marker.RuleID == "" || marker.SourceEventID == "" || expectedETag == "" || event == nil || event.ExtendedProperties == nil || event.ExtendedProperties.Private == nil {
		return unsupportedGoogle("safe cache sync requires a confirmed marker and ETag")
	}
	properties := event.ExtendedProperties.Private
	if properties["calendar_sync_rule"] != marker.RuleID || properties["calendar_source_event"] != marker.SourceEventID || event.Etag != expectedETag {
		return &calendar.APIError{Code: calendar.ErrorConflict, Message: "target ownership or version changed", Provider: "google"}
	}
	return nil
}

// validateGoogleSingleTarget refuses a single-scope write whose event ID names
// a recurring series: Google would apply it to every occurrence. Safe sync does
// not need it because validateGoogleNoAttendeeTarget already refuses series.
func validateGoogleSingleTarget(event *gcal.Event) error {
	if event != nil && len(event.Recurrence) != 0 {
		return invalidGoogleArgument(calendar.ErrSingleScopeOnSeries)
	}
	// Google guarantees only the ID on a deleted event, so a cancelled event
	// without a parent may be a former series.
	if event == nil || event.Id == "" || event.Status == "cancelled" && event.RecurringEventId == "" {
		return invalidGoogleArgument(calendar.ErrSingleScopeUnknownTarget)
	}
	return nil
}

func (p *Provider) CreateEventV2(ctx context.Context, request calendar.CreateEventRequestV2) (*calendar.EventV2, error) {
	if request.RequireNoAttendees && (request.Notifications != calendar.NotificationsNone || len(request.Event.Attendees) != 0 || len(request.Event.Recurrence) != 0 || request.Event.Conference != nil) {
		return nil, calendar.DefinitiveNoDispatch(unsupportedGoogle("safe sync requires a standalone event without attendees or conferencing"))
	}
	if request.RequireNoAttendees && request.Event.Google != nil && (request.Event.Google.EventType != "" && request.Event.Google.EventType != "default" || len(request.Event.Google.OutOfOffice) != 0 || len(request.Event.Google.FocusTime) != 0 || len(request.Event.Google.WorkingLocation) != 0 || len(request.Event.Google.Birthday) != 0) {
		return nil, calendar.DefinitiveNoDispatch(unsupportedGoogle("safe sync supports only default standalone events"))
	}
	event, err := toGoogleEventV2(request.Event)
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(invalidGoogleArgument(err))
	}
	if err := validateGoogleEventType(event, true); err != nil {
		return nil, calendar.DefinitiveNoDispatch(invalidGoogleArgument(err))
	}
	sendUpdates, err := googleSendUpdates(request.Notifications)
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(err)
	}
	call := p.svc.Events.Insert(request.CalendarID, event).SendUpdates(sendUpdates)
	if len(event.Attachments) > 0 {
		call = call.SupportsAttachments(true)
	}
	if event.ConferenceData != nil {
		call = call.ConferenceDataVersion(1)
	}
	created, err := call.Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	result := fromGoogleEventV2(created, request.CalendarID, eventTimeZone(event.Start))
	return &result, nil
}

func (p *Provider) UpdateEventV2(ctx context.Context, request calendar.UpdateEventRequestV2) (*calendar.OperationResult, error) {
	if request.ExpectedSyncMarker != nil && !request.RequireNoAttendees {
		return nil, calendar.DefinitiveNoDispatch(unsupportedGoogle("safe cache sync requires attendee protection"))
	}
	if request.PreviewOnly {
		return nil, calendar.DefinitiveNoDispatch(unsupportedGoogle("preview is not available for this provider mutation"))
	}
	if request.Scope == calendar.ScopeFollowing {
		return nil, calendar.DefinitiveNoDispatch(unsupportedGoogle("following updates require the recoverable split-series workflow"))
	}
	if request.RequireNoAttendees && (request.Notifications != calendar.NotificationsNone || request.Patch.Attendees.Present || request.Patch.Recurrence.Present || request.Patch.Conference.Present || request.Patch.Google.Present || request.Patch.GuestPermissions.Present) {
		return nil, calendar.DefinitiveNoDispatch(unsupportedGoogle("safe sync forbids attendee, recurrence, conferencing and special event changes"))
	}
	sendUpdates, err := googleSendUpdates(request.Notifications)
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(err)
	}
	existing, err := p.svc.Events.Get(request.Ref.CalendarID, request.Ref.EventID).Context(ctx).Do()
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(err)
	}
	if err = validateGoogleSyncOwnership(existing, request.ExpectedSyncMarker, request.ExpectedETag); err != nil {
		return nil, calendar.DefinitiveNoDispatch(err)
	}
	if request.RequireNoAttendees {
		if request.Notifications != calendar.NotificationsNone || request.Patch.Attendees.Present {
			return nil, calendar.DefinitiveNoDispatch(unsupportedGoogle("safe sync forbids attendee changes and requires notifications disabled"))
		}
		etag, err := validateGoogleNoAttendeeTarget(existing, request.ExpectedETag)
		if err != nil {
			return nil, calendar.DefinitiveNoDispatch(err)
		}
		request.ExpectedETag = etag
	} else if request.Scope == calendar.ScopeSingle {
		// The write below falls back to this read's ETag for If-Match.
		if err := validateGoogleSingleTarget(existing); err != nil {
			return nil, calendar.DefinitiveNoDispatch(err)
		}
	}
	if request.Patch.MirrorMeeting != nil {
		if !request.RequireNoAttendees || request.ExpectedSyncMarker == nil || request.Notifications != calendar.NotificationsNone {
			return nil, calendar.DefinitiveNoDispatch(unsupportedGoogle("managed meeting update requires safe sync ownership"))
		}
		meeting := request.Patch.MirrorMeeting
		// Validate the destination marker even when an explicit source body
		// replaces it, so malformed state never gets silently discarded.
		if _, err := calendar.MergeMirrorMeeting(existing.Description, ""); err != nil {
			return nil, calendar.DefinitiveNoDispatch(err)
		}
		body := existing.Description
		if request.Patch.Description.Present {
			body = request.Patch.Description.Value
			if request.Patch.Description.Null {
				body = ""
			}
			if calendar.HasMirrorMeetingMarker(body) {
				return nil, calendar.DefinitiveNoDispatch(calendar.ErrMeetingMarkerAmbiguous)
			}
		}
		var merged string
		var mergeErr error
		if meeting.Known {
			merged, mergeErr = calendar.MergeMirrorMeeting(body, meeting.URL)
		} else if request.Patch.Description.Present {
			merged, mergeErr = calendar.PreserveMirrorMeeting(body, existing.Description)
		} else {
			merged = body
		}
		if mergeErr != nil {
			return nil, calendar.DefinitiveNoDispatch(mergeErr)
		}
		if request.Patch.Description.Present || merged != existing.Description {
			request.Patch.Description = calendar.PatchField[string]{Present: true, Value: merged}
		}
	}
	if err := validateGooglePatchForEventType(existing, request.Patch); err != nil {
		return nil, calendar.DefinitiveNoDispatch(invalidGoogleArgument(err))
	}
	if err := applyGooglePatch(existing, request.Patch); err != nil {
		return nil, calendar.DefinitiveNoDispatch(invalidGoogleArgument(err))
	}
	if err := validateGoogleEventType(existing, false); err != nil {
		return nil, calendar.DefinitiveNoDispatch(invalidGoogleArgument(err))
	}
	prepareGoogleRemindersForWrite(existing.Reminders)
	setGatewayWriteMarker(existing, calendar.GatewayUpdateDispatchID(ctx))

	call := p.svc.Events.Update(request.Ref.CalendarID, request.Ref.EventID, existing).SendUpdates(sendUpdates)
	etag := request.ExpectedETag
	if etag == "" {
		etag = existing.Etag
	}
	if etag != "" {
		call.Header().Set("If-Match", etag)
	}
	if request.Patch.Attachments.Present || len(existing.Attachments) > 0 {
		call = call.SupportsAttachments(true)
	}
	if request.Patch.Conference.Present || existing.ConferenceData != nil {
		call = call.ConferenceDataVersion(1)
	}
	updated, err := call.Context(ctx).Do()
	if err != nil {
		return nil, rejectedWrite(err)
	}
	result := fromGoogleEventV2(updated, request.Ref.CalendarID, eventTimeZone(existing.Start))
	return &calendar.OperationResult{Status: "completed", Event: &result}, nil
}

func (p *Provider) DeleteEventV2(ctx context.Context, request calendar.DeleteEventRequestV2) (*calendar.OperationResult, error) {
	if request.ExpectedSyncMarker != nil && !request.RequireNoAttendees {
		return nil, calendar.DefinitiveNoDispatch(unsupportedGoogle("safe cache sync requires attendee protection"))
	}
	if request.PreviewOnly {
		return nil, calendar.DefinitiveNoDispatch(unsupportedGoogle("preview is not available for this provider mutation"))
	}
	if request.Scope == calendar.ScopeFollowing {
		return nil, calendar.DefinitiveNoDispatch(unsupportedGoogle("following deletes require the recoverable split-series workflow"))
	}
	sendUpdates, err := googleSendUpdates(request.Notifications)
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(err)
	}
	if request.RequireNoAttendees {
		if request.Notifications != calendar.NotificationsNone {
			return nil, calendar.DefinitiveNoDispatch(unsupportedGoogle("safe sync requires notifications disabled"))
		}
		existing, err := p.svc.Events.Get(request.Ref.CalendarID, request.Ref.EventID).Context(ctx).Do()
		if err != nil {
			return nil, calendar.DefinitiveNoDispatch(err)
		}
		if err = validateGoogleSyncOwnership(existing, request.ExpectedSyncMarker, request.ExpectedETag); err != nil {
			return nil, calendar.DefinitiveNoDispatch(err)
		}
		etag, err := validateGoogleNoAttendeeTarget(existing, request.ExpectedETag)
		if err != nil {
			return nil, calendar.DefinitiveNoDispatch(err)
		}
		request.ExpectedETag = etag
	} else if request.Scope == calendar.ScopeSingle {
		existing, err := p.svc.Events.Get(request.Ref.CalendarID, request.Ref.EventID).Context(ctx).Do()
		if err != nil {
			return nil, calendar.DefinitiveNoDispatch(err)
		}
		if err := validateGoogleSingleTarget(existing); err != nil {
			return nil, calendar.DefinitiveNoDispatch(err)
		}
		// Bind the delete to the version whose type was just checked.
		if request.ExpectedETag == "" {
			request.ExpectedETag = existing.Etag
		}
	}
	call := p.svc.Events.Delete(request.Ref.CalendarID, request.Ref.EventID).SendUpdates(sendUpdates)
	if request.ExpectedETag != "" {
		call.Header().Set("If-Match", request.ExpectedETag)
	}
	if err := call.Context(ctx).Do(); err != nil {
		return nil, rejectedWrite(err)
	}
	return &calendar.OperationResult{Status: "completed"}, nil
}

func googleSendUpdates(policy calendar.NotificationPolicy) (string, error) {
	switch policy {
	case "", calendar.NotificationsNone:
		return "none", nil
	case calendar.NotificationsExternalOnly:
		return "externalOnly", nil
	case calendar.NotificationsAll:
		return "all", nil
	default:
		return "", invalidGoogleArgument(fmt.Errorf("unsupported notification policy %q", policy))
	}
}

func applyGooglePatch(event *gcal.Event, patch calendar.EventPatchV2) error {
	originalType := normalizedGoogleEventType(event.EventType)
	startChanged := patch.Start.Present
	endChanged := patch.End.Present

	applyStringPatch(&event.Summary, patch.Title, event, "Summary")
	applyStringPatch(&event.Description, patch.Description, event, "Description")
	applyStringPatch(&event.Location, patch.Location, event, "Location")
	applyDefaultablePatch(&event.Visibility, patch.Visibility)
	applyDefaultablePatch(&event.Transparency, patch.Transparency)
	applyDefaultablePatch(&event.ColorId, patch.ColorID)

	if patch.Start.Present {
		if patch.Start.Null {
			return fmt.Errorf("start cannot be null")
		}
		value, err := toGoogleEventTimeV2(patch.Start.Value)
		if err != nil {
			return fmt.Errorf("invalid start: %w", err)
		}
		event.Start = value
	}
	if patch.End.Present {
		if patch.End.Null {
			return fmt.Errorf("end cannot be null")
		}
		value, err := toGoogleEventTimeV2(patch.End.Value)
		if err != nil {
			return fmt.Errorf("invalid end: %w", err)
		}
		event.End = value
	}
	if event.Start == nil || event.End == nil {
		return fmt.Errorf("start and end are required")
	}
	if startChanged != endChanged && event.Start.Date != "" != (event.End.Date != "") {
		return fmt.Errorf("changing between all-day and timed events requires both start and end")
	}
	start := fromGoogleEventTime(event.Start, eventTimeZone(event.Start))
	end := fromGoogleEventTime(event.End, eventTimeZone(event.End))
	if err := calendar.ValidateEventTimeRangeV2(start, end); err != nil {
		return err
	}

	if patch.Recurrence.Present {
		if patch.Recurrence.Null {
			event.Recurrence = nil
			event.NullFields = appendField(event.NullFields, "Recurrence")
		} else {
			if err := calendar.ValidateRecurrence(patch.Recurrence.Value); err != nil {
				return err
			}
			event.Recurrence = append([]string(nil), patch.Recurrence.Value...)
			if len(event.Recurrence) == 0 {
				event.ForceSendFields = appendField(event.ForceSendFields, "Recurrence")
			}
		}
	}
	if patch.Attendees.Present {
		if patch.Attendees.Null {
			event.Attendees = nil
			event.NullFields = appendField(event.NullFields, "Attendees")
		} else {
			event.Attendees = toGoogleAttendeesV2(patch.Attendees.Value)
			if len(event.Attendees) == 0 {
				event.ForceSendFields = appendField(event.ForceSendFields, "Attendees")
			}
		}
	}
	if patch.Reminders.Present {
		if patch.Reminders.Null {
			event.Reminders = nil
			event.NullFields = appendField(event.NullFields, "Reminders")
		} else {
			event.Reminders = toGoogleReminders(&patch.Reminders.Value)
		}
	}
	if patch.Attachments.Present {
		if patch.Attachments.Null {
			event.Attachments = nil
			event.NullFields = appendField(event.NullFields, "Attachments")
		} else {
			event.Attachments = toGoogleAttachments(patch.Attachments.Value)
			if len(event.Attachments) == 0 {
				event.ForceSendFields = appendField(event.ForceSendFields, "Attachments")
			}
		}
	}
	if patch.Conference.Present {
		if patch.Conference.Null {
			event.ConferenceData = nil
			event.NullFields = appendField(event.NullFields, "ConferenceData")
		} else {
			event.ConferenceData = toGoogleConference(&patch.Conference.Value)
		}
	}
	if patch.GuestPermissions.Present {
		if patch.GuestPermissions.Null {
			event.GuestsCanInviteOthers = nil
			event.GuestsCanModify = false
			event.GuestsCanSeeOtherGuests = nil
			event.NullFields = appendField(event.NullFields, "GuestsCanInviteOthers")
			event.ForceSendFields = appendField(event.ForceSendFields, "GuestsCanModify")
			event.NullFields = appendField(event.NullFields, "GuestsCanSeeOtherGuests")
		} else {
			value := patch.GuestPermissions.Value
			event.GuestsCanInviteOthers = boolPointer(value.CanInviteOthers)
			event.GuestsCanModify = value.CanModify
			event.GuestsCanSeeOtherGuests = boolPointer(value.CanSeeOthers)
			event.ForceSendFields = appendField(event.ForceSendFields, "GuestsCanModify")
		}
	}
	if patch.Google.Present {
		if patch.Google.Null {
			event.ExtendedProperties = nil
			event.NullFields = appendField(event.NullFields, "ExtendedProperties")
		} else {
			value := patch.Google.Value
			if value.EventType != "" && normalizedGoogleEventType(value.EventType) != originalType {
				return fmt.Errorf("google event_type is immutable after creation")
			}
			event.ExtendedProperties = &gcal.EventExtendedProperties{Private: cloneMap(value.PrivateProperties), Shared: cloneMap(value.SharedProperties)}
			if err := decodeStructMap(value.Birthday, &event.BirthdayProperties); err != nil {
				return fmt.Errorf("birthday properties: %w", err)
			}
			if err := decodeStructMap(value.FocusTime, &event.FocusTimeProperties); err != nil {
				return fmt.Errorf("focus time properties: %w", err)
			}
			if err := decodeStructMap(value.OutOfOffice, &event.OutOfOfficeProperties); err != nil {
				return fmt.Errorf("out of office properties: %w", err)
			}
			if err := decodeStructMap(value.WorkingLocation, &event.WorkingLocationProperties); err != nil {
				return fmt.Errorf("working location properties: %w", err)
			}
		}
	}
	return nil
}

func applyStringPatch(target *string, patch calendar.PatchField[string], event *gcal.Event, field string) {
	if !patch.Present {
		return
	}
	*target = patch.Value
	if patch.Null {
		*target = ""
		event.NullFields = appendField(event.NullFields, field)
	} else if patch.Value == "" {
		event.ForceSendFields = appendField(event.ForceSendFields, field)
	}
}

// applyDefaultablePatch handles fields whose empty value means "use the
// default" (visibility, transparency, colorId). Google rejects an explicit
// empty string for them with 400 badRequest, so an empty or null patch clears
// the field and leaves it out of the full-resource update, which resets it.
func applyDefaultablePatch(target *string, patch calendar.PatchField[string]) {
	if !patch.Present {
		return
	}
	if patch.Null {
		*target = ""
		return
	}
	*target = patch.Value
}

func validateGoogleEventType(event *gcal.Event, creating bool) error {
	typeName := normalizedGoogleEventType(event.EventType)
	switch typeName {
	case "default":
		return nil
	case "fromGmail":
		if creating {
			return fmt.Errorf("fromGmail events cannot be created")
		}
		return nil
	case "birthday":
		if event.BirthdayProperties == nil {
			return fmt.Errorf("birthday events require birthday properties")
		}
		if creating && (event.BirthdayProperties.Contact != "" || event.BirthdayProperties.CustomTypeName != "") {
			return fmt.Errorf("birthday contact and customTypeName are read-only")
		}
		if creating && event.BirthdayProperties.Type != "" && event.BirthdayProperties.Type != "birthday" {
			return fmt.Errorf("only birthday type can be created")
		}
		if event.Start == nil || event.End == nil || event.Start.Date == "" || event.End.Date == "" {
			return fmt.Errorf("birthday events must be all-day")
		}
		start, startErr := time.Parse(calendar.DateLayout, event.Start.Date)
		end, endErr := time.Parse(calendar.DateLayout, event.End.Date)
		if startErr != nil || endErr != nil || !end.Equal(start.AddDate(0, 0, 1)) {
			return fmt.Errorf("birthday events must span exactly one day")
		}
		if !hasYearlyRule(event.Recurrence) {
			return fmt.Errorf("birthday events require an annual RRULE")
		}
		if event.Visibility != "" && event.Visibility != "private" {
			return fmt.Errorf("birthday events must use private visibility")
		}
		if event.Transparency != "" && event.Transparency != "transparent" {
			return fmt.Errorf("birthday events must be transparent")
		}
	case "focusTime", "outOfOffice":
		if event.Start == nil || event.End == nil || event.Start.DateTime == "" || event.End.DateTime == "" {
			return fmt.Errorf("%s events must be timed", typeName)
		}
		if typeName == "focusTime" && event.FocusTimeProperties == nil {
			return fmt.Errorf("focusTime events require focus time properties")
		}
		if typeName == "outOfOffice" && event.OutOfOfficeProperties == nil {
			return fmt.Errorf("outOfOffice events require out of office properties")
		}
		if event.Transparency != "" && event.Transparency != "opaque" {
			return fmt.Errorf("%s events must be opaque", typeName)
		}
	case "workingLocation":
		if event.WorkingLocationProperties == nil || event.WorkingLocationProperties.Type == "" {
			return fmt.Errorf("workingLocation events require properties.type")
		}
		switch event.WorkingLocationProperties.Type {
		case "homeOffice", "officeLocation", "customLocation":
		default:
			return fmt.Errorf("invalid workingLocation properties.type %q", event.WorkingLocationProperties.Type)
		}
		if event.Start == nil || event.End == nil {
			return fmt.Errorf("workingLocation events require start and end")
		}
		if event.Start.Date != "" {
			start, startErr := time.Parse(calendar.DateLayout, event.Start.Date)
			end, endErr := time.Parse(calendar.DateLayout, event.End.Date)
			if startErr != nil || endErr != nil || !end.Equal(start.AddDate(0, 0, 1)) {
				return fmt.Errorf("all-day workingLocation events must span exactly one day")
			}
		}
		if event.Visibility != "" && event.Visibility != "public" {
			return fmt.Errorf("workingLocation events must use public visibility")
		}
		if event.Transparency != "" && event.Transparency != "transparent" {
			return fmt.Errorf("workingLocation events must be transparent")
		}
	default:
		return fmt.Errorf("unsupported google event_type %q", event.EventType)
	}
	return nil
}

func validateGooglePatchForEventType(event *gcal.Event, patch calendar.EventPatchV2) error {
	typeName := normalizedGoogleEventType(event.EventType)
	if typeName == "fromGmail" {
		if patch.Title.Present || patch.Description.Present || patch.Location.Present || patch.Start.Present || patch.End.Present || patch.Recurrence.Present || patch.Attendees.Present || patch.Attachments.Present || patch.Conference.Present || patch.GuestPermissions.Present {
			return fmt.Errorf("fromGmail updates are limited to color, reminders, visibility, transparency, and extended properties")
		}
	}
	if patch.Google.Present && !patch.Google.Null {
		value := patch.Google.Value
		if typeName == "birthday" && value.Birthday != nil {
			return fmt.Errorf("birthday properties are immutable after creation")
		}
		if typeName == "fromGmail" && (value.EventType != "" || value.Birthday != nil || value.FocusTime != nil || value.OutOfOffice != nil || value.WorkingLocation != nil) {
			return fmt.Errorf("fromGmail special event properties are immutable")
		}
	}
	return nil
}

func normalizedGoogleEventType(value string) string {
	if value == "" {
		return "default"
	}
	return value
}

func hasYearlyRule(recurrence []string) bool {
	for _, rule := range recurrence {
		upper := strings.ToUpper(rule)
		if strings.HasPrefix(upper, "RRULE:") && strings.Contains(upper, "FREQ=YEARLY") {
			return true
		}
	}
	return false
}

func eventTimeZone(value *gcal.EventDateTime) string {
	if value == nil {
		return ""
	}
	return value.TimeZone
}

func appendField(values []string, field string) []string {
	for _, value := range values {
		if value == field {
			return values
		}
	}
	return append(values, field)
}

func invalidGoogleArgument(err error) *calendar.APIError {
	return &calendar.APIError{Code: calendar.ErrorInvalidArgument, Message: err.Error(), Provider: "google", Cause: err}
}

func unsupportedGoogle(message string) *calendar.APIError {
	return &calendar.APIError{Code: calendar.ErrorUnsupportedCapability, Message: message, Provider: "google"}
}
