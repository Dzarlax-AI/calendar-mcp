package microsoft

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"calendar-mcp/internal/calendar"
)

const microsoftSyncMarkerProperty = "String {8ECCC264-6887-4EBE-992F-8888D0AB112E} Name CalendarMcpSyncMarker"

// Graph event update/delete documentation does not establish conditional
// write semantics strong enough for the no-invite fence. Until independently
// verified, the combined sync capability remains unavailable.
func (p *Provider) SupportsNoAttendeeMutations() bool { return false }

func (p *Provider) Capabilities(ctx context.Context, calendarID string) (calendar.CalendarCapabilities, error) {
	var metadata struct {
		CanEdit bool `json:"canEdit"`
	}
	path := fmt.Sprintf("/me/calendars/%s?$select=canEdit", url.PathEscape(calendarID))
	if err := p.getWithParamsAndHeaders(ctx, path, nil, nil, &metadata); err != nil {
		return calendar.CalendarCapabilities{}, err
	}
	return graphCapabilities(metadata.CanEdit), nil
}

func graphCapabilities(canEdit bool) calendar.CalendarCapabilities {
	return calendar.CalendarCapabilities{
		ReadOnly:             !canEdit,
		Operations:           calendar.OperationCapabilities{List: true, Get: true, Create: canEdit, Update: canEdit, Delete: canEdit},
		Fields:               calendar.FieldCapabilities{Recurrence: true, Conferencing: true, OptimisticLocking: true},
		MutationScopes:       []calendar.MutationScope{calendar.ScopeSeries, calendar.ScopeSingle},
		NotificationPolicies: []calendar.NotificationPolicy{calendar.NotificationsNone, calendar.NotificationsAll},
		EventTypes:           []string{"default"},
		Reasons: map[string]string{
			"recurrence":    "Graph recurrence is read and written losslessly for representable daily, weekly, monthly, and yearly RRULE patterns; unsupported selectors are rejected before mutation",
			"notifications": "none is accepted only when the event has no attendees; Graph does not expose sendUpdates suppression",
		},
	}
}

func (p *Provider) ValidateRecurrenceWrite(lines []string, start calendar.EventTime) error {
	_, err := portableToGraphRecurrence(lines, start)
	return err
}

func (p *Provider) FindEventBySyncMarkerV2(ctx context.Context, calendarID, ruleID, sourceEventID string) (*calendar.EventV2, error) {
	want := calendar.SyncMarkerValue(ruleID, sourceEventID)
	path := fmt.Sprintf("/me/calendars/%s/events", url.PathEscape(calendarID))
	filter := fmt.Sprintf("singleValueExtendedProperties/Any(ep: ep/id eq '%s' and ep/value eq '%s')", microsoftSyncMarkerProperty, want)
	params := url.Values{"$filter": {filter}, "$top": {"2"}}
	next := p.baseURL + path + "?" + params.Encode()
	var found *calendar.EventV2
	seen := map[string]bool{}
	for next != "" {
		if seen[next] {
			return nil, fmt.Errorf("Graph pagination repeated next link")
		}
		if len(seen) >= 1000 {
			return nil, fmt.Errorf("Graph pagination exceeded page limit")
		}
		seen[next] = true
		var response struct {
			Value    []graphEvent `json:"value"`
			NextLink string       `json:"@odata.nextLink"`
		}
		if err := p.getURLWithHeaders(ctx, next, http.Header{"Prefer": {`outlook.timezone="UTC"`, `outlook.body-content-type="html"`}}, &response); err != nil {
			return nil, err
		}
		if response.Value == nil {
			return nil, fmt.Errorf("Graph event page is missing its value array")
		}
		for i := range response.Value {
			if found != nil {
				return nil, fmt.Errorf("multiple target events share the same sync marker")
			}
			converted, err := response.Value[i].toEventV2(calendarID)
			if err != nil {
				return nil, err
			}
			found = &converted
		}
		if response.NextLink != "" {
			if err := p.validateGraphPageURL(response.NextLink); err != nil {
				return nil, err
			}
		}
		next = response.NextLink
	}
	return found, nil
}

func (p *Provider) ListEventsV2(ctx context.Context, request calendar.ListEventsRequestV2) (calendar.Page[calendar.EventV2], error) {
	if request.View != "" && request.View != calendar.RecurrenceExpanded && request.View != calendar.RecurrenceBoth {
		return calendar.Page[calendar.EventV2]{}, unsupportedMicrosoft("Microsoft V2 supports expanded and both recurrence views")
	}
	path := fmt.Sprintf("/me/calendars/%s/calendarView", url.PathEscape(request.CalendarID))
	params := url.Values{"startDateTime": {request.Start.UTC().Format(time.RFC3339)}, "endDateTime": {request.End.UTC().Format(time.RFC3339)}, "$top": {strconv.FormatInt(msPageSize(request.MaxResults), 10)}}
	next := p.baseURL + path + "?" + params.Encode()
	if request.PageToken != "" {
		if err := p.validateGraphPageURL(request.PageToken); err != nil {
			return calendar.Page[calendar.EventV2]{}, invalidMicrosoft(err)
		}
		next = request.PageToken
	}
	var response struct {
		Value    []graphEvent `json:"value"`
		NextLink string       `json:"@odata.nextLink"`
	}
	if err := p.getURLWithHeaders(ctx, next, http.Header{"Prefer": {`outlook.timezone="UTC"`, `outlook.body-content-type="html"`}}, &response); err != nil {
		return calendar.Page[calendar.EventV2]{}, err
	}
	if response.Value == nil {
		return calendar.Page[calendar.EventV2]{}, fmt.Errorf("Graph event page is missing its value array")
	}
	if response.NextLink != "" {
		if err := p.validateGraphPageURL(response.NextLink); err != nil {
			return calendar.Page[calendar.EventV2]{}, err
		}
	}
	if request.View == calendar.RecurrenceBoth {
		seen := map[string]bool{next: true}
		for response.NextLink != "" {
			nextPage := response.NextLink
			if seen[nextPage] {
				return calendar.Page[calendar.EventV2]{}, fmt.Errorf("Graph pagination repeated next link")
			}
			if len(seen) >= 1000 {
				return calendar.Page[calendar.EventV2]{}, fmt.Errorf("Graph pagination exceeded page limit")
			}
			seen[nextPage] = true
			var following struct {
				Value    []graphEvent `json:"value"`
				NextLink string       `json:"@odata.nextLink"`
			}
			if err := p.getURLWithHeaders(ctx, nextPage, http.Header{"Prefer": {`outlook.timezone="UTC"`, `outlook.body-content-type="html"`}}, &following); err != nil {
				return calendar.Page[calendar.EventV2]{}, err
			}
			if following.Value == nil {
				return calendar.Page[calendar.EventV2]{}, fmt.Errorf("Graph event page is missing its value array")
			}
			if following.NextLink != "" {
				if err := p.validateGraphPageURL(following.NextLink); err != nil {
					return calendar.Page[calendar.EventV2]{}, err
				}
			}
			if request.GatewayCancellationInventory && len(response.Value)+len(following.Value) > 16000 {
				return calendar.Page[calendar.EventV2]{}, fmt.Errorf("Graph event snapshot exceeds its limit")
			}
			response.Value = append(response.Value, following.Value...)
			response.NextLink = following.NextLink
		}
	}
	items := make([]calendar.EventV2, 0, len(response.Value))
	masters := map[string]struct{}{}
	presentOccurrences := map[string]bool{}
	cancelledOccurrences := map[string]bool{}
	for i := range response.Value {
		item, err := response.Value[i].toEventV2(request.CalendarID)
		if err != nil {
			return calendar.Page[calendar.EventV2]{}, err
		}
		items = append(items, item)
		if occurrence := response.Value[i].OccurrenceID; occurrence != "" {
			presentOccurrences[occurrence] = true
			cancelledOccurrences[occurrence] = response.Value[i].IsCancelled
		}
		if response.Value[i].SeriesMasterID != "" {
			masters[response.Value[i].SeriesMasterID] = struct{}{}
		}
	}
	if request.View == calendar.RecurrenceBoth && request.GatewayCancellationInventory {
		series, verified, err := p.gatewayCancellationEvidence(ctx, request, masters, presentOccurrences, cancelledOccurrences)
		if err != nil {
			return calendar.Page[calendar.EventV2]{}, err
		}
		items = append(series, items...)
		return calendar.Page[calendar.EventV2]{Items: items, Complete: true, VerifiedCancellationSeries: verified}, nil
	}
	if request.View == calendar.RecurrenceBoth {
		ids := make([]string, 0, len(masters))
		for id := range masters {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		seriesItems := make([]calendar.EventV2, 0, len(masters))
		for _, masterID := range ids {
			master, err := p.getSeriesMaster(ctx, request.CalendarID, masterID)
			if err != nil {
				return calendar.Page[calendar.EventV2]{}, err
			}
			converted, err := master.toEventV2(request.CalendarID)
			if err != nil {
				return calendar.Page[calendar.EventV2]{}, err
			}
			seriesItems = append(seriesItems, converted)
			seen := map[string]bool{}
			for _, occurrenceID := range master.CancelledOccurrences {
				if seen[occurrenceID] {
					continue
				}
				seen[occurrenceID] = true
				cancelled, err := cancelledOccurrence(*master, request.CalendarID, occurrenceID)
				if err != nil {
					return calendar.Page[calendar.EventV2]{}, err
				}
				if eventTimeInWindow(cancelled.OriginalStart, request.Start, request.End) {
					cancelled.Visibility = master.Sensitivity
					seriesItems = append(seriesItems, cancelled)
				}
			}
		}
		items = append(seriesItems, items...)
	}
	return calendar.Page[calendar.EventV2]{Items: items, NextPageToken: response.NextLink, Complete: true}, nil
}

func (p *Provider) validateGraphPageURL(value string) error {
	pageURL, err := url.Parse(value)
	if err != nil || !pageURL.IsAbs() {
		return fmt.Errorf("invalid Graph page URL")
	}
	baseURL, err := url.Parse(p.baseURL)
	if err != nil {
		return fmt.Errorf("invalid Graph base URL")
	}
	if pageURL.Scheme != baseURL.Scheme || pageURL.Host != baseURL.Host {
		return fmt.Errorf("graph page URL points outside the configured API origin")
	}
	basePath := strings.TrimSuffix(baseURL.Path, "/")
	if basePath != "" && pageURL.Path != basePath && !strings.HasPrefix(pageURL.Path, basePath+"/") {
		return fmt.Errorf("graph page URL points outside the configured API path")
	}
	return nil
}

func (p *Provider) GetEventV2(ctx context.Context, ref calendar.EventRef) (*calendar.EventV2, error) {
	return p.getEventForScope(ctx, ref, "")
}

// validateGraphSingleTarget refuses a single-scope write whose event ID names
// a series master: Graph would apply it to every occurrence.
func validateGraphSingleTarget(event *graphEvent) error {
	if event.Type == "seriesMaster" || event.Recurrence != nil {
		return invalidMicrosoft(calendar.ErrSingleScopeOnSeries)
	}
	switch event.Type {
	case "singleInstance", "occurrence", "exception":
		return nil
	default:
		return invalidMicrosoft(calendar.ErrSingleScopeUnknownTarget)
	}
}

// getEventForScope reads an event and, for single scope, checks the raw Graph
// type before it is normalized away.
func (p *Provider) getEventForScope(ctx context.Context, ref calendar.EventRef, scope calendar.MutationScope) (*calendar.EventV2, error) {
	path := fmt.Sprintf("/me/calendars/%s/events/%s", url.PathEscape(ref.CalendarID), url.PathEscape(ref.EventID))
	var event graphEvent
	if err := p.getWithParamsAndHeaders(ctx, path, nil, http.Header{"Prefer": {`outlook.timezone="UTC"`, `outlook.body-content-type="html"`}}, &event); err != nil {
		return nil, err
	}
	if scope == calendar.ScopeSingle {
		if err := validateGraphSingleTarget(&event); err != nil {
			return nil, err
		}
	}
	result, err := event.toEventV2(ref.CalendarID)
	if err != nil {
		return nil, err
	}
	// Only an explicit attendee array on a full GET and a confirmed
	// organizer can attest participant visibility.
	result.AttendeesKnown = event.Attendees != nil && event.IsOrganizer != nil && *event.IsOrganizer
	return &result, nil
}

func (p *Provider) GetEventInstancesV2(ctx context.Context, request calendar.InstancesRequestV2) (calendar.Page[calendar.EventV2], error) {
	if request.Start.IsZero() || request.End.IsZero() || !request.End.After(request.Start) {
		return calendar.Page[calendar.EventV2]{}, invalidMicrosoft(fmt.Errorf("instances require a valid bounded start and end"))
	}
	path := fmt.Sprintf("/me/calendars/%s/events/%s/instances", url.PathEscape(request.Ref.CalendarID), url.PathEscape(request.Ref.EventID))
	params := url.Values{"startDateTime": {request.Start.UTC().Format(time.RFC3339)}, "endDateTime": {request.End.UTC().Format(time.RFC3339)}, "$top": {strconv.FormatInt(msPageSize(request.MaxResults), 10)}}
	next := p.baseURL + path + "?" + params.Encode()
	if request.PageToken != "" {
		if err := p.validateGraphPageURL(request.PageToken); err != nil {
			return calendar.Page[calendar.EventV2]{}, invalidMicrosoft(err)
		}
		next = request.PageToken
	}
	var response struct {
		Value    []graphEvent `json:"value"`
		NextLink string       `json:"@odata.nextLink"`
	}
	if err := p.getURLWithHeaders(ctx, next, http.Header{"Prefer": {`outlook.timezone="UTC"`, `outlook.body-content-type="html"`}}, &response); err != nil {
		return calendar.Page[calendar.EventV2]{}, err
	}
	if response.Value == nil {
		return calendar.Page[calendar.EventV2]{}, fmt.Errorf("Graph event page is missing its value array")
	}
	if response.NextLink != "" {
		if err := p.validateGraphPageURL(response.NextLink); err != nil {
			return calendar.Page[calendar.EventV2]{}, err
		}
	}
	items := make([]calendar.EventV2, 0, len(response.Value))
	for i := range response.Value {
		item, err := response.Value[i].toEventV2(request.Ref.CalendarID)
		if err != nil {
			return calendar.Page[calendar.EventV2]{}, err
		}
		items = append(items, item)
	}
	return calendar.Page[calendar.EventV2]{Items: items, NextPageToken: response.NextLink, Complete: true}, nil
}

func (p *Provider) CreateEventV2(ctx context.Context, request calendar.CreateEventRequestV2) (*calendar.EventV2, error) {
	if request.RequireNoAttendees {
		return nil, calendar.DefinitiveNoDispatch(unsupportedMicrosoft("safe sync create is unavailable until notification semantics are verified"))
	}
	if err := validateMicrosoftCreate(request.Event, request.Notifications); err != nil {
		return nil, calendar.DefinitiveNoDispatch(err)
	}
	body, err := toGraphCreateV2(request.Event)
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(invalidMicrosoft(err))
	}
	path := fmt.Sprintf("/me/calendars/%s/events", url.PathEscape(request.CalendarID))
	var created graphEvent
	if err := p.post(ctx, path, body, &created); err != nil {
		return nil, err
	}
	result, err := created.toEventV2(request.CalendarID)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

func (p *Provider) UpdateEventV2(ctx context.Context, request calendar.UpdateEventRequestV2) (*calendar.OperationResult, error) {
	if request.PreviewOnly {
		return nil, calendar.DefinitiveNoDispatch(unsupportedMicrosoft("preview is not available for this provider mutation"))
	}
	if request.RequireNoAttendees {
		return nil, calendar.DefinitiveNoDispatch(unsupportedMicrosoft("safe sync mutations are unavailable until conditional writes are verified"))
	}
	if request.Scope == calendar.ScopeFollowing {
		return nil, calendar.DefinitiveNoDispatch(unsupportedMicrosoft("following mutations are not supported by the Microsoft V2 adapter"))
	}
	if request.Patch.Reminders.Present || request.Patch.Attachments.Present || request.Patch.ColorID.Present || request.Patch.GuestPermissions.Present || request.Patch.Google.Present {
		return nil, calendar.DefinitiveNoDispatch(unsupportedMicrosoft("the patch contains fields not supported by the Microsoft V2 adapter"))
	}
	if request.Patch.Attendees.Present && request.Notifications != calendar.NotificationsAll {
		return nil, calendar.DefinitiveNoDispatch(unsupportedMicrosoft("Microsoft attendee changes require notification_policy=all"))
	}
	existing, err := p.getEventForScope(ctx, request.Ref, request.Scope)
	if err != nil {
		return nil, calendar.DefinitiveNoDispatch(err)
	}
	if request.Scope == calendar.ScopeSingle && request.ExpectedETag == "" {
		// Bind the write to the version whose type was just checked.
		request.ExpectedETag = existing.ETag
	}
	if request.Notifications == calendar.NotificationsNone && len(existing.Attendees) > 0 {
		return nil, calendar.DefinitiveNoDispatch(unsupportedMicrosoft("Microsoft cannot suppress update messages for events with attendees; use notification_policy=all"))
	}
	start, end := existing.Start, existing.End
	if request.Patch.Start.Present {
		if request.Patch.Start.Null {
			return nil, calendar.DefinitiveNoDispatch(invalidMicrosoft(fmt.Errorf("start cannot be null")))
		}
		start = request.Patch.Start.Value
	}
	if request.Patch.End.Present {
		if request.Patch.End.Null {
			return nil, calendar.DefinitiveNoDispatch(invalidMicrosoft(fmt.Errorf("end cannot be null")))
		}
		end = request.Patch.End.Value
	}
	if request.Patch.Start.Present || request.Patch.End.Present {
		if err := calendar.ValidateEventTimeRangeV2(start, end); err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidMicrosoft(err))
		}
	}
	patch := map[string]any{}
	if request.Patch.Title.Present {
		patch["subject"] = request.Patch.Title.Value
	}
	if request.Patch.Description.Present {
		descriptionFormat := existing.DescriptionFormat
		if descriptionFormat != "html" {
			descriptionFormat = "text"
		}
		patch["body"] = graphBody{ContentType: descriptionFormat, Content: request.Patch.Description.Value}
	}
	if request.Patch.Location.Present {
		patch["location"] = graphLocation{DisplayName: request.Patch.Location.Value}
	}
	if request.Patch.Start.Present {
		value, _, err := graphTimeFromEventTime(request.Patch.Start.Value)
		if err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidMicrosoft(err))
		}
		patch["start"] = value
	}
	if request.Patch.End.Present {
		value, _, err := graphTimeFromEventTime(request.Patch.End.Value)
		if err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidMicrosoft(err))
		}
		patch["end"] = value
	}
	if request.Patch.Start.Present || request.Patch.End.Present {
		patch["isAllDay"] = start.IsAllDay()
	}
	if request.Patch.Attendees.Present {
		patch["attendees"] = toGraphAttendeesV2(request.Patch.Attendees.Value)
	}
	if request.Patch.Recurrence.Present {
		if request.Patch.Recurrence.Null || len(request.Patch.Recurrence.Value) == 0 {
			patch["recurrence"] = nil
		} else {
			recurrence, err := portableToGraphRecurrence(request.Patch.Recurrence.Value, start)
			if err != nil {
				return nil, calendar.DefinitiveNoDispatch(unsupportedMicrosoft(err.Error()))
			}
			patch["recurrence"] = recurrence
		}
	}
	if request.Patch.Transparency.Present {
		showAs, err := graphShowAs(request.Patch.Transparency.Value)
		if err != nil {
			return nil, calendar.DefinitiveNoDispatch(invalidMicrosoft(err))
		}
		patch["showAs"] = showAs
	}
	if request.Patch.Visibility.Present {
		patch["sensitivity"] = request.Patch.Visibility.Value
	}
	if request.Patch.Conference.Present {
		return nil, calendar.DefinitiveNoDispatch(unsupportedMicrosoft("Teams meeting state cannot be safely changed after creation"))
	}
	if id := calendar.GatewayUpdateDispatchID(ctx); id != "" {
		patch["singleValueExtendedProperties"] = []graphSingleValueProperty{{ID: microsoftGatewayWriteProperty, Value: id}}
	}
	path := fmt.Sprintf("/me/calendars/%s/events/%s", url.PathEscape(request.Ref.CalendarID), url.PathEscape(request.Ref.EventID))
	var updated graphEvent
	if err := p.doJSONWithETag(ctx, http.MethodPatch, path, patch, request.ExpectedETag, &updated); err != nil {
		return nil, err
	}
	result, err := updated.toEventV2(request.Ref.CalendarID)
	if err != nil {
		return nil, err
	}
	return &calendar.OperationResult{Status: "completed", Event: &result}, nil
}

func (p *Provider) DeleteEventV2(ctx context.Context, request calendar.DeleteEventRequestV2) (*calendar.OperationResult, error) {
	if request.PreviewOnly {
		return nil, calendar.DefinitiveNoDispatch(unsupportedMicrosoft("preview is not available for this provider mutation"))
	}
	if request.RequireNoAttendees {
		return nil, calendar.DefinitiveNoDispatch(unsupportedMicrosoft("safe sync mutations are unavailable until conditional writes are verified"))
	}
	if request.Scope == calendar.ScopeFollowing {
		return nil, calendar.DefinitiveNoDispatch(unsupportedMicrosoft("following mutations are not supported by the Microsoft V2 adapter"))
	}
	if request.Scope == calendar.ScopeSingle || request.Notifications == calendar.NotificationsNone {
		event, err := p.getEventForScope(ctx, request.Ref, request.Scope)
		if err != nil {
			return nil, calendar.DefinitiveNoDispatch(err)
		}
		if request.Notifications == calendar.NotificationsNone && len(event.Attendees) > 0 {
			return nil, calendar.DefinitiveNoDispatch(unsupportedMicrosoft("Microsoft cannot suppress cancellation messages; use notification_policy=all"))
		}
		if request.Scope == calendar.ScopeSingle && request.ExpectedETag == "" {
			// Bind the delete to the version whose type was just checked.
			request.ExpectedETag = event.ETag
		}
	}
	path := fmt.Sprintf("/me/calendars/%s/events/%s", url.PathEscape(request.Ref.CalendarID), url.PathEscape(request.Ref.EventID))
	if err := p.deleteWithETag(ctx, path, request.ExpectedETag); err != nil {
		return nil, err
	}
	return &calendar.OperationResult{Status: "completed"}, nil
}

func validateMicrosoftCreate(event calendar.EventCreateV2, notifications calendar.NotificationPolicy) error {
	if event.Reminders != nil || len(event.Attachments) > 0 || event.ColorID != "" || event.GuestPermissions != nil || event.Google != nil {
		return unsupportedMicrosoft("the event contains fields not supported by the Microsoft V2 adapter")
	}
	if len(event.Attendees) > 0 && notifications != calendar.NotificationsAll {
		return unsupportedMicrosoft("Microsoft attendee creation requires notification_policy=all")
	}
	return nil
}

func toGraphCreateV2(event calendar.EventCreateV2) (graphEventCreate, error) {
	start, startAllDay, err := graphTimeFromEventTime(event.Start)
	if err != nil {
		return graphEventCreate{}, err
	}
	end, endAllDay, err := graphTimeFromEventTime(event.End)
	if err != nil {
		return graphEventCreate{}, err
	}
	if startAllDay != endAllDay {
		return graphEventCreate{}, fmt.Errorf("start and end must use the same representation")
	}
	body := graphEventCreate{Subject: event.Title, Body: &graphBody{ContentType: "text", Content: event.Description}, Start: start, End: end, IsAllDay: startAllDay, Attendees: toGraphAttendeesV2(event.Attendees)}
	if event.SyncMarker != nil {
		body.SingleValueExtendedProperties = []graphSingleValueProperty{{ID: microsoftSyncMarkerProperty, Value: calendar.SyncMarkerValue(event.SyncMarker.RuleID, event.SyncMarker.SourceEventID)}}
	}
	if event.GatewayWriteID != "" {
		body.SingleValueExtendedProperties = append(body.SingleValueExtendedProperties, graphSingleValueProperty{ID: microsoftGatewayWriteProperty, Value: event.GatewayWriteID})
	}
	body.Recurrence, err = portableToGraphRecurrence(event.Recurrence, event.Start)
	if err != nil {
		return graphEventCreate{}, err
	}
	if event.Location != "" {
		body.Location = &graphLocation{DisplayName: event.Location}
	}
	if event.Conference != nil {
		body.IsOnlineMeeting = true
		body.OnlineMeetingProvider = "teamsForBusiness"
	}
	return body, nil
}

func graphTimeFromEventTime(value calendar.EventTime) (graphDateTime, bool, error) {
	if err := value.Validate(); err != nil {
		return graphDateTime{}, false, err
	}
	if value.IsAllDay() {
		return graphDateTime{DateTime: value.Date + "T00:00:00", TimeZone: "UTC"}, true, nil
	}
	instant, _ := value.Instant()
	return toGraphDateTime(instant), false, nil
}

func toGraphAttendeesV2(values []calendar.AttendeeV2) []graphAttendee {
	legacy := make([]calendar.Attendee, 0, len(values))
	for _, value := range values {
		legacy = append(legacy, calendar.Attendee{Email: value.Email, Name: value.Name, Optional: value.Optional})
	}
	return toGraphAttendees(legacy)
}

func (e *graphEvent) toEventV2(calendarID string) (calendar.EventV2, error) {
	result := calendar.EventV2{ID: e.ID, CalendarID: calendarID, ICalUID: e.ICalUID, ETag: e.ETag, HTMLLink: e.WebLink, Title: e.Subject, Description: e.Body.Content, DescriptionFormat: e.Body.ContentType, Location: e.Location.DisplayName, RecurringEventID: e.SeriesMasterID, InstanceKind: e.Type, Transparency: graphTransparency(e.ShowAs), Visibility: e.Sensitivity}
	result.SourceAttendeesComplete = e.Attendees != nil && e.IsOrganizer != nil && *e.IsOrganizer
	for _, attendee := range e.Attendees {
		if attendee.EmailAddress.Address == "" {
			result.SourceAttendeesComplete = false
		}
	}
	if e.IsCancelled {
		result.Status = "cancelled"
	}
	if result.InstanceKind == "singleInstance" {
		result.InstanceKind = ""
	} else if e.IsCancelled && (result.InstanceKind == "occurrence" || result.InstanceKind == "exception") {
		result.InstanceKind = "cancelled"
	}
	if e.IsAllDay {
		result.Start = calendar.EventTime{Date: graphDate(e.Start)}
		result.End = calendar.EventTime{Date: graphDate(e.End)}
	} else {
		result.Start = graphEventTime(e.Start)
		result.End = graphEventTime(e.End)
	}
	if e.OriginalStart != "" {
		if parsed, err := time.Parse(time.RFC3339, e.OriginalStart); err == nil {
			value := calendar.EventTime{DateTime: parsed.UTC().Format(time.RFC3339), TimeZone: "UTC"}
			result.OriginalStart = &value
		}
	}
	if e.Recurrence != nil {
		lines, zone, err := graphRecurrenceLines(e.Recurrence, e.IsAllDay)
		if err != nil {
			return result, err
		}
		result.Recurrence = lines
		if !e.IsAllDay && zone != "" {
			result.Start = eventTimeInZone(result.Start, zone)
			result.End = eventTimeInZone(result.End, zone)
		}
	}
	for _, attendee := range e.Attendees {
		status := ""
		if attendee.Status != nil {
			status = attendee.Status.Response
		}
		result.Attendees = append(result.Attendees, calendar.AttendeeV2{PersonV2: calendar.PersonV2{Email: attendee.EmailAddress.Address, Name: attendee.EmailAddress.Name}, Status: status, Optional: attendee.Type == "optional"})
	}
	if e.OnlineMeeting != nil {
		result.Conference = &calendar.ConferenceData{Solution: "teamsForBusiness", EntryPoints: []calendar.ConferenceEntryPoint{{Type: "video", URI: e.OnlineMeeting.JoinUrl}}}
	}
	return result, nil
}

func (p *Provider) getSeriesMaster(ctx context.Context, calendarID, eventID string) (*graphEvent, error) {
	path := fmt.Sprintf("/me/calendars/%s/events/%s", url.PathEscape(calendarID), url.PathEscape(eventID))
	params := url.Values{"$select": {"id,iCalUId,subject,body,webLink,start,end,location,isAllDay,isCancelled,showAs,sensitivity,type,recurrence,cancelledOccurrences"}}
	var event graphEvent
	if err := p.getWithParamsAndHeaders(ctx, path, params, http.Header{"Prefer": {`outlook.timezone="UTC"`, `outlook.body-content-type="html"`}}, &event); err != nil {
		return nil, err
	}
	return &event, nil
}

func cancelledOccurrence(master graphEvent, calendarID, occurrenceID string) (calendar.EventV2, error) {
	result := calendar.EventV2{ID: occurrenceID, CalendarID: calendarID, RecurringEventID: master.ID, InstanceKind: "cancelled", Status: "cancelled"}
	dateText := ""
	if index := strings.LastIndex(occurrenceID, "."); index >= 0 {
		dateText = occurrenceID[index+1:]
	}
	date, err := time.Parse(calendar.DateLayout, dateText)
	if err != nil {
		return result, fmt.Errorf("invalid Microsoft cancelled occurrence id %q: %w", occurrenceID, err)
	}
	if master.IsAllDay {
		value := calendar.EventTime{Date: dateText}
		result.OriginalStart = &value
		return result, nil
	}
	if master.Recurrence == nil {
		return result, fmt.Errorf("Microsoft series %q has cancelled occurrences without recurrence metadata", master.ID)
	}
	_, zone, err := graphRecurrenceLines(master.Recurrence, false)
	if err != nil {
		return result, err
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return result, err
	}
	base := parseGraphTime(master.Start).In(location)
	original := time.Date(date.Year(), date.Month(), date.Day(), base.Hour(), base.Minute(), base.Second(), 0, location)
	value := calendar.EventTime{DateTime: original.Format(time.RFC3339), TimeZone: zone}
	result.OriginalStart = &value
	return result, nil
}

func eventTimeInWindow(value *calendar.EventTime, start, end time.Time) bool {
	if value == nil {
		return false
	}
	instant, err := value.Instant()
	return err == nil && !instant.Before(start) && instant.Before(end)
}

func eventTimeInZone(value calendar.EventTime, zone string) calendar.EventTime {
	if value.DateTime == "" {
		return value
	}
	instant, err := time.Parse(time.RFC3339, value.DateTime)
	if err != nil {
		return value
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return value
	}
	return calendar.EventTime{DateTime: instant.In(location).Format(time.RFC3339), TimeZone: zone}
}

func graphEventTime(value graphDateTime) calendar.EventTime {
	instant := parseGraphTime(value)
	return calendar.EventTime{DateTime: instant.UTC().Format(time.RFC3339), TimeZone: "UTC"}
}
func graphDate(value graphDateTime) string {
	if len(value.DateTime) >= 10 {
		return value.DateTime[:10]
	}
	return ""
}
func graphTransparency(value string) string {
	if value == "free" {
		return "transparent"
	}
	return "opaque"
}
func graphShowAs(value string) (string, error) {
	switch value {
	case "", "opaque":
		return "busy", nil
	case "transparent":
		return "free", nil
	default:
		return "", fmt.Errorf("transparency must be opaque or transparent")
	}
}
func msPageSize(value int64) int64 {
	if value <= 0 {
		return 250
	}
	if value > 1000 {
		return 1000
	}
	return value
}

func (p *Provider) doJSONWithETag(ctx context.Context, method, path string, body any, etag string, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, p.baseURL+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	return rejectedPrecondition(p.do(req, out))
}

// rejectedPrecondition marks a failed If-Match as definitively not applied, so
// a lost race does not park the dispatch reservation as an unknown outcome.
func rejectedPrecondition(err error) error {
	if errors.Is(err, errGraphPreconditionFailed) {
		return calendar.DefinitiveNoDispatch(err)
	}
	return err
}

func (p *Provider) deleteWithETag(ctx context.Context, path, etag string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, p.baseURL+path, nil)
	if err != nil {
		return err
	}
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	return rejectedPrecondition(p.do(req, nil))
}
func invalidMicrosoft(err error) *calendar.APIError {
	return &calendar.APIError{Code: calendar.ErrorInvalidArgument, Message: err.Error(), Provider: "microsoft", Cause: err}
}
func unsupportedMicrosoft(message string) *calendar.APIError {
	return &calendar.APIError{Code: calendar.ErrorUnsupportedCapability, Message: message, Provider: "microsoft"}
}

var _ calendar.EventProviderV2 = (*Provider)(nil)
var _ calendar.InstanceProviderV2 = (*Provider)(nil)
