package runtime

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"google.golang.org/api/googleapi"
)

// providerTokenPattern accepts only short identifier-like tokens such as
// "invalid", "timeRangeEmpty" or "conferenceData.entryPoints[0]". Anything
// else is dropped, so provider messages and calendar data never reach logs.
var providerTokenPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.\[\]-]{0,63}$`)

// googleErrorDetail returns Google's typed error reasons and the request
// fields they point at, without the human-readable message.
func googleErrorDetail(err error) string {
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) {
		return ""
	}
	type item struct{ reason, location, locationType string }
	var items []item
	var body struct {
		Error struct {
			Errors []struct {
				Reason       string `json:"reason"`
				Location     string `json:"location"`
				LocationType string `json:"locationType"`
			} `json:"errors"`
			Status string `json:"status"`
		} `json:"error"`
	}
	if apiErr.Body != "" && json.Unmarshal([]byte(apiErr.Body), &body) == nil {
		for _, e := range body.Error.Errors {
			items = append(items, item{e.Reason, e.Location, e.LocationType})
		}
	}
	if len(items) == 0 {
		for _, e := range apiErr.Errors {
			items = append(items, item{reason: e.Reason})
		}
	}
	var parts []string
	for i, it := range items {
		if i == 3 {
			break
		}
		var fields []string
		for _, kv := range [][2]string{{"reason", it.reason}, {"location", it.location}, {"location_type", it.locationType}} {
			if providerTokenPattern.MatchString(kv[1]) {
				fields = append(fields, kv[0]+"="+kv[1])
			}
		}
		if len(fields) != 0 {
			parts = append(parts, strings.Join(fields, ","))
		}
	}
	if providerTokenPattern.MatchString(body.Error.Status) {
		parts = append(parts, "status="+body.Error.Status)
	}
	if len(parts) == 0 {
		return ""
	}
	return "google_error=" + strings.Join(parts, ";")
}
