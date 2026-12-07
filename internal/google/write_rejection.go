package google

import (
	"errors"
	"net/http"

	"google.golang.org/api/googleapi"

	"calendar-mcp/internal/calendar"
)

// rejectedWrite marks a mutation that Google answered with a client error as
// definitively not applied. A 4xx response means the API refused the request
// (bad request, failed If-Match precondition, missing event, permission or
// rate limit) and changed nothing. Without the marker the sync engine treats
// the outcome as unknown and parks the global dispatch reservation, which
// stops every rule and source snapshot until an operator repairs it.
// A timeout (408), any 5xx and transport errors stay unknown.
func rejectedWrite(err error) error {
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) && apiErr.Code >= 400 && apiErr.Code < 500 && apiErr.Code != http.StatusRequestTimeout {
		return calendar.DefinitiveNoDispatch(err)
	}
	return err
}
