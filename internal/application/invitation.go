package application

import (
	"context"
	"errors"
	"strings"
	"time"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/storage"
)

type InvitationRequest struct {
	CalendarID   string `json:"calendar_id"`
	EventID      string `json:"event_id"`
	Response     string `json:"response"`
	Scope        string `json:"scope"`
	ExpectedETag string `json:"expected_etag"`
	SeriesID     string `json:"series_id,omitempty"`
	Prepare      bool   `json:"prepare,omitempty"`
}

type InvitationResult struct {
	Status      string `json:"status"`
	ETag        string `json:"etag,omitempty"`
	Response    string `json:"response,omitempty"`
	SyncWarning bool   `json:"sync_warning,omitempty"`
}

type InvitationCatalog interface {
	ListAllCalendars(context.Context) ([]storage.Calendar, error)
}

func CanRespond(e calendar.EventV2, primary bool) bool {
	return e.InstanceKind != "seriesMaster" && len(e.Recurrence) == 0 && eligibleGuest(e, primary)
}

func eligibleGuest(e calendar.EventV2, primary bool) bool {
	if e.ID == "" || e.ETag == "" || e.Status != "confirmed" && e.Status != "tentative" || e.Organizer == nil || e.Organizer.Self || calendar.SelfResponseStatus(e, primary) == "" {
		return false
	}
	for _, a := range e.Attendees {
		if a.Self {
			return !a.Organizer && !a.Resource && a.Email != "" && !strings.EqualFold(a.Email, e.Organizer.Email)
		}
	}
	return false
}

// Always start with the visible occurrence. A caller cannot substitute a master
// for an occurrence, or use the occurrence's ETag to update an entire series.
func (s *Service) Invitation(ctx context.Context, catalog InvitationCatalog, in InvitationRequest) (*InvitationResult, error) {
	series := in.Scope == "series"
	if (!series && (in.Scope != "instance" || in.Prepare || in.SeriesID != "")) || (series && in.SeriesID == "") ||
		(in.Response != "accepted" && in.Response != "tentative" && in.Response != "declined") ||
		in.ExpectedETag == "" || !strings.HasPrefix(in.CalendarID, "google:") || !strings.HasPrefix(in.EventID, "google:") {
		return nil, invalidArgument("invalid invitation target or response")
	}
	calendars, err := catalog.ListAllCalendars(ctx)
	if err != nil {
		return nil, calendar.NewAPIError(calendar.ErrorProviderUnavailable, "calendar unavailable")
	}
	allowed := false
	for _, c := range calendars {
		if c.ID == in.CalendarID {
			allowed = c.InvitationEligible()
			break
		}
	}
	denied := calendar.NewAPIError(calendar.ErrorPermissionDenied, "invitation response unavailable")
	if !allowed {
		return nil, denied
	}
	ref := calendar.EventRef{CalendarID: in.CalendarID, EventID: in.EventID}
	event, err := s.GetEvent(ctx, ref)
	if err != nil {
		return nil, err
	}
	if event == nil || event.ID != ref.EventID || !CanRespond(*event, true) {
		return nil, denied
	}
	conflict := calendar.NewAPIError(calendar.ErrorConflict, "invitation changed, reload before responding")
	if (!series || in.Prepare) && event.ETag != in.ExpectedETag {
		return nil, conflict
	}
	if series {
		if event.RecurringEventID != in.SeriesID || in.SeriesID == event.ID {
			return nil, conflict
		}
		ref.EventID = event.RecurringEventID
		if in.Prepare {
			master, err := s.GetEvent(ctx, ref)
			if err != nil {
				return nil, err
			}
			if master == nil || master.ID != ref.EventID || master.RecurringEventID != "" || len(master.Recurrence) == 0 || !eligibleGuest(*master, true) {
				return nil, denied
			}
			return &InvitationResult{Status: "prepared", ETag: master.ETag, Response: calendar.SelfResponseStatus(*master, true)}, nil
		}
	}
	result, err := s.RespondToEvent(ctx, calendar.RespondToEventRequestV2{Ref: ref, Response: in.Response, ExpectedETag: in.ExpectedETag, Notifications: calendar.NotificationsNone, InvitationScope: in.Scope})
	if err != nil {
		if errors.Is(err, calendar.ErrProviderMutationOutcomeUnknown) {
			_ = s.ScheduleCalendarSync(ctx, in.CalendarID, time.Now())
		}
		return nil, err
	}
	// Never insert a series master into the expanded occurrence projection.
	warning := s.ScheduleCalendarSync(ctx, in.CalendarID, time.Now()) != nil
	if result == nil || result.Status != "completed" || result.Event == nil || result.Event.ID != ref.EventID || calendar.SelfResponseStatus(*result.Event, true) != in.Response {
		return nil, unknownProviderMutation()
	}
	return &InvitationResult{Status: "completed", ETag: result.Event.ETag, Response: in.Response, SyncWarning: warning}, nil
}

// Only the validated invitation path opts into snapshot preservation.
// The ordinary guard still owns the release decision for ambiguous writes.
type invitationStore interface {
	BeginInvitationDispatch(context.Context, string) (func(context.Context, *calendar.EventV2) error, error)
}

type invitationGuard struct {
	store     invitationStore
	confirmed *calendar.EventV2
}

func (g *invitationGuard) BeginWriteDispatch(ctx context.Context, ids []string) (func(context.Context) error, error) {
	if len(ids) != 1 {
		return nil, calendar.ErrWriteDispatchBlocked
	}
	finish, err := g.store.BeginInvitationDispatch(ctx, ids[0])
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) error { return finish(ctx, g.confirmed) }, nil
}
