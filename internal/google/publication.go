package google

import (
	"context"
	"errors"
	"log"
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

func (c *googleSeriesCache) classify(events []calendar.EventV2) bool {
	complete := true
	for i := range events {
		e := &events[i]
		id := strings.TrimPrefix(e.RecurringEventID, "google:")
		if id == "" || e.Status == "cancelled" {
			continue
		}
		if master, ok := c.masters[id]; ok {
			e.InstanceKind = "occurrence"
			if googleInstanceDiffers(master, *e) {
				e.InstanceKind = "exception"
			}
		} else if c.unavailable[id] {
			e.InstanceKind = calendar.OrphanOccurrence
		} else {
			complete = false
		}
	}
	return complete
}

// ClassifyPublication resolves only parents missing from the incremental feed.
// A missing row in a local window alone never proves a provider deletion.
func (p *Provider) ClassifyPublication(ctx context.Context, raw string, events, extra []calendar.EventV2) (bool, error) {
	c := newGoogleSeriesCache()
	for _, e := range extra {
		if e.Status != "cancelled" && (e.InstanceKind == "seriesMaster" || len(e.Recurrence) > 0) {
			c.masters[strings.TrimPrefix(e.ID, "google:")] = e
		}
	}
	budget := 32
	cancelledParents := 0
	for _, e := range events {
		id := strings.TrimPrefix(e.RecurringEventID, "google:")
		if id == "" || c.unavailable[id] || e.Status == "cancelled" {
			continue
		}
		if _, ok := c.masters[id]; ok {
			continue
		}
		if budget == 0 {
			break
		}
		budget--
		m, err := p.getEventV2(ctx, calendar.EventRef{CalendarID: raw, EventID: id}, e.Start.TimeZone, false)
		if err != nil {
			var api *googleapi.Error
			if errors.As(err, &api) && api.Code == http.StatusNotFound {
				c.unavailable[id] = true
				continue
			}
			return false, err
		}
		if err := c.rememberParent(id, m); err != nil {
			return false, err
		}
		if m.Status == "cancelled" {
			cancelledParents++
		}
	}
	if cancelledParents > 0 {
		log.Printf("calendar publication google cancelled_parents=%d", cancelledParents)
	}
	return c.classify(events), nil
}
