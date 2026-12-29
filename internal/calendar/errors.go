package calendar

import (
	"errors"
	"fmt"
)

type ErrorCode string

const (
	ErrorInvalidArgument        ErrorCode = "invalid_argument"
	ErrorInvalidRecurrence      ErrorCode = "invalid_recurrence"
	ErrorUnsupportedCapability  ErrorCode = "unsupported_capability"
	ErrorNotFound               ErrorCode = "not_found"
	ErrorPermissionDenied       ErrorCode = "permission_denied"
	ErrorConflict               ErrorCode = "conflict"
	ErrorRateLimited            ErrorCode = "rate_limited"
	ErrorProviderUnavailable    ErrorCode = "provider_unavailable"
	ErrorPartialFailure         ErrorCode = "partial_failure"
	ErrorMutationOutcomeUnknown ErrorCode = "mutation_outcome_unknown"
)

type APIError struct {
	Code       ErrorCode `json:"code"`
	Message    string    `json:"message"`
	Provider   string    `json:"provider,omitempty"`
	CalendarID string    `json:"calendar_id,omitempty"`
	EventID    string    `json:"event_id,omitempty"`
	Retryable  bool      `json:"retryable,omitempty"`
	Cause      error     `json:"-"`
}

func (e *APIError) Error() string {
	if e.Provider == "" {
		return fmt.Sprintf("%s: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("%s (%s): %s", e.Code, e.Provider, e.Message)
}

func (e *APIError) Unwrap() error { return e.Cause }

func NewAPIError(code ErrorCode, message string) *APIError {
	return &APIError{Code: code, Message: message}
}

// MutationOutcomeUnknownMessage contains no provider data and explicitly discourages retry.
const MutationOutcomeUnknownMessage = "The calendar operation may have completed. Check the calendar before trying again."

// ErrSingleScopeOnSeries and ErrSingleScopeUnknownTarget refuse single-scope
// mutations that could reach a whole recurring series.
var (
	ErrSingleScopeOnSeries      = errors.New(`scope "single" cannot target a recurring series; use the occurrence's own event ID, or scope "series" to affect the whole series`)
	ErrSingleScopeUnknownTarget = errors.New(`scope "single" was refused because the provider did not confirm that the event is not a recurring series; use the occurrence's own event ID, or scope "series" to affect the whole series`)
)
