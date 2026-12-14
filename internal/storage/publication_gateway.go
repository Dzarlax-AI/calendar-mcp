package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"calendar-mcp/internal/calendar"
)

// The shared store holds full records. Only the gateway projection may enter
// an MCP response, including lookups of an occurrence's parent series.
func (s *Store) readPublishedGateway(ctx context.Context, tx *sql.Tx, req GatewayEventQuery, grant GatewayCalendarGrant, now time.Time, metadataOnly bool, out *GatewayEventRead, used *int) error {
	id := grant.Metadata.ID
	p, err := s.publishedCalendar(ctx, tx, id, now)
	if err != nil {
		return err
	}
	source := GatewayReadSource{Grant: grant, Source: CachedPageSource{CalendarID: id, Provider: grant.Metadata.Provider, Status: "pending", Stale: true, Coverage: "unavailable"}}
	if p.Revision == "" || p.grant != grant.Revision || p.binding.grant != grant.Revision || p.LastSuccessAt == nil || !now.Before(p.LastSuccessAt.Add(GatewayAuthorityLifetime)) {
		out.Incomplete = true
		if p.Status == "pending" {
			source.Source.ErrorCode = "cache_pending"
		}
		out.Sources = append(out.Sources, source)
		return nil
	}
	source.Version = p.Revision
	source.DeletionsComplete = p.deletionsComplete
	source.Source = CachedPageSource{CalendarID: id, Provider: p.Provider, Status: p.Status, Stale: p.Stale, Coverage: "covered", LastSuccessAt: p.LastSuccessAt, NextSyncAt: p.NextSyncAt, WindowStart: p.WindowStart, WindowEnd: p.WindowEnd}
	if p.Stale || req.EventID == "" && (req.Window.Start.Before(p.WindowStart) || req.Window.End.After(p.WindowEnd)) || req.CivilStart != "" && !civilRangeCovered(p.Provider, req.CivilStart, req.CivilEnd, p.binding.zone, p.WindowStart, p.WindowEnd) {
		source.Source.Coverage = "partial"
	}
	if len(p.changes) > 0 {
		source.Source.ErrorCode = "cache_pending"
	}
	if p.Provider == "apple" {
		if req.EventID != "" {
			req.EventID, err = s.applePublishedKey(ctx, tx, id, req.EventID)
			if err != nil {
				return err
			}
		}
		if req.SeriesID != "" {
			req.SeriesID, err = s.applePublishedKey(ctx, tx, id, req.SeriesID)
			if err != nil {
				return err
			}
		}
	}
	if req.EventID != "" {
		key := gatewayEventID(p.Provider, req.EventID)
		if e, ok := p.changes[key]; ok && e.ID == "" {
			// A native deletion has no visibility field. A limited grant
			// must also have been able to see the original event.
			if grant.Class != GatewayPrivateAccess {
				var payload string
				err = tx.QueryRowContext(ctx, s.query("SELECT payload_json FROM calendar_publication_events WHERE calendar_id=? AND event_id=?"), id, key).Scan(&payload)
				if err != nil && err != sql.ErrNoRows {
					return err
				}
				var prior calendar.EventV2
				if err == nil {
					if err = json.Unmarshal([]byte(payload), &prior); err != nil {
						return err
					}
				}
				if prior.ID == "" {
					out.Incomplete = true
					out.Sources = append(out.Sources, source)
					return nil
				}
				_, visible, err := gatewayEventForPublication(grant, prior)
				if err != nil {
					return err
				}
				if !visible {
					out.Incomplete = true
					out.Sources = append(out.Sources, source)
					return nil
				}
			}
			source.Source.Coverage = "covered"
			source.Source.ErrorCode = ""
			out.Sources = append(out.Sources, source)
			if !metadataOnly {
				out.Items = append(out.Items, GatewayReadItem{Cancelled: true, Event: gatewayPresentation(calendar.EventV2{ID: key, CalendarID: id, Provider: p.Provider})})
			}
			return nil
		}
	}
	var series string
	if req.SeriesID != "" {
		series = gatewayEventID(p.Provider, req.SeriesID)
		lookup := series
		if p.Provider == "apple" {
			series = appleGatewayID(series)
		}
		match, err := s.publishedEvents(ctx, tx, p, GatewayEventQuery{EventID: lookup})
		if err != nil {
			return err
		}
		known := false
		for _, e := range match {
			row, ok, err := gatewayEventForPublication(grant, gatewayPresentation(e))
			if err != nil {
				return err
			}
			if ok && (row.Master || row.Series != "") {
				known = true
				if row.Series != "" {
					series = row.Series
				}
			}
		}
		if !known || !p.seriesComplete {
			source.Source.Coverage = "partial"
		}
		if _, ok := p.verified[series]; ok && known {
			source.DeletionsComplete = true
		}
	}
	if req.ShowDeleted && !source.DeletionsComplete {
		source.Source.Coverage = "partial"
	}
	if req.EventID != "" && !p.seriesComplete {
		source.Source.ErrorCode = "cache_pending"
	}
	out.Sources = append(out.Sources, source)
	out.Incomplete = out.Incomplete || source.Source.Coverage != "covered"
	if metadataOnly {
		return nil
	}
	events, err := s.publishedEvents(ctx, tx, p, req)
	if err != nil {
		return err
	}
	for _, e := range events {
		row, visible, err := gatewayEventForPublication(grant, gatewayPresentation(e))
		if err != nil {
			return err
		}
		if !visible || series != "" && row.Series != series {
			continue
		}
		*used += len(row.Payload)
		if *used > maxGatewayReadBytes || len(out.Items) >= maxGatewayEvents {
			return ErrGatewayQueryTooLarge
		}
		item := GatewayReadItem{Oversized: row.Oversized, Cancelled: row.Cancelled}
		if err = json.Unmarshal([]byte(row.Payload), &item.Event); err != nil {
			return err
		}
		out.Items = append(out.Items, item)
	}
	return nil
}
