package application

import (
	"context"
	"fmt"
	"sync"

	"calendar-mcp/internal/calendar"
)

func (s *Service) GetEventInstances(ctx context.Context, request calendar.InstancesRequestV2) (calendar.Page[calendar.EventV2], error) {
	if err := validateRange(request.Start, request.End); err != nil {
		return calendar.Page[calendar.EventV2]{}, err
	}
	provider, rawRef, err := s.resolveEventRef(ctx, request.Ref)
	if err != nil {
		return calendar.Page[calendar.EventV2]{}, err
	}
	instances, ok := provider.(calendar.InstanceProviderV2)
	if !ok {
		return calendar.Page[calendar.EventV2]{}, unsupported(provider.Name(), request.Ref.CalendarID, "event instances are not supported")
	}
	prefixedCalendarID := request.Ref.CalendarID
	request.Ref = rawRef
	page, err := instances.GetEventInstancesV2(ctx, request)
	if err != nil {
		return calendar.Page[calendar.EventV2]{}, providerFailure(provider.Name(), prefixedCalendarID, err)
	}
	normalizePage(&page, provider.Name(), prefixedCalendarID)
	return page, nil
}

func (s *Service) SearchEvents(ctx context.Context, request calendar.SearchEventsRequestV2) (calendar.Page[calendar.EventV2], error) {
	if request.Query == "" {
		return calendar.Page[calendar.EventV2]{}, invalidArgument("query is required")
	}
	if request.Start.IsZero() != request.End.IsZero() {
		return calendar.Page[calendar.EventV2]{}, invalidArgument("start and end must be provided together")
	}
	if !request.Start.IsZero() {
		if err := validateRange(request.Start, request.End); err != nil {
			return calendar.Page[calendar.EventV2]{}, err
		}
	}
	if request.CalendarID == "" {
		return s.searchEventsFanOut(ctx, request), nil
	}
	provider, rawCalendarID, err := s.registry.ResolveEnabled(ctx, request.CalendarID)
	if err != nil {
		return calendar.Page[calendar.EventV2]{}, selectionResolveFailure(request.CalendarID, err)
	}
	search, ok := provider.(calendar.SearchProviderV2)
	if !ok {
		return calendar.Page[calendar.EventV2]{}, unsupported(provider.Name(), request.CalendarID, "event search is not supported")
	}
	prefixedCalendarID := request.CalendarID
	request.CalendarID = rawCalendarID
	page, err := search.SearchEventsV2(ctx, request)
	if err != nil {
		return calendar.Page[calendar.EventV2]{}, providerFailure(provider.Name(), prefixedCalendarID, err)
	}
	normalizePage(&page, provider.Name(), prefixedCalendarID)
	return page, nil
}

func (s *Service) RespondToEvent(ctx context.Context, request calendar.RespondToEventRequestV2) (*calendar.OperationResult, error) {
	provider, rawRef, err := s.resolveEventRef(ctx, request.Ref)
	if err != nil {
		return nil, err
	}
	responder, ok := provider.(calendar.ResponseProviderV2)
	if !ok {
		return nil, unsupported(provider.Name(), request.Ref.CalendarID, "event responses are not supported")
	}
	prefixedCalendarID := request.Ref.CalendarID
	if err := s.validateNotificationAccess(ctx, provider, rawRef.CalendarID, prefixedCalendarID, &request.Notifications, request.InvitationScope != ""); err != nil {
		return nil, err
	}
	request.Ref = rawRef
	calendar.DescribeGatewayWrite(ctx, provider, calendar.GatewayWriteScope{Kind: "respond", CalendarID: calendar.CanonicalCalendarID(provider, rawRef.CalendarID), EventID: rawRef.EventID})
	id := calendar.CanonicalCalendarID(provider, rawRef.CalendarID)
	guard := s.registry.WriteGuard()
	var invitation *invitationGuard
	if store, ok := guard.(invitationStore); ok && provider.Name() == "google" && (request.InvitationScope == "instance" || request.InvitationScope == "series") {
		invitation = &invitationGuard{store: store}
		guard = invitation
	}
	result, err := calendar.GuardedWriteContext(ctx, guard, []string{id}, func(ctx context.Context) (*calendar.OperationResult, error) {
		return responder.RespondToEventV2(ctx, request)
	}, func(result *calendar.OperationResult) bool {
		if result == nil || result.Status != "completed" {
			return false
		}
		if invitation != nil && request.InvitationScope == "instance" && result.Event != nil {
			e := *result.Event
			normalizeEvent(&e, provider.Name(), id)
			if e.ID == ensurePrefix("google", rawRef.EventID) && CanRespond(e, true) && calendar.SelfResponseStatus(e, true) == request.Response {
				invitation.confirmed = &e
			}
		}
		return true
	})
	if err != nil {
		return nil, providerFailure(provider.Name(), prefixedCalendarID, err)
	}
	if result == nil {
		return nil, unknownProviderMutation()
	}
	normalizeOperation(result, provider.Name(), prefixedCalendarID)
	return result, nil
}

func (s *Service) MoveEvent(ctx context.Context, request calendar.MoveEventRequestV2) (*calendar.OperationResult, error) {
	provider, rawRef, err := s.resolveEventRef(ctx, request.Ref)
	if err != nil {
		return nil, err
	}
	destinationProvider, rawDestination, err := s.registry.ResolveEnabled(ctx, request.DestinationCalendarID)
	if err != nil {
		return nil, selectionResolveFailure(request.DestinationCalendarID, err)
	}
	if calendar.ProviderRouteName(destinationProvider) != calendar.ProviderRouteName(provider) {
		return nil, unsupported(provider.Name(), request.Ref.CalendarID, "cross-account or cross-provider event moves are not supported")
	}
	mover, ok := provider.(calendar.MoveProviderV2)
	if !ok {
		return nil, unsupported(provider.Name(), request.Ref.CalendarID, "event moves are not supported")
	}
	prefixedDestination := request.DestinationCalendarID
	if err := s.validateNotifications(ctx, provider, rawRef.CalendarID, request.Ref.CalendarID, &request.Notifications); err != nil {
		return nil, err
	}
	request.Ref = rawRef
	request.DestinationCalendarID = rawDestination
	calendar.DescribeGatewayWrite(ctx, provider, calendar.GatewayWriteScope{Kind: "move", CalendarID: calendar.CanonicalCalendarID(provider, rawRef.CalendarID), EventID: rawRef.EventID, DestinationCalendarID: calendar.CanonicalCalendarID(destinationProvider, rawDestination)})
	result, err := calendar.GuardedWriteContext(ctx, s.registry.WriteGuard(), []string{calendar.CanonicalCalendarID(provider, rawRef.CalendarID), calendar.CanonicalCalendarID(destinationProvider, rawDestination)}, func(ctx context.Context) (*calendar.OperationResult, error) { return mover.MoveEventV2(ctx, request) }, func(result *calendar.OperationResult) bool { return result != nil && result.Status == "completed" })
	if err != nil {
		return nil, providerFailure(provider.Name(), prefixedDestination, err)
	}
	if result == nil {
		return nil, unknownProviderMutation()
	}
	normalizeOperation(result, provider.Name(), prefixedDestination)
	return result, nil
}

func (s *Service) ImportEvent(ctx context.Context, request calendar.ImportEventRequestV2) (*calendar.EventV2, error) {
	if request.CalendarID == "" {
		return nil, invalidArgument("calendar_id is required")
	}
	if err := calendar.ValidateEventTimeRangeV2(request.Event.Start, request.Event.End); err != nil {
		return nil, invalidArgument(err.Error())
	}
	if err := calendar.ValidateRecurrence(request.Event.Recurrence); err != nil {
		return nil, &calendar.APIError{Code: calendar.ErrorInvalidRecurrence, Message: err.Error(), Cause: err}
	}
	provider, rawCalendarID, err := s.registry.ResolveEnabled(ctx, request.CalendarID)
	if err != nil {
		return nil, selectionResolveFailure(request.CalendarID, err)
	}
	importer, ok := provider.(calendar.ImportProviderV2)
	if !ok {
		return nil, unsupported(provider.Name(), request.CalendarID, "event import is not supported")
	}
	prefixedCalendarID := request.CalendarID
	request.CalendarID = rawCalendarID
	calendar.DescribeGatewayWrite(ctx, provider, calendar.GatewayWriteScope{Kind: "import", CalendarID: calendar.CanonicalCalendarID(provider, rawCalendarID)})
	event, err := calendar.GuardedWriteContext(ctx, s.registry.WriteGuard(), []string{calendar.CanonicalCalendarID(provider, rawCalendarID)}, func(ctx context.Context) (*calendar.EventV2, error) {
		request.Event.GatewayWriteID = calendar.GatewayWriteDispatchID(ctx)
		return importer.ImportEventV2(ctx, request)
	}, func(event *calendar.EventV2) bool { return event != nil && event.ID != "" })
	if err != nil {
		return nil, providerFailure(provider.Name(), prefixedCalendarID, err)
	}
	if event == nil || event.ID == "" {
		return nil, unknownProviderMutation()
	}
	normalizeEvent(event, provider.Name(), prefixedCalendarID)
	return event, nil
}

func (s *Service) searchEventsFanOut(ctx context.Context, request calendar.SearchEventsRequestV2) calendar.Page[calendar.EventV2] {
	results := make(chan fanOutResult)
	var wg sync.WaitGroup
	providers, err := s.registry.ProvidersContext(ctx)
	if err != nil {
		return calendar.Page[calendar.EventV2]{Complete: false, Sources: []calendar.SourceStatus{failedSource("", "", err).status}}
	}
	for _, provider := range providers {
		provider := provider
		wg.Add(1)
		go func() {
			defer wg.Done()
			provider, err := s.registry.RefreshProvider(ctx, provider)
			if err != nil {
				results <- failedSource("", "", err)
				return
			}
			search, ok := provider.(calendar.SearchProviderV2)
			if !ok {
				results <- failedSource(provider.Name(), "", unsupported(provider.Name(), "", "event search is not supported"))
				return
			}
			calendars, err := provider.ListCalendars(ctx)
			if err != nil {
				results <- failedSource(provider.Name(), "", err)
				return
			}
			for _, cal := range calendars {
				prefixedID := provider.Name() + ":" + cal.ID
				if s.registry.SkipInFanOut(prefixedID) {
					continue
				}
				enabled, selectionErr := s.registry.CalendarEnabled(ctx, provider, cal.ID)
				if selectionErr != nil {
					results <- failedSource(provider.Name(), prefixedID, selectionErr)
					continue
				}
				if !enabled {
					continue
				}
				providerRequest := request
				providerRequest.CalendarID = cal.ID
				providerRequest.PageToken = ""
				page, err := drainSearchPages(ctx, providerRequest, search.SearchEventsV2)
				if err != nil {
					results <- failedSource(provider.Name(), prefixedID, err)
					continue
				}
				normalizePage(&page, provider.Name(), prefixedID)
				results <- fanOutResult{events: page.Items, status: calendar.SourceStatus{Provider: provider.Name(), CalendarID: prefixedID, Complete: page.Complete}}
			}
		}()
	}
	go func() {
		wg.Wait()
		close(results)
	}()
	page := calendar.Page[calendar.EventV2]{Complete: true}
	for result := range results {
		page.Items = append(page.Items, result.events...)
		page.Sources = append(page.Sources, result.status)
		if !result.status.Complete {
			page.Complete = false
		}
	}
	sortFanOutPage(&page)
	return page
}

func drainSearchPages(ctx context.Context, request calendar.SearchEventsRequestV2, fetch func(context.Context, calendar.SearchEventsRequestV2) (calendar.Page[calendar.EventV2], error)) (calendar.Page[calendar.EventV2], error) {
	result := calendar.Page[calendar.EventV2]{Complete: true}
	seen := make(map[string]struct{})
	for pageNumber := 0; pageNumber < maxFanOutPages; pageNumber++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		page, err := fetch(ctx, request)
		if err != nil {
			return result, err
		}
		result.Items = append(result.Items, page.Items...)
		result.Complete = result.Complete && page.Complete
		if page.NextPageToken == "" {
			return result, nil
		}
		if _, duplicate := seen[page.NextPageToken]; duplicate {
			return result, fmt.Errorf("provider pagination repeated page token")
		}
		seen[page.NextPageToken] = struct{}{}
		request.PageToken = page.NextPageToken
	}
	return result, fmt.Errorf("provider pagination exceeded %d pages", maxFanOutPages)
}
