package cachedpages

import (
	"context"
	"slices"
	"strings"
	"time"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/calendarprojection"
	"calendar-mcp/internal/storage"
)

// hideDeclined removes the invitations the account owner declined, and the
// copies a sync rule made of them. A copy has no attendees, so it is matched
// to its source by the sync marker.
func (s *Service) hideDeclined(ctx context.Context, query storage.GatewayEventQuery, read *storage.GatewayEventRead, now time.Time) {
	declined := declinedMarkers(*read)
	narrowed := query.CalendarRef != "" || len(query.CalendarIDs) > 0
	if narrowed && slices.ContainsFunc(read.Items, func(item storage.GatewayReadItem) bool { return copyMarker(item.Event) != "" }) {
		// The source of a copy may be in a calendar the caller did not ask
		// for. Without it the copy stays visible: a failed lookup must not
		// fail the read or hide an event.
		all := query
		all.CalendarRef, all.CalendarIDs = "", nil
		if sources, err := s.store.ReadGatewayEvents(ctx, all, now, false); err == nil {
			for marker := range declinedMarkers(sources) {
				declined[marker] = true
			}
		}
	}
	primary := primaryCalendars(*read)
	read.Items = slices.DeleteFunc(read.Items, func(item storage.GatewayReadItem) bool {
		return isDeclined(item.Event, primary) || declined[copyMarker(item.Event)]
	})
}

func primaryCalendars(read storage.GatewayEventRead) map[string]bool {
	primary := map[string]bool{}
	for _, source := range read.Sources {
		primary[source.Grant.Metadata.ID] = source.Grant.GooglePrimary
	}
	return primary
}

func isDeclined(event calendar.EventV2, primary map[string]bool) bool {
	return calendar.SelfResponseStatus(event, primary[event.CalendarID]) == "declined"
}

// declinedMarkers returns the sync markers the copies of declined events carry.
func declinedMarkers(read storage.GatewayEventRead) map[string]bool {
	primary := primaryCalendars(read)
	markers := map[string]bool{}
	for _, item := range read.Items {
		event := item.Event
		if !isDeclined(event, primary) {
			continue
		}
		// The sync engine sees provider IDs, without the gateway's prefix.
		event.ID = strings.TrimPrefix(event.ID, "google:")
		event.RecurringEventID = strings.TrimPrefix(event.RecurringEventID, "google:")
		if identity, err := calendarprojection.Identity(event.CalendarID, event); err == nil {
			markers[calendarprojection.CopyMarker(identity)] = true
		}
	}
	return markers
}

func copyMarker(event calendar.EventV2) string {
	if event.Google == nil || event.Google.PrivateProperties["calendar_sync_rule"] == "" {
		return ""
	}
	return event.Google.PrivateProperties["calendar_source_event"]
}
