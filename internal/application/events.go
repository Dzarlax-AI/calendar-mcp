package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/api/googleapi"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/storage"
)

type Service struct {
	registry             *calendar.Registry
	eventReadModel       EventReadModel
	eventReadModelWindow storage.SyncWindow
}

// EventReadModel is the deliberately small projection surface used by
// presentation reads and write-through reconciliation. *storage.Store
// implements it without pulling application concerns into storage.
type EventReadModel interface {
	ListCachedEvents(context.Context, []string, time.Time, time.Time) ([]calendar.EventV2, []storage.CachedSourceStatus, error)
	ListVisibleCachedEvents(context.Context, []string, time.Time, time.Time) ([]calendar.EventV2, []storage.CachedSourceStatus, error)
	EnsureCalendarSyncStates(context.Context, time.Time, storage.SyncWindow) error
	ScheduleCalendarSync(context.Context, string, time.Time, bool) error
	UpsertCachedEvent(context.Context, calendar.EventV2, time.Time) error
	DeleteCachedEvent(context.Context, calendar.EventRef, time.Time) error
}

type Option func(*Service)

// WithEventReadModel optionally enables projection-backed behavior for
// callers that opt into it. Direct provider APIs continue to use ListEvents.
func WithEventReadModel(model EventReadModel) Option {
	return func(service *Service) { service.eventReadModel = model }
}

func New(registry *calendar.Registry, options ...Option) *Service {
	service := &Service{registry: registry}
	for _, option := range options {
		option(service)
	}
	return service
}

// CloneWithEventReadModel creates the UI-only service variant. The registry is
// immutable/thread-safe after construction; projection state is deliberately
// not shared with the MCP or internal REST service.
func (s *Service) CloneWithEventReadModel(model EventReadModel, window storage.SyncWindow) *Service {
	if s == nil {
		return nil
	}
	return &Service{registry: s.registry, eventReadModel: model, eventReadModelWindow: window}
}

func (s *Service) ListCachedEvents(ctx context.Context, calendarIDs []string, start, end time.Time) ([]calendar.EventV2, []storage.CachedSourceStatus, error) {
	if s.eventReadModel == nil {
		return nil, nil, calendar.NewAPIError(calendar.ErrorProviderUnavailable, "calendar read model is unavailable")
	}
	return s.eventReadModel.ListVisibleCachedEvents(ctx, calendarIDs, start, end)
}

func (s *Service) ScheduleCalendarSync(ctx context.Context, calendarID string, now time.Time) error {
	if s.eventReadModel == nil {
		return calendar.NewAPIError(calendar.ErrorProviderUnavailable, "calendar read model is unavailable")
	}
	err := s.eventReadModel.ScheduleCalendarSync(ctx, calendarID, now, false)
	if !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if !s.eventReadModelWindow.End.After(s.eventReadModelWindow.Start) {
		return calendar.NewAPIError(calendar.ErrorProviderUnavailable, "calendar read model is unavailable")
	}
	if err := s.eventReadModel.EnsureCalendarSyncStates(ctx, now, s.eventReadModelWindow); err != nil {
		return err
	}
	return s.eventReadModel.ScheduleCalendarSync(ctx, calendarID, now, false)
}

func (s *Service) Capabilities(ctx context.Context, calendarID string) (calendar.CalendarCapabilities, error) {
	provider, rawCalendarID, err := s.registry.ResolveEnabled(ctx, calendarID)
	if err != nil {
		return calendar.CalendarCapabilities{}, selectionResolveFailure(calendarID, err)
	}
	capabilityProvider, ok := provider.(calendar.CapabilityProvider)
	if !ok {
		return calendar.CalendarCapabilities{}, unsupported(provider.Name(), calendarID, "provider does not expose V2 capabilities")
	}
	capabilities, err := capabilityProvider.Capabilities(ctx, rawCalendarID)
	if err != nil {
		return calendar.CalendarCapabilities{}, providerFailure(provider.Name(), calendarID, err)
	}
	capabilities.Provider = provider.Name()
	capabilities.CalendarID = calendarID
	return capabilities, nil
}

// ListAvailabilityCalendars isolates one provider and does not register discovery.
func (s *Service) ListAvailabilityCalendars(ctx context.Context, provider string) (calendar.AvailabilityCalendarCatalog, error) {
	if provider != "google" && provider != "microsoft" && provider != "apple" {
		return calendar.AvailabilityCalendarCatalog{}, invalidArgument("provider must be google, microsoft, or apple")
	}
	result, err := s.registry.ListAvailabilityCalendars(ctx, provider)
	if err != nil {
		return calendar.AvailabilityCalendarCatalog{}, &calendar.APIError{Code: calendar.ErrorProviderUnavailable, Message: "provider catalog unavailable", Provider: provider, Retryable: true, Cause: err}
	}
	return result, nil
}

func (s *Service) ListEvents(ctx context.Context, request calendar.ListEventsRequestV2) (calendar.Page[calendar.EventV2], error) {
	if err := validateRange(request.Start, request.End); err != nil {
		return calendar.Page[calendar.EventV2]{}, err
	}
	if request.View == "" {
		request.View = calendar.RecurrenceExpanded
	}
	if request.View != calendar.RecurrenceExpanded && request.View != calendar.RecurrenceSeries && request.View != calendar.RecurrenceBoth {
		return calendar.Page[calendar.EventV2]{}, invalidArgument("view must be expanded, series, or both")
	}
	if request.CalendarID == "" {
		return s.listEventsFanOut(ctx, request), nil
	}
	provider, rawCalendarID, err := s.registry.ResolveEnabled(ctx, request.CalendarID)
	if err != nil {
		return calendar.Page[calendar.EventV2]{}, selectionResolveFailure(request.CalendarID, err)
	}
	v2, ok := provider.(calendar.EventProviderV2)
	if !ok {
		return calendar.Page[calendar.EventV2]{}, unsupported(provider.Name(), request.CalendarID, "V2 event reads are not supported")
	}
	providerRequest := request
	providerRequest.CalendarID = rawCalendarID
	page, err := v2.ListEventsV2(ctx, providerRequest)
	if err != nil {
		return calendar.Page[calendar.EventV2]{}, providerFailure(provider.Name(), request.CalendarID, err)
	}
	normalizePage(&page, provider.Name(), request.CalendarID)
	if len(page.Sources) == 0 {
		page.Sources = []calendar.SourceStatus{{Provider: provider.Name(), CalendarID: request.CalendarID, Complete: page.Complete}}
	}
	return page, nil
}

func (s *Service) GetEvent(ctx context.Context, ref calendar.EventRef) (*calendar.EventV2, error) {
	provider, rawRef, err := s.resolveEventRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	v2, ok := provider.(calendar.EventProviderV2)
	if !ok {
		return nil, unsupported(provider.Name(), ref.CalendarID, "V2 event reads are not supported")
	}
	event, err := v2.GetEventV2(ctx, rawRef)
	if err != nil {
		return nil, providerFailure(provider.Name(), ref.CalendarID, err)
	}
	normalizeEvent(event, provider.Name(), ref.CalendarID)
	return event, nil
}

func (s *Service) CreateEvent(ctx context.Context, request calendar.CreateEventRequestV2) (*calendar.EventV2, error) {
	event, _, err := s.CreateEventWithReconciliation(ctx, request)
	return event, err
}

// CreateEventWithReconciliation preserves the established CreateEvent API
// while allowing browser callers to disclose a safe post-write projection
// warning without changing the provider result itself.
func (s *Service) CreateEventWithReconciliation(ctx context.Context, request calendar.CreateEventRequestV2) (*calendar.EventV2, []string, error) {
	if request.CalendarID == "" {
		return nil, nil, invalidArgument("calendar_id is required")
	}
	if err := calendar.ValidateEventTimeRangeV2(request.Event.Start, request.Event.End); err != nil {
		return nil, nil, invalidArgument(err.Error())
	}
	if err := calendar.ValidateRecurrence(request.Event.Recurrence); err != nil {
		return nil, nil, &calendar.APIError{Code: calendar.ErrorInvalidRecurrence, Message: err.Error(), Cause: err}
	}
	provider, rawCalendarID, err := s.registry.ResolveEnabled(ctx, request.CalendarID)
	if err != nil {
		return nil, nil, selectionResolveFailure(request.CalendarID, err)
	}
	v2, ok := provider.(calendar.EventProviderV2)
	if !ok {
		return nil, nil, unsupported(provider.Name(), request.CalendarID, "V2 event creation is not supported")
	}
	ctx = s.captureWriter(ctx, provider, rawCalendarID)
	if err := s.validateNotifications(ctx, provider, rawCalendarID, request.CalendarID, &request.Notifications); err != nil {
		return nil, nil, err
	}
	providerRequest := request
	providerRequest.CalendarID = rawCalendarID
	var warnings []string
	calendar.DescribeGatewayWrite(ctx, provider, calendar.GatewayWriteScope{Kind: "create", CalendarID: calendar.CanonicalCalendarID(provider, rawCalendarID)})
	event, err := calendar.GuardedWriteContext(ctx, s.registry.WriteGuard(), []string{calendar.CanonicalCalendarID(provider, rawCalendarID)}, func(ctx context.Context) (*calendar.EventV2, error) {
		providerRequest.Event.GatewayWriteID = calendar.GatewayWriteDispatchID(ctx)
		event, err := v2.CreateEventV2(ctx, providerRequest)
		if err == nil && event != nil && event.ID != "" {
			normalizeEvent(event, provider.Name(), request.CalendarID)
			warnings = s.reconcileCreatedEvent(ctx, *event)
		}
		return event, err
	}, func(event *calendar.EventV2) bool { return event != nil && event.ID != "" })
	if err != nil {
		return nil, nil, providerFailure(provider.Name(), request.CalendarID, err)
	}
	if event == nil || event.ID == "" {
		return nil, nil, unknownProviderMutation()
	}
	return event, warnings, nil
}

func (s *Service) UpdateEvent(ctx context.Context, request calendar.UpdateEventRequestV2) (*calendar.OperationResult, error) {
	if err := validateMutationScope(request.Scope, request.EffectiveFrom); err != nil {
		return nil, err
	}
	if request.PreviewOnly && request.Scope != calendar.ScopeFollowing {
		return nil, calendar.NewAPIError(calendar.ErrorUnsupportedCapability, "preview is not available for this scope")
	}
	prefixedCalendarID := request.Ref.CalendarID
	provider, rawRef, err := s.resolveEventRef(ctx, request.Ref)
	if err != nil {
		return nil, err
	}
	v2, ok := provider.(calendar.EventProviderV2)
	if !ok {
		return nil, unsupported(provider.Name(), request.Ref.CalendarID, "V2 event updates are not supported")
	}
	if !request.PreviewOnly {
		ctx = s.captureWriter(ctx, provider, rawRef.CalendarID)
	}
	if err := s.validateScopeAndNotifications(ctx, provider, rawRef.CalendarID, request.Ref.CalendarID, request.Scope, &request.Notifications); err != nil {
		return nil, err
	}
	request.Ref = rawRef
	var result *calendar.OperationResult
	call := func(ctx context.Context) (*calendar.OperationResult, error) {
		var result *calendar.OperationResult
		var err error
		if request.Scope == calendar.ScopeFollowing {
			result, err = s.updateFollowing(ctx, provider, request, prefixedCalendarID)
		} else {
			result, err = v2.UpdateEventV2(ctx, request)
		}
		if err == nil && result != nil {
			normalizeOperation(result, provider.Name(), prefixedCalendarID)
			s.reconcileOperation(ctx, result, calendar.EventRef{CalendarID: prefixedCalendarID, EventID: request.Ref.EventID}, false)
		}
		return result, err
	}
	if request.PreviewOnly {
		result, err = call(ctx)
	} else {
		calendar.DescribeGatewayWrite(ctx, provider, calendar.GatewayWriteScope{Kind: "update", CalendarID: calendar.CanonicalCalendarID(provider, rawRef.CalendarID), EventID: rawRef.EventID, Scope: request.Scope})
		result, err = calendar.GuardedWriteContext(ctx, s.registry.WriteGuard(), []string{calendar.CanonicalCalendarID(provider, rawRef.CalendarID)}, call, func(result *calendar.OperationResult) bool { return result != nil && result.Status == "completed" })
	}
	if err != nil {
		return nil, providerFailure(provider.Name(), prefixedCalendarID, err)
	}
	if result == nil {
		return nil, unknownProviderMutation()
	}
	return result, nil
}

func (s *Service) DeleteEvent(ctx context.Context, request calendar.DeleteEventRequestV2) (*calendar.OperationResult, error) {
	if err := validateMutationScope(request.Scope, request.EffectiveFrom); err != nil {
		return nil, err
	}
	if request.PreviewOnly && request.Scope != calendar.ScopeFollowing {
		return nil, calendar.NewAPIError(calendar.ErrorUnsupportedCapability, "preview is not available for this scope")
	}
	prefixedCalendarID := request.Ref.CalendarID
	provider, rawRef, err := s.resolveEventRef(ctx, request.Ref)
	if err != nil {
		return nil, err
	}
	v2, ok := provider.(calendar.EventProviderV2)
	if !ok {
		return nil, unsupported(provider.Name(), request.Ref.CalendarID, "V2 event deletion is not supported")
	}
	if !request.PreviewOnly {
		ctx = s.captureWriter(ctx, provider, rawRef.CalendarID)
	}
	if err := s.validateScopeAndNotifications(ctx, provider, rawRef.CalendarID, request.Ref.CalendarID, request.Scope, &request.Notifications); err != nil {
		return nil, err
	}
	request.Ref = rawRef
	var result *calendar.OperationResult
	call := func(ctx context.Context) (*calendar.OperationResult, error) {
		var result *calendar.OperationResult
		var err error
		if request.Scope == calendar.ScopeFollowing {
			result, err = s.deleteFollowing(ctx, provider, request, prefixedCalendarID)
		} else {
			result, err = v2.DeleteEventV2(ctx, request)
		}
		if err == nil && result != nil {
			normalizeOperation(result, provider.Name(), prefixedCalendarID)
			s.reconcileDeleteOperation(ctx, result, calendar.EventRef{CalendarID: prefixedCalendarID, EventID: request.Ref.EventID}, request.Scope)
		}
		return result, err
	}
	if request.PreviewOnly {
		result, err = call(ctx)
	} else {
		calendar.DescribeGatewayWrite(ctx, provider, calendar.GatewayWriteScope{Kind: "delete", CalendarID: calendar.CanonicalCalendarID(provider, rawRef.CalendarID), EventID: rawRef.EventID, Scope: request.Scope})
		result, err = calendar.GuardedWriteContext(ctx, s.registry.WriteGuard(), []string{calendar.CanonicalCalendarID(provider, rawRef.CalendarID)}, call, func(result *calendar.OperationResult) bool { return result != nil && result.Status == "completed" })
	}
	if err != nil {
		return nil, providerFailure(provider.Name(), prefixedCalendarID, err)
	}
	if result == nil {
		return nil, unknownProviderMutation()
	}
	return result, nil
}

func (s *Service) resolveEventRef(ctx context.Context, ref calendar.EventRef) (calendar.Provider, calendar.EventRef, error) {
	if ref.CalendarID == "" || ref.EventID == "" {
		return nil, calendar.EventRef{}, invalidArgument("calendar_id and event_id are required")
	}
	provider, rawCalendarID, err := s.registry.ResolveEnabled(ctx, ref.CalendarID)
	if err != nil {
		return nil, calendar.EventRef{}, selectionResolveFailure(ref.CalendarID, err)
	}
	eventProvider, rawEventID := splitPrefix(ref.EventID)
	if eventProvider != "" && eventProvider != provider.Name() {
		return nil, calendar.EventRef{}, invalidArgument(fmt.Sprintf("event provider %q does not match calendar provider %q", eventProvider, provider.Name()))
	}
	return provider, calendar.EventRef{CalendarID: rawCalendarID, EventID: rawEventID}, nil
}

func (s *Service) validateNotifications(ctx context.Context, provider calendar.Provider, rawCalendarID, prefixedCalendarID string, policy *calendar.NotificationPolicy) error {
	return s.validateNotificationAccess(ctx, provider, rawCalendarID, prefixedCalendarID, policy, false)
}

func (s *Service) validateNotificationAccess(ctx context.Context, provider calendar.Provider, rawCalendarID, prefixedCalendarID string, policy *calendar.NotificationPolicy, requireResponse bool) error {
	if *policy == "" {
		*policy = calendar.NotificationsNone
	}
	capabilityProvider, ok := provider.(calendar.CapabilityProvider)
	if !ok {
		return unsupported(provider.Name(), prefixedCalendarID, "notification policy cannot be verified")
	}
	capabilities, err := capabilityProvider.Capabilities(ctx, rawCalendarID)
	if err != nil {
		return providerFailure(provider.Name(), prefixedCalendarID, err)
	}
	if requireResponse && !capabilities.Operations.Respond {
		return calendar.NewAPIError(calendar.ErrorPermissionDenied, "invitation response unavailable")
	}
	if !capabilities.SupportsNotifications(*policy) {
		return unsupported(provider.Name(), prefixedCalendarID, fmt.Sprintf("notification policy %q is not supported", *policy))
	}
	return nil
}

func (s *Service) validateScopeAndNotifications(ctx context.Context, provider calendar.Provider, rawCalendarID, prefixedCalendarID string, scope calendar.MutationScope, policy *calendar.NotificationPolicy) error {
	capabilityProvider, ok := provider.(calendar.CapabilityProvider)
	if !ok {
		return unsupported(provider.Name(), prefixedCalendarID, "mutation capabilities cannot be verified")
	}
	capabilities, err := capabilityProvider.Capabilities(ctx, rawCalendarID)
	if err != nil {
		return providerFailure(provider.Name(), prefixedCalendarID, err)
	}
	if !capabilities.SupportsScope(scope) {
		return unsupported(provider.Name(), prefixedCalendarID, fmt.Sprintf("mutation scope %q is not supported", scope))
	}
	if *policy == "" {
		*policy = calendar.NotificationsNone
	}
	if !capabilities.SupportsNotifications(*policy) {
		return unsupported(provider.Name(), prefixedCalendarID, fmt.Sprintf("notification policy %q is not supported", *policy))
	}
	return nil
}

func validateRange(start, end time.Time) error {
	if start.IsZero() || end.IsZero() {
		return invalidArgument("start and end are required")
	}
	if !end.After(start) {
		return invalidArgument("end must be after start")
	}
	return nil
}

func validateMutationScope(scope calendar.MutationScope, effectiveFrom *calendar.EventTime) error {
	if scope != calendar.ScopeSeries && scope != calendar.ScopeSingle && scope != calendar.ScopeFollowing {
		return invalidArgument("scope must be series, single, or following")
	}
	if scope == calendar.ScopeFollowing && effectiveFrom == nil {
		return invalidArgument("effective_from is required for following scope")
	}
	if scope != calendar.ScopeFollowing && effectiveFrom != nil {
		return invalidArgument("effective_from is only valid for following scope")
	}
	if effectiveFrom != nil {
		if err := effectiveFrom.Validate(); err != nil {
			return invalidArgument("invalid effective_from: " + err.Error())
		}
	}
	return nil
}

func normalizePage(page *calendar.Page[calendar.EventV2], provider, calendarID string) {
	for i := range page.Items {
		normalizeEvent(&page.Items[i], provider, calendarID)
	}
}

func normalizeEvent(event *calendar.EventV2, provider, calendarID string) {
	event.Provider = provider
	event.CalendarID = calendarID
	event.ID = ensurePrefix(provider, event.ID)
	if event.RecurringEventID != "" {
		event.RecurringEventID = ensurePrefix(provider, event.RecurringEventID)
	}
}

func normalizeOperation(result *calendar.OperationResult, provider, calendarID string) {
	if result == nil {
		return
	}
	if result.Event != nil {
		normalizeEvent(result.Event, provider, calendarID)
	}
	for i := range result.RelatedEvents {
		normalizeEvent(&result.RelatedEvents[i], provider, calendarID)
	}
}

func ensurePrefix(provider, id string) string {
	if id == "" || strings.HasPrefix(id, provider+":") {
		return id
	}
	return provider + ":" + id
}

func splitPrefix(id string) (string, string) {
	parts := strings.SplitN(id, ":", 2)
	if len(parts) != 2 {
		return "", id
	}
	return parts[0], parts[1]
}

func invalidArgument(message string) *calendar.APIError {
	return calendar.NewAPIError(calendar.ErrorInvalidArgument, message)
}

func selectionResolveFailure(calendarID string, err error) *calendar.APIError {
	if errors.Is(err, calendar.ErrCalendarSelectionUnavailable) {
		return &calendar.APIError{Code: calendar.ErrorProviderUnavailable, Message: "calendar selection is unavailable", CalendarID: calendarID, Retryable: true, Cause: err}
	}
	return invalidArgument(err.Error())
}

func unsupported(provider, calendarID, message string) *calendar.APIError {
	return &calendar.APIError{Code: calendar.ErrorUnsupportedCapability, Message: message, Provider: provider, CalendarID: calendarID}
}

func providerFailure(provider, calendarID string, err error) *calendar.APIError {
	if errors.Is(err, calendar.ErrWriteDispatchBlocked) {
		return &calendar.APIError{Code: calendar.ErrorConflict, Message: calendar.ErrWriteDispatchBlocked.Error(), Provider: provider, CalendarID: calendarID, Cause: err}
	}
	var apiErr *calendar.APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	var googleErr *googleapi.Error
	if errors.As(err, &googleErr) {
		code, retryable := errorCodeForHTTPStatus(googleErr.Code)
		return &calendar.APIError{Code: code, Message: googleErr.Message, Provider: provider, CalendarID: calendarID, Retryable: retryable, Cause: err}
	}
	return &calendar.APIError{Code: calendar.ErrorProviderUnavailable, Message: err.Error(), Provider: provider, CalendarID: calendarID, Retryable: true, Cause: err}
}

func errorCodeForHTTPStatus(status int) (calendar.ErrorCode, bool) {
	switch status {
	case 400:
		return calendar.ErrorInvalidArgument, false
	case 401, 403:
		return calendar.ErrorPermissionDenied, false
	case 404, 410:
		return calendar.ErrorNotFound, false
	case 409, 412:
		return calendar.ErrorConflict, false
	case 429:
		return calendar.ErrorRateLimited, true
	default:
		return calendar.ErrorProviderUnavailable, status >= 500
	}
}
