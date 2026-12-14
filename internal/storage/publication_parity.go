package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"

	"calendar-mcp/internal/calendar"
)

// The CalDAV sync adapter preserves the href. The gateway exposes '@' in
// paths. Do not unescape arbitrary segments, escaped separators or '%25'.
func appleGatewayID(id string) string { return strings.ReplaceAll(id, "%40", "@") }

func gatewayPresentation(e calendar.EventV2) calendar.EventV2 {
	if e.Provider == "apple" {
		e.ID = appleGatewayID(e.ID)
		e.RecurringEventID = appleGatewayID(e.RecurringEventID)
		if n := len(e.ETag); n >= 2 && e.ETag[0] == '"' && e.ETag[n-1] == '"' && !strings.Contains(e.ETag[1:n-1], `"`) {
			e.ETag = e.ETag[1 : n-1]
		}
	}
	return e
}

// Alias resolution is scoped to the calendar. Never pick an arbitrary
// resource if a later write introduced a conflicting spelling.
func (s *Store) applePublishedKey(ctx context.Context, tx *sql.Tx, id, key string) (string, error) {
	key = gatewayEventID("apple", key)
	if !strings.Contains(key, "@") {
		return key, nil
	}
	rows, err := tx.QueryContext(ctx, s.query(`SELECT event_id FROM calendar_publication_events WHERE calendar_id=? AND replace(event_id,'%40','@')=?
 UNION SELECT event_id FROM calendar_publication_changes WHERE calendar_id=? AND replace(event_id,'%40','@')=?`), id, key, id, key)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		if found {
			return "", ErrAuthorityChanged
		}
		if err = rows.Scan(&key); err != nil {
			return "", err
		}
		found = true
	}
	return key, rows.Err()
}

// Compare the ordinary instances visible under the same gateway grant.
// Only counts leave this function. Masters and deletion coverage are separate.
func (s *Store) CompareShadowGateway(ctx context.Context, id string, now time.Time) error {
	if !s.ShadowReads() {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, cachedPageReadTxOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	grants, err := s.gatewayCalendarGrants(ctx, tx, now, id)
	if err != nil {
		return err
	}
	if len(grants) != 1 || grants[0].Class == GatewayMetadataOnly {
		return nil
	}
	g := grants[0]
	var generation int64
	var complete bool
	err = tx.QueryRowContext(ctx, s.query(`SELECT p.generation,p.series_complete FROM calendar_publications p
 JOIN gateway_event_publications x ON x.calendar_id=p.calendar_id AND x.sync_generation=p.generation AND x.grant_revision=p.grant_revision
 AND x.window_start=p.window_start AND x.window_end=p.window_end AND x.mutation_epoch=p.mutation_epoch
 JOIN calendar_sync_state ss ON ss.calendar_id=p.calendar_id AND ss.generation=p.generation AND ss.status='ready'
 WHERE p.calendar_id=? AND p.grant_revision=? AND x.observed_ms>? AND p.mutation_epoch=COALESCE((SELECT epoch FROM projection_mutation_guards WHERE calendar_id=p.calendar_id),0)
 AND NOT EXISTS(SELECT 1 FROM projection_mutation_intents WHERE calendar_id=p.calendar_id)`), id, g.Revision, now.Add(-GatewayAuthorityLifetime).UnixMilli()).Scan(&generation, &complete)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var counts [2]int
	sides := [2]map[string]string{{}, {}}
	for side, table := range []string{"gateway_event_rows", "calendar_publication_events"} {
		rows, err := tx.QueryContext(ctx, s.query("SELECT payload_json FROM "+table+" WHERE calendar_id=? AND NOT is_master AND NOT is_cancelled"), id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			if err = rows.Scan(&raw); err != nil {
				return err
			}
			var e calendar.EventV2
			if err = json.Unmarshal([]byte(raw), &e); err != nil {
				return err
			}
			if side == 1 {
				row, visible, err := gatewayEventForPublication(g, gatewayPresentation(e))
				if err != nil {
					return err
				}
				if !visible {
					continue
				}
				e.ID = row.ID
				raw = row.Payload
			}
			if _, found := sides[side][e.ID]; found {
				return ErrAuthorityChanged
			}
			sides[side][e.ID] = digestPublication(raw)
			counts[side]++
		}
		if err = rows.Err(); err != nil {
			return err
		}
		if err = rows.Close(); err != nil {
			return err
		}
	}
	missing, changed := 0, 0
	for k, v := range sides[0] {
		if value, ok := sides[1][k]; !ok {
			missing++
		} else if value != v {
			changed++
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	log.Printf("calendar shadow gateway provider=%s events=%d missing=%d changed=%d extra=%d series_complete=%t", g.Metadata.Provider, counts[0], missing, changed, counts[1]-counts[0]+missing, complete)
	return nil
}

func outsidePublicationWindow(payload string, w SyncWindow, provider, zone string) bool {
	var e calendar.EventV2
	if json.Unmarshal([]byte(payload), &e) != nil || e.ID == "" || e.RecurringEventID != "" || len(e.Recurrence) > 0 || e.OriginalStart != nil || (e.InstanceKind != "" && e.InstanceKind != "single") || !w.Start.Before(w.End) {
		return false
	}
	start, a := e.Start.Instant()
	end, b := e.End.Instant()
	if e.Start.IsAllDay() || e.End.IsAllDay() {
		loc := calendar.CollectionLocation(provider, zone)
		if loc == nil || e.Start.DateTime != "" || e.End.DateTime != "" {
			return false
		}
		start, a = time.ParseInLocation(calendar.DateLayout, e.Start.Date, loc)
		end, b = time.ParseInLocation(calendar.DateLayout, e.End.Date, loc)
	}
	return a == nil && b == nil && start.Before(end) && (!end.After(w.Start) || !start.Before(w.End))
}

// A series mutation supersedes earlier member overlays. The epoch fence
// keeps the previous inventory hidden until the next successful publication.
func (s *Store) clearSeriesChanges(ctx context.Context, tx *sql.Tx, scope calendar.GatewayWriteScope, grant string) error {
	id := scope.CalendarID
	b, err := s.publicationBinding(ctx, tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if b.grant != grant || b.revision != scope.AuthorizationRevision || scope.EventID == "" {
		return nil
	}
	key := gatewayEventID(b.provider, scope.EventID)
	if b.provider == "apple" {
		key, err = s.applePublishedKey(ctx, tx, id, key)
		if err != nil {
			return err
		}
	}
	parent := key
	var series string
	err = tx.QueryRowContext(ctx, s.query("SELECT series_id FROM calendar_publication_events WHERE calendar_id=? AND event_id=?"), id, key).Scan(&series)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if series != "" {
		parent = series
	}
	rows, err := tx.QueryContext(ctx, s.query("SELECT event_id,payload_json FROM calendar_publication_changes WHERE calendar_id=? AND binding=? AND NOT deleted"), id, b.key)
	if err != nil {
		return err
	}
	defer rows.Close()
	parents := map[string]string{}
	for rows.Next() {
		var k, payload string
		var e calendar.EventV2
		if err = rows.Scan(&k, &payload); err != nil {
			return err
		}
		if err = json.Unmarshal([]byte(payload), &e); err != nil {
			return err
		}
		parents[k] = e.RecurringEventID
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if parents[key] != "" {
		parent = parents[key]
	}
	for k, p := range parents {
		if k == parent || k == key || p == parent {
			if _, err = tx.ExecContext(ctx, s.query("DELETE FROM calendar_publication_changes WHERE calendar_id=? AND binding=? AND event_id=?"), id, b.key, k); err != nil {
				return err
			}
		}
	}
	return nil
}
