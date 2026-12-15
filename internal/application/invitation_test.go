package application

import (
	"context"
	"testing"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/storage"
)

type inviteCatalog struct{ owner bool }

func (c inviteCatalog) ListAllCalendars(context.Context) ([]storage.Calendar, error) {
	role := "reader"
	if c.owner {
		role = "owner"
	}
	return []storage.Calendar{{ConnectedGoogle: true, DetailReceipt: role + ":2316b34a-b35e-46cb-bce9-dbd51b3bb203", ID: "google:cal", Enabled: true, CanRead: true, CanWrite: false, GooglePrimary: true}}, nil
}

type inviteProvider struct {
	stubV2Provider
	writes []calendar.RespondToEventRequestV2
}

func (p *inviteProvider) GetEventV2(_ context.Context, r calendar.EventRef) (*calendar.EventV2, error) {
	e := &calendar.EventV2{ID: r.EventID, ETag: r.EventID + "-v1", Status: "confirmed", Organizer: &calendar.PersonV2{Email: "host@example.org"}, Attendees: make([]calendar.AttendeeV2, 201)}
	e.Attendees[200] = calendar.AttendeeV2{PersonV2: calendar.PersonV2{Self: true, Email: "guest@example.org"}, Status: "needsAction"}
	switch r.EventID {
	case "date":
		e.RecurringEventID = "parent"
	case "parent":
		e.Recurrence = []string{"RRULE:FREQ=WEEKLY"}
	case "duplicate":
		e.Attendees[0] = e.Attendees[200]
	case "own":
		e.Organizer.Self = true
	case "cancel":
		e.Status = "cancelled"
	}
	return e, nil
}
func (p *inviteProvider) RespondToEventV2(ctx context.Context, r calendar.RespondToEventRequestV2) (*calendar.OperationResult, error) {
	p.writes = append(p.writes, r)
	e, _ := p.GetEventV2(ctx, r.Ref)
	e.Attendees[200].Status = r.Response
	e.ETag = "v2"
	return &calendar.OperationResult{Status: "completed", Event: e}, nil
}

type snapshotGuard struct{ events []*calendar.EventV2 }

func (g *snapshotGuard) BeginWriteDispatch(context.Context, []string) (func(context.Context) error, error) {
	return nil, calendar.ErrWriteDispatchBlocked
}
func (g *snapshotGuard) BeginInvitationDispatch(_ context.Context, id string) (func(context.Context, *calendar.EventV2) error, error) {
	if id != "google:cal" {
		return nil, calendar.ErrWriteDispatchBlocked
	}
	return func(_ context.Context, event *calendar.EventV2) error { g.events = append(g.events, event); return nil }, nil
}
func TestInvitationTargets(t *testing.T) {
	p := &inviteProvider{stubV2Provider: stubV2Provider{name: "google", capabilities: calendar.CalendarCapabilities{Operations: calendar.OperationCapabilities{Respond: true}, NotificationPolicies: []calendar.NotificationPolicy{calendar.NotificationsNone}}}}
	model := &stubEventReadModel{}
	guard := &snapshotGuard{}
	svc := New(calendar.NewRegistry([]calendar.Provider{p}, calendar.RegistryOptions{WriteGuard: guard}), WithEventReadModel(model))
	ctx := context.Background()
	input := InvitationRequest{CalendarID: "google:cal", EventID: "google:date", Response: "tentative", Scope: "instance", ExpectedETag: "date-v1"}
	send := func(in InvitationRequest) *InvitationResult {
		r, err := svc.Invitation(ctx, inviteCatalog{true}, in)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if _, err := svc.Invitation(ctx, inviteCatalog{}, input); err == nil {
		t.Fatal("read-only")
	}
	for _, id := range []string{"own", "duplicate", "cancel", "parent"} {
		bad := input
		bad.EventID = "google:" + id
		bad.ExpectedETag = id + "-v1"
		if _, err := svc.Invitation(ctx, inviteCatalog{true}, bad); err == nil {
			t.Fatal(id)
		}
	}
	bad := input
	bad.ExpectedETag = "old"
	if _, err := svc.Invitation(ctx, inviteCatalog{true}, bad); err == nil {
		t.Fatal("stale")
	}
	if r := send(input); r.Response != "tentative" || r.Status != "completed" {
		t.Fatal(r)
	}
	input.Scope = "series"
	input.Prepare = true
	input.SeriesID = "google:wrong"
	input.Response = "declined"
	if _, err := svc.Invitation(ctx, inviteCatalog{true}, input); err == nil {
		t.Fatal("unrelated series")
	}
	input.SeriesID = "google:parent"
	prepared := send(input)
	if prepared.Status != "prepared" || prepared.ETag != "parent-v1" || len(p.writes) != 1 {
		t.Fatal(prepared)
	}
	input.Prepare = false
	input.ExpectedETag = prepared.ETag
	if r := send(input); r.Response != "declined" {
		t.Fatal(r)
	}
	if len(guard.events) != 2 || guard.events[0] == nil || guard.events[0].ID != "google:date" || guard.events[1] != nil {
		t.Fatal("expected only the occurrence overlay")
	}
	input.Scope = "instance"
	input.SeriesID = ""
	input.EventID = "google:single"
	input.ExpectedETag = "single-v1"
	for _, response := range []string{"accepted", "tentative", "declined"} {
		input.Response = response
		send(input)
		last := guard.events[len(guard.events)-1]
		if last == nil || calendar.SelfResponseStatus(*last, true) != response {
			t.Fatal(response)
		}
	}
	if len(model.scheduled) != 5 || len(p.writes) != 5 || p.writes[0].Ref.EventID != "date" || p.writes[1].Ref.EventID != "parent" || p.writes[1].ExpectedETag != "parent-v1" || p.writes[1].Notifications != calendar.NotificationsNone {
		t.Fatal("wrong dispatch")
	}
}

func TestInvitationRoleAndRevocation(t *testing.T) {
	const suffix = ":2316b34a-b35e-46cb-bce9-dbd51b3bb203"
	c := storage.Calendar{ID: "google:cal", ConnectedGoogle: true, GooglePrimary: true, Enabled: true, CanRead: true, CanWrite: true}
	for _, receipt := range []string{"", "owner:bad", "reader" + suffix, "writerWithoutPrivateAccess" + suffix} {
		c.DetailReceipt = receipt
		if c.InvitationEligible() {
			t.Fatal("unverified role accepted")
		}
	}
	c.DetailReceipt = "writer" + suffix
	c.CanWrite = false
	if !c.InvitationEligible() {
		t.Fatal("writer cannot respond")
	}
	for _, flag := range []*bool{&c.GooglePrimary, &c.ConnectedGoogle, &c.CanRead, &c.Enabled} {
		*flag = false
		if c.InvitationEligible() {
			t.Fatal("unavailable calendar accepted")
		}
		*flag = true
	}
	p := &inviteProvider{stubV2Provider: stubV2Provider{name: "google", capabilities: calendar.CalendarCapabilities{NotificationPolicies: []calendar.NotificationPolicy{calendar.NotificationsNone}}}}
	svc := New(calendar.NewRegistry([]calendar.Provider{p}), WithEventReadModel(&stubEventReadModel{}))
	in := InvitationRequest{CalendarID: "google:cal", EventID: "google:date", Response: "accepted", Scope: "instance", ExpectedETag: "date-v1"}
	if _, err := svc.Invitation(t.Context(), inviteCatalog{true}, in); err == nil || len(p.writes) != 0 {
		t.Fatal("revoked capability did not block response")
	}
	p.capabilities.Operations.Respond = true
	if _, err := svc.Invitation(t.Context(), inviteCatalog{true}, in); err != nil || len(p.writes) != 1 {
		t.Fatal("accept failed", err)
	}
}
