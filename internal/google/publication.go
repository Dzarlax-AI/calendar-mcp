package google

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"calendar-mcp/internal/calendar"
	"google.golang.org/api/googleapi"
)

// PublicationSeries tracks only masters and cancellation evidence. The
// expanded feed remains the sole source of ordinary occurrences.
func (p *Provider) PublicationSeries(ctx context.Context, id, cursor string, previous []calendar.EventV2) ([]calendar.EventV2, string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		rows := map[string]calendar.EventV2{}
		if cursor != "" {
			for _, e := range previous {
				rows[strings.TrimPrefix(e.ID, "google:")] = e
			}
		}
		token := ""
		seen := map[string]bool{}
		reset := false
		for page := 0; page < 250; page++ {
			call := p.svc.Events.List(id).ShowDeleted(true).SingleEvents(false).MaxResults(2500)
			if cursor != "" {
				call = call.SyncToken(cursor)
			}
			if token != "" {
				call = call.PageToken(token)
			}
			bound, observe, err := p.startRoleObservation(ctx, id)
			if err != nil {
				return nil, "", err
			}
			result, err := call.Context(bound).Do()
			if err != nil {
				err = authorityError(bound, err)
				var api *googleapi.Error
				if cursor != "" && errors.As(err, &api) && api.Code == http.StatusGone {
					cursor = ""
					reset = true
					break
				}
				return nil, "", err
			}
			if err = observeRole(bound, observe, result.AccessRole); err != nil {
				return nil, "", err
			}
			if result.AccessRole != "owner" && result.AccessRole != "writer" && result.AccessRole != "reader" {
				return nil, "", errors.New("invalid publication role")
			}
			for _, item := range result.Items {
				if item == nil || item.Id == "" {
					return nil, "", syncProtocolError(nil)
				}
				delete(rows, item.Id)
				if len(item.Recurrence) > 0 || item.Status == "cancelled" {
					rows[item.Id] = fromGoogleEventV2(item, id, result.TimeZone)
				}
			}
			if len(rows) > 16000 {
				return nil, "", syncProtocolError(nil)
			}
			token = result.NextPageToken
			if token == "" {
				if result.NextSyncToken == "" {
					return nil, "", syncProtocolError(nil)
				}
				out := make([]calendar.EventV2, 0, len(rows))
				for _, e := range rows {
					out = append(out, e)
				}
				return out, result.NextSyncToken, nil
			}
			if seen[token] || len(token) > 8192 || result.NextSyncToken != "" {
				return nil, "", syncProtocolError(nil)
			}
			seen[token] = true
		}
		if !reset {
			break
		}
	}
	return nil, "", syncProtocolError(nil)
}
