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

type publishedCalendar struct {
	CachedSourceStatus
	binding                           publicationBinding
	grant                             string
	seriesComplete, deletionsComplete bool
	verified                          map[string]string
	generation                        int64
	changes                           map[string]calendar.EventV2
}

func publicationFresh(state, code string, due, now time.Time) bool {
	return (state == "ready" || state == "syncing") && code == "" && !due.IsZero() && !now.After(due.Add(publicationGrace))
}

func (s *Store) publishedCalendar(ctx context.Context, tx *sql.Tx, id string, now time.Time) (publishedCalendar, error) {
	p := publishedCalendar{CachedSourceStatus: CachedSourceStatus{CalendarID: id, Status: "unavailable", Stale: true}}
	b, err := s.publicationBinding(ctx, tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	p.binding = b
	p.Provider = b.provider
	p.GooglePrimary = b.primary
	var state, code string
	var pending bool
	err = tx.QueryRowContext(ctx, s.query(`SELECT status,COALESCE(last_error_code,''),EXISTS(SELECT 1 FROM projection_mutation_intents i WHERE i.calendar_id=ss.calendar_id)
 FROM calendar_sync_state ss WHERE calendar_id=?`), id).Scan(&state, &code, &pending)
	if errors.Is(err, sql.ErrNoRows) {
		p.Status = "pending"
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if code == "auth" || code == "permission" || code == "authority_changed" {
		return p, nil
	}
	p.Status = "pending"
	var inputHash string
	var start, end, success, due, verified string
	var epoch int64
	err = tx.QueryRowContext(ctx, s.query(`SELECT revision,generation,window_start,window_end,succeeded_at,due_at,grant_revision,mutation_epoch,series_complete,deletions_complete,verified_series,input_hash
 FROM calendar_publications WHERE calendar_id=? AND binding=?`), id, b.key).Scan(&p.Revision, &p.generation, &start, &end, &success, &due, &p.grant, &epoch, &p.seriesComplete, &p.deletionsComplete, &verified, &inputHash)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	var observed, deadline time.Time
	for raw, target := range map[*string]*time.Time{&start: &p.WindowStart, &end: &p.WindowEnd, &success: &observed, &due: &deadline} {
		*target, err = time.Parse(gatewayInstantLayout, *raw)
		if err != nil {
			return p, err
		}
	}
	invitation := strings.HasPrefix(inputHash, invitationPending)
	if pending && !invitation || epoch != b.epoch {
		p.Revision = ""
		return p, nil
	}
	if invitation {
		ok, err := s.invitationAccess(ctx, tx, id, b, now)
		if err != nil {
			return p, err
		}
		if !ok || b.grant != p.grant || !now.Before(observed.Add(GatewayAuthorityLifetime)) {
			p.Revision = ""
			return p, nil
		}
		if pending {
			var owns bool
			err = tx.QueryRowContext(ctx, s.query(`SELECT COUNT(*)=1 AND MIN(mutation_id)=? FROM projection_mutation_intents WHERE calendar_id=?`), ":"+strings.TrimPrefix(inputHash, invitationPending), id).Scan(&owns)
			if err != nil || !owns {
				p.Revision = ""
				return p, err
			}
		}
	}
	if err = json.Unmarshal([]byte(verified), &p.verified); err != nil {
		return p, err
	}
	p.LastSuccessAt = &observed
	p.NextSyncAt = &deadline
	p.ErrorCode = code
	p.Status = state
	if !observed.IsZero() && epoch == b.epoch && publicationFresh(state, code, deadline, now) {
		p.Status = "ready"
		p.Stale = false
	}
	rows, err := tx.QueryContext(ctx, s.query(`SELECT event_id,deleted,payload_json FROM calendar_publication_changes WHERE calendar_id=? AND binding=?`), id, b.key)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	p.changes = map[string]calendar.EventV2{}
	for rows.Next() {
		var key, payload string
		var deleted bool
		if err = rows.Scan(&key, &deleted, &payload); err != nil {
			return p, err
		}
		var e calendar.EventV2
		if !deleted {
			if err = json.Unmarshal([]byte(payload), &e); err != nil {
				return p, err
			}
		}
		p.changes[key] = e
	}
	if invitation || len(p.changes) > 0 {
		p.Revision = digestPublication([]any{p.Revision, p.changes})
		p.Status = "pending"
		p.Stale = true
	}
	return p, rows.Err()
}

func (s *Store) publishedEvents(ctx context.Context, tx *sql.Tx, p publishedCalendar, req GatewayEventQuery) ([]calendar.EventV2, error) {
	if p.Revision == "" {
		return nil, nil
	}
	query := "SELECT event_id,payload_json FROM calendar_publication_events WHERE calendar_id=?"
	args := []any{p.CalendarID}
	if req.EventID != "" {
		query += " AND event_id=?"
		// The series delta feed may include historical masters. Only return
		// parents represented in this calendar's published window.
		if p.Provider == "google" {
			query += ` AND (NOT is_master OR EXISTS(SELECT 1 FROM calendar_publication_events i WHERE i.calendar_id=calendar_publication_events.calendar_id AND i.series_id=calendar_publication_events.event_id AND NOT i.is_cancelled))`
		}
		args = append(args, gatewayEventID(p.Provider, req.EventID))
	} else {
		query += " AND NOT is_master AND ((time_kind='timed' AND range_start<? AND range_end>?) OR (time_kind='date' AND range_start<? AND range_end>?))"
		args = append(args, gatewayInstant(req.Window.End), gatewayInstant(req.Window.Start), req.CivilEnd, req.CivilStart)
		if !req.ShowDeleted {
			query += " AND NOT is_cancelled"
		}
	}
	rows, err := tx.QueryContext(ctx, s.query(query+" ORDER BY event_id"), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []calendar.EventV2
	for rows.Next() {
		var id, payload string
		if err = rows.Scan(&id, &payload); err != nil {
			return nil, err
		}
		if _, changed := p.changes[id]; changed {
			continue
		}
		var e calendar.EventV2
		if err = json.Unmarshal([]byte(payload), &e); err != nil {
			return nil, err
		}
		if e.ID != id || e.CalendarID != p.CalendarID || e.Provider != p.Provider {
			return nil, ErrAuthorityChanged
		}
		events = append(events, e)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for id, e := range p.changes {
		if e.ID == "" {
			continue
		}
		if req.EventID != "" {
			if id == gatewayEventID(p.Provider, req.EventID) {
				events = append(events, e)
			}
			continue
		}
		row, err := publicationRow(p.CalendarID, p.Provider, e)
		if err != nil {
			return nil, err
		}
		if row.Master || row.Cancelled && !req.ShowDeleted {
			continue
		}
		if row.Kind == "timed" && row.Start < gatewayInstant(req.Window.End) && row.End > gatewayInstant(req.Window.Start) || row.Kind == "date" && row.Start < req.CivilEnd && row.End > req.CivilStart {
			events = append(events, e)
		}
	}
	return events, nil
}

func (s *Store) listPublications(ctx context.Context, ids []string, start, end time.Time, eventID string, now time.Time) ([]calendar.EventV2, []CachedSourceStatus, error) {
	if eventID == "" && !end.After(start) {
		return nil, nil, errors.New("invalid publication range")
	}
	tx, err := s.db.BeginTx(ctx, cachedPageReadTxOptions(s.dialect))
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	civilEnd := end.UTC()
	if civilEnd != civilEnd.Truncate(24*time.Hour) {
		civilEnd = civilEnd.AddDate(0, 0, 1)
	}
	req := GatewayEventQuery{EventID: eventID, Window: SyncWindow{Start: start, End: end}, CivilStart: start.UTC().Format(calendar.DateLayout), CivilEnd: civilEnd.Format(calendar.DateLayout)}
	captured := make([]publishedCalendar, len(ids))
	items := make([][]calendar.EventV2, len(ids))
	for i, id := range ids {
		p, err := s.publishedCalendar(ctx, tx, id, now)
		if err != nil {
			return nil, nil, err
		}
		captured[i] = p
		items[i], err = s.publishedEvents(ctx, tx, p, req)
		if err != nil {
			return nil, nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, err
	}
	// Recheck authorization after decoding, without promoting the first snapshot.
	check, err := s.db.BeginTx(ctx, cachedPageReadTxOptions(s.dialect))
	if err != nil {
		return nil, nil, err
	}
	defer check.Rollback()
	var events []calendar.EventV2
	var sources []CachedSourceStatus
	for i, p := range captured {
		live, err := s.publishedCalendar(ctx, check, p.CalendarID, now)
		if err != nil {
			return nil, nil, err
		}
		if live.Status == "unavailable" || live.binding.key != p.binding.key || live.Revision == "" && p.Revision != "" {
			sources = append(sources, CachedSourceStatus{CalendarID: p.CalendarID, Provider: p.Provider, Status: "unavailable", Stale: true})
			continue
		}
		if live.Stale || live.Revision != p.Revision {
			p.Stale = true
			p.ErrorCode = live.ErrorCode
		}
		if eventID == "" && (start.Before(p.WindowStart) || end.After(p.WindowEnd)) {
			p.Stale = true
		}
		events = append(events, items[i]...)
		sources = append(sources, p.CachedSourceStatus)
	}
	return events, sources, check.Commit()
}

func (s *Store) PublishedEvent(ctx context.Context, ref calendar.EventRef) (*calendar.EventV2, error) {
	if ref.EventID == "" || ref.CalendarID == "" {
		return nil, ErrNotFound
	}
	items, _, err := s.listPublications(ctx, []string{ref.CalendarID}, time.Time{}, time.Time{}, ref.EventID, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if len(items) != 1 || strings.EqualFold(items[0].Status, "cancelled") {
		return nil, ErrNotFound
	}
	return &items[0], nil
}

func (s *Store) recordPublicationChange(ctx context.Context, tx *sql.Tx, id, key string, event *calendar.EventV2) error {
	if !s.Publishes() {
		return nil
	}
	b, err := s.publicationBinding(ctx, tx, id)
	if err != nil {
		return err
	}
	var generation int64
	if err = tx.QueryRowContext(ctx, s.query("SELECT generation FROM calendar_sync_state WHERE calendar_id=?"), id).Scan(&generation); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if b.provider == "apple" {
		key, err = s.applePublishedKey(ctx, tx, id, key)
		if err != nil {
			return err
		}
		if event != nil {
			copy := *event
			copy.ID = key
			event = &copy
		}
	}
	payload := ""
	if event != nil {
		row, err := publicationRow(id, b.provider, *event)
		if err != nil {
			return err
		}
		payload = row.Payload
	}
	_, err = tx.ExecContext(ctx, s.query(`INSERT INTO calendar_publication_changes(calendar_id,event_id,binding,generation,deleted,payload_json) VALUES(?,?,?,?,?,?)
 ON CONFLICT(calendar_id,event_id) DO UPDATE SET binding=excluded.binding,generation=excluded.generation,deleted=excluded.deleted,payload_json=excluded.payload_json`), id, gatewayEventID(b.provider, key), b.key, generation, event == nil, payload)
	return err
}

func (st CachedSourceStatus) ValidUntil() *time.Time {
	if st.Revision == "" || st.NextSyncAt == nil {
		return nil
	}
	deadline := st.NextSyncAt.Add(publicationGrace)
	return &deadline
}

// Compare the same requested interval without logging identifiers or payloads.
// Shadow failures never replace the serving response or cause provider reads.
func (s *Store) comparePublication(ctx context.Context, ids []string, start, end time.Time, rows []calendar.EventV2, statuses []CachedSourceStatus) {
	began := time.Now()
	published, sources, err := s.listPublications(ctx, ids, start, end, "", began)
	if err != nil {
		log.Print("calendar shadow comparison unavailable")
		return
	}
	left := publicationComparisonIndex(rows, statuses)
	right := publicationComparisonIndex(published, sources)
	missing, changed, extra := 0, 0, 0
	for id, value := range left {
		if got, ok := right[id]; !ok {
			missing++
		} else if got != value {
			changed++
		}
	}
	for id := range right {
		if _, ok := left[id]; !ok {
			extra++
		}
	}
	ready := func(ss []CachedSourceStatus) int {
		n := 0
		for _, st := range ss {
			if !st.Stale && st.Status == "ready" {
				n++
			}
		}
		return n
	}
	log.Printf("calendar shadow missing=%d changed=%d extra=%d ready_before=%d ready_after=%d duration_ms=%d", missing, changed, extra, ready(statuses), ready(sources), time.Since(began).Milliseconds())
}

// Legacy sync payloads omit provider and use raw event IDs. Use the
// authorized source for that calendar when normalizing either representation.
func publicationComparisonIndex(events []calendar.EventV2, sources []CachedSourceStatus) map[string]string {
	providers := make(map[string]string, len(sources))
	for _, source := range sources {
		providers[source.CalendarID] = source.Provider
	}
	out := make(map[string]string, len(events))
	for _, e := range events {
		provider := e.Provider
		if provider == "" {
			provider = providers[e.CalendarID]
		}
		// Dayline does not expose the additional MCP recurrence classification.
		// The independent gateway comparison below checks that field exactly.
		if provider == "google" && e.RecurringEventID != "" && (e.InstanceKind == "exception" || e.InstanceKind == calendar.OrphanOccurrence) {
			e.InstanceKind = "occurrence"
		}
		row, err := publicationRow(e.CalendarID, provider, e)
		if err != nil || row.Master || row.Cancelled {
			continue
		}
		out[e.CalendarID+"\x00"+row.ID] = digestPublication(row.Payload)
	}
	return out
}
