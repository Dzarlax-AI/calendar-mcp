package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"calendar-mcp/internal/calendar"
)

// ConfigurePublications runs before the store is shared with handlers.
func (s *Store) ConfigurePublications(mode string, enabled bool) error {
	if mode != "" && mode != "off" && (mode != "shadow" && mode != "shared" || !enabled) {
		return errors.New("CALENDAR_PUBLICATION_MODE requires off, or shadow/shared with event read model enabled")
	}
	s.publicationMode = mode
	return nil
}
func (s *Store) ShadowReads() bool { return s != nil && s.publicationMode == "shadow" }
func (s *Store) SharedReads() bool { return s != nil && s.publicationMode == "shared" }
func (s *Store) Publishes() bool   { return s.SharedReads() || s.publicationMode == "shadow" }

const publicationGrace = 30 * time.Second

func digestPublication(v any) string {
	b, _ := json.Marshal(v)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

type publicationBinding struct {
	key, provider, grant, zone, revision string
	primary                              bool
	epoch                                int64
}

func (s *Store) publicationBinding(ctx context.Context, tx *sql.Tx, id string) (publicationBinding, error) {
	var b publicationBinding
	var account, revision, receipt, zone string
	err := tx.QueryRowContext(ctx, s.query(`SELECT a.id,a.provider,a.authorization_revision,c.detail_receipt,c.timezone,c.google_primary,
 COALESCE(g.grant_revision,''),COALESCE(m.epoch,0)
 FROM calendars c JOIN connections a ON a.id=c.connection_id
 LEFT JOIN gateway_calendar_grants g ON g.calendar_id=c.id AND g.connection_id=a.id AND g.detail_receipt=c.detail_receipt
 LEFT JOIN projection_mutation_guards m ON m.calendar_id=c.id
 WHERE c.id=? AND c.enabled AND c.can_read AND a.status='connected'`), id).Scan(&account, &b.provider, &revision, &receipt, &zone, &b.primary, &b.grant, &b.epoch)
	if err != nil {
		return b, err
	}
	b.revision = revision
	b.zone = zone
	b.primary = b.primary && b.provider == "google"
	b.key = digestPublication([]string{id, account, b.provider, revision, receipt, zone})
	return b, nil
}

// PublicationInput captures the working set at a successful page boundary.
// Provider-specific enrichment must finish outside a database transaction.
type PublicationInput struct {
	ConnectionRevision, SeriesCursor  string
	Previous                          []calendar.EventV2
	Unchanged                         bool
	inputHash                         string
	ID                                string
	Provider                          string
	Generation                        int64
	Window                            SyncWindow
	Events                            []calendar.EventV2
	SeriesComplete, DeletionsComplete bool
	VerifiedSeries                    map[string]string
	binding                           publicationBinding
	success, due                      time.Time
}

func (s *Store) PublicationCandidates(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, s.query(`SELECT c.id FROM calendars c JOIN connections a ON a.id=c.connection_id
 JOIN calendar_sync_state ss ON ss.calendar_id=c.id
 LEFT JOIN calendar_publications p ON p.calendar_id=c.id
 LEFT JOIN gateway_calendar_grants g ON g.calendar_id=c.id AND g.connection_id=a.id AND g.detail_receipt=c.detail_receipt
 WHERE c.can_read AND c.enabled AND a.status='connected' AND ss.status='ready' AND ss.last_success_at IS NOT NULL
 AND COALESCE(ss.last_error_code,'')='' AND (p.calendar_id IS NULL OR p.generation<>ss.generation OR p.grant_revision<>COALESCE(g.grant_revision,''))
 AND NOT EXISTS(SELECT 1 FROM projection_mutation_intents i WHERE i.calendar_id=c.id)
 AND NOT EXISTS(SELECT 1 FROM calendar_publication_leases l WHERE l.calendar_id=c.id AND l.generation=ss.generation AND l.grant_revision=COALESCE(g.grant_revision,'') AND l.expires_ms>?)
 ORDER BY ss.last_success_at,c.id`), time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) PreparePublication(ctx context.Context, id string) (PublicationInput, error) {
	var in PublicationInput
	tx, err := s.db.BeginTx(ctx, cachedPageReadTxOptions(s.dialect))
	if err != nil {
		return in, err
	}
	defer tx.Rollback()
	b, err := s.publicationBinding(ctx, tx, id)
	if err != nil {
		return in, err
	}
	state, err := s.gatewayReadySync(ctx, tx, id)
	if err != nil {
		return in, err
	}
	next := s.scanTime()
	if err = tx.QueryRowContext(ctx, s.query(s.timeProjection(`SELECT next_sync_at FROM calendar_sync_state WHERE calendar_id=? AND COALESCE(last_error_code,'')=''`, "next_sync_at")), id).Scan(&next); err != nil {
		return in, err
	}
	in = PublicationInput{ID: id, Provider: b.provider, binding: b, Generation: state.Generation, Window: SyncWindow{Start: state.WindowStart, End: state.WindowEnd}, success: *state.LastSuccessAt, due: next.Time, SeriesComplete: true}
	rows, err := tx.QueryContext(ctx, s.query(`SELECT payload_json FROM cached_events WHERE calendar_id=? AND NOT deleted ORDER BY event_id`), id)
	if err != nil {
		return in, err
	}
	defer rows.Close()
	for rows.Next() {
		var payload []byte
		if err = rows.Scan(&payload); err != nil {
			return in, err
		}
		var e calendar.EventV2
		if err = json.Unmarshal(payload, &e); err != nil {
			return in, err
		}
		e.CalendarID = id
		e.Provider = b.provider
		in.Events = append(in.Events, e)
	}
	if err = rows.Err(); err != nil {
		return in, err
	}
	in.ConnectionRevision = b.revision
	in.inputHash = digestPublication(in.Events)
	if b.provider == "google" || b.provider == "microsoft" {
		var hash, verified string
		var complete bool
		err = tx.QueryRowContext(ctx, s.query("SELECT input_hash,series_cursor,verified_series,series_complete FROM calendar_publications WHERE calendar_id=? AND binding=? AND window_start=? AND window_end=?"), id, b.key, gatewayInstant(in.Window.Start), gatewayInstant(in.Window.End)).Scan(&hash, &in.SeriesCursor, &verified, &complete)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return in, err
		}
		if err == nil {
			in.Unchanged = hash == in.inputHash && complete
			if err = json.Unmarshal([]byte(verified), &in.VerifiedSeries); err != nil {
				return in, err
			}
			old, err := tx.QueryContext(ctx, s.query("SELECT payload_json FROM calendar_publication_events WHERE calendar_id=? AND (is_master OR is_cancelled) ORDER BY event_id"), id)
			if err != nil {
				return in, err
			}
			defer old.Close()
			for old.Next() {
				var buf []byte
				var e calendar.EventV2
				if err = old.Scan(&buf); err != nil {
					return in, err
				}
				if err = json.Unmarshal(buf, &e); err != nil {
					return in, err
				}
				in.Previous = append(in.Previous, e)
			}
			if err = old.Err(); err != nil {
				return in, err
			}
		}
	}
	return in, tx.Commit()
}

func publicationRow(id, provider string, e calendar.EventV2) (gatewayEventRow, error) {
	e.CalendarID = id
	e.Provider = provider
	e.ID = gatewayEventID(provider, e.ID)
	if e.RecurringEventID != "" {
		e.RecurringEventID = gatewayEventID(provider, e.RecurringEventID)
	}
	// Only use the gateway's time and identity normalization. Apply visibility
	// and size limits independently at the gateway boundary.
	shape := e
	shape.Visibility = "public"
	row, ok, err := gatewayEventForPublication(GatewayCalendarGrant{Metadata: calendar.Calendar{ID: id, Provider: provider}, Class: GatewayPrivateAccess}, shape)
	if err != nil {
		return row, err
	}
	if !ok || e.ID == provider+":" {
		return row, errors.New("invalid publication event")
	}
	if row.Cancelled {
		e = calendar.EventV2{ID: e.ID, CalendarID: id, Provider: provider, Visibility: e.Visibility, Start: e.Start, End: e.End, OriginalStart: e.OriginalStart, RecurringEventID: e.RecurringEventID, InstanceKind: e.InstanceKind, Status: "cancelled"}
	}
	payload, err := json.Marshal(e)
	row.Payload = string(payload)
	return row, err
}

func (s *Store) PublishCalendar(ctx context.Context, in PublicationInput, now time.Time) error {
	id := in.ID
	aliases := map[string]string{}
	items := make(map[string]gatewayEventRow, len(in.Events))
	for _, e := range in.Events {
		row, err := publicationRow(id, in.Provider, e)
		if err != nil {
			return err
		}
		if prior, ok := items[row.ID]; ok && prior != row {
			return errors.New("conflicting publication identity")
		}
		if in.Provider == "apple" {
			key := appleGatewayID(row.ID)
			if old := aliases[key]; old != "" && old != row.ID {
				return errors.New("conflicting CalDAV identities")
			}
			aliases[key] = row.ID
		}
		items[row.ID] = row
	}
	series, err := json.Marshal(in.VerifiedSeries)
	if err != nil {
		return err
	}
	revision := digestPublication([]any{items, in.Window, in.SeriesComplete, in.DeletionsComplete, in.VerifiedSeries})
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	st, err := selectCalendarSyncStateForUpdate(ctx, s, tx, id)
	if err != nil {
		return err
	}
	if st.Status != "ready" || st.LastErrorCode != "" || st.Generation != in.Generation || st.LastSuccessAt == nil || !st.LastSuccessAt.Equal(in.success) || !st.NextSyncAt.Equal(in.due) || !st.WindowStart.Equal(in.Window.Start) || !st.WindowEnd.Equal(in.Window.End) {
		return ErrAuthorityChanged
	}
	if _, err = tx.ExecContext(ctx, s.query(`INSERT INTO projection_mutation_guards(calendar_id,epoch) VALUES(?,0) ON CONFLICT(calendar_id) DO UPDATE SET epoch=projection_mutation_guards.epoch`), id); err != nil {
		return err
	}
	b, err := s.publicationBinding(ctx, tx, id)
	if err != nil {
		return err
	}
	if b != in.binding {
		return ErrAuthorityChanged
	}
	if _, err = s.gatewayReadySync(ctx, tx, id); err != nil {
		return err
	}
	// A slower ordinary shadow task cannot overwrite an enriched generation.
	if s.ShadowReads() && in.Provider == "google" && !in.SeriesComplete {
		var enriched bool
		if err = tx.QueryRowContext(ctx, s.query("SELECT EXISTS(SELECT 1 FROM calendar_publications WHERE calendar_id=? AND binding=? AND generation=? AND mutation_epoch=? AND grant_revision=? AND series_complete)"), id, b.key, in.Generation, b.epoch, b.grant).Scan(&enriched); err != nil {
			return err
		}
		if enriched {
			return nil
		}
	}
	var previous string
	err = tx.QueryRowContext(ctx, s.query("SELECT revision FROM calendar_publications WHERE calendar_id=?"), id).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = tx.ExecContext(ctx, s.query(`INSERT INTO calendar_publications(calendar_id,binding,generation,mutation_epoch,revision,window_start,window_end,succeeded_at,due_at,grant_revision,series_complete,deletions_complete,verified_series,series_cursor,input_hash)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(calendar_id) DO UPDATE SET series_cursor=excluded.series_cursor,input_hash=excluded.input_hash,binding=excluded.binding,generation=excluded.generation,mutation_epoch=excluded.mutation_epoch,revision=excluded.revision,window_start=excluded.window_start,window_end=excluded.window_end,succeeded_at=excluded.succeeded_at,due_at=excluded.due_at,grant_revision=excluded.grant_revision,series_complete=excluded.series_complete,deletions_complete=excluded.deletions_complete,verified_series=excluded.verified_series`),
		id, b.key, in.Generation, b.epoch, revision, gatewayInstant(in.Window.Start), gatewayInstant(in.Window.End), gatewayInstant(in.success), gatewayInstant(in.due), b.grant, in.SeriesComplete, in.DeletionsComplete, string(series), in.SeriesCursor, in.inputHash)
	if err != nil {
		return err
	}
	if previous != revision {
		rows, err := tx.QueryContext(ctx, s.query("SELECT event_id,payload_json FROM calendar_publication_events WHERE calendar_id=?"), id)
		if err != nil {
			return err
		}
		old := map[string]string{}
		for rows.Next() {
			var key, payload string
			if err = rows.Scan(&key, &payload); err != nil {
				rows.Close()
				return err
			}
			old[key] = payload
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err = rows.Close(); err != nil {
			return err
		}
		for key, payload := range old {
			if row, ok := items[key]; ok && row.Payload == payload {
				continue
			}
			if _, err = tx.ExecContext(ctx, s.query("DELETE FROM calendar_publication_events WHERE calendar_id=? AND event_id=?"), id, key); err != nil {
				return err
			}
		}
		stmt, err := tx.PrepareContext(ctx, s.query(`INSERT INTO calendar_publication_events(calendar_id,event_id,series_id,is_master,is_cancelled,time_kind,range_start,range_end,payload_json) VALUES(?,?,?,?,?,?,?,?,?)`))
		if err != nil {
			return err
		}
		defer stmt.Close()
		for key, row := range items {
			if old[key] == row.Payload {
				continue
			}
			if _, err = stmt.ExecContext(ctx, id, row.ID, row.Series, row.Master, row.Cancelled, row.Kind, row.Start, row.End, row.Payload); err != nil {
				return err
			}
		}
	}
	// A later completed generation must confirm a write before it may retire it.
	changes, err := tx.QueryContext(ctx, s.query("SELECT event_id,deleted,payload_json FROM calendar_publication_changes WHERE calendar_id=? AND generation<? AND binding=?"), id, in.Generation, b.key)
	if err != nil {
		return err
	}
	var settled []string
	for changes.Next() {
		var key, payload string
		var deleted bool
		if err = changes.Scan(&key, &deleted, &payload); err != nil {
			changes.Close()
			return err
		}
		row, ok := items[key]
		if !deleted && !ok && outsidePublicationWindow(payload, in.Window, b.provider, b.zone) || deleted && (!ok || row.Cancelled) || !deleted && ok && (row.Cancelled || confirmsPublicationChange(payload, row.Payload)) {
			settled = append(settled, key)
		}
	}
	if err = changes.Err(); err != nil {
		changes.Close()
		return err
	}
	if err = changes.Close(); err != nil {
		return err
	}
	for _, key := range settled {
		if _, err = tx.ExecContext(ctx, s.query("DELETE FROM calendar_publication_changes WHERE calendar_id=? AND event_id=?"), id, key); err != nil {
			return err
		}
	}
	if s.SharedReads() && b.grant != "" {
		grants, err := s.gatewayCalendarGrants(ctx, tx, now, id)
		if err != nil {
			return err
		}
		if len(grants) == 1 && grants[0].Revision == b.grant {
			var filtered []gatewayEventRow
			for _, e := range in.Events {
				row, ok, err := gatewayEventForPublication(grants[0], gatewayPresentation(e))
				if err != nil {
					return err
				}
				if ok {
					filtered = append(filtered, row)
				}
			}
			if err = s.reconcileGatewayWritePoints(ctx, tx, id, b.grant, b.epoch, in.success, filtered); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// A newer provider edit supersedes a confirmed local update even if its ETag changed.
func confirmsPublicationChange(previous, current string) bool {
	if sameGatewayReceiptPayload(previous, current) {
		return true
	}
	var a, b calendar.EventV2
	if json.Unmarshal([]byte(previous), &a) != nil || json.Unmarshal([]byte(current), &b) != nil {
		return false
	}
	if a.Provider == "apple" && b.Provider == "apple" && a.ETag != "" && gatewayPresentation(a).ETag == gatewayPresentation(b).ETag {
		return true
	}
	return a.Updated != nil && b.Updated != nil && b.Updated.After(*a.Updated)
}

// ClaimPublication fences duplicate provider work across worker processes.
// A later generation can start immediately. A crash only delays the current
// generation until the bounded worker deadline.
func (s *Store) ClaimPublication(ctx context.Context, in PublicationInput, now time.Time, ttl time.Duration) error {
	if ttl <= 0 {
		return ErrAuthorityChanged
	}
	res, err := s.db.ExecContext(ctx, s.query(`INSERT INTO calendar_publication_leases(calendar_id,generation,grant_revision,expires_ms)
 SELECT calendar_id,generation,?,? FROM calendar_sync_state WHERE calendar_id=? AND generation=? AND status='ready'
 ON CONFLICT(calendar_id) DO UPDATE SET generation=excluded.generation, grant_revision=excluded.grant_revision,expires_ms=excluded.expires_ms
 WHERE calendar_publication_leases.generation<excluded.generation OR calendar_publication_leases.grant_revision<>excluded.grant_revision OR calendar_publication_leases.expires_ms<=?`),
		in.binding.grant, now.Add(ttl).UnixMilli(), in.ID, in.Generation, now.UnixMilli())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrAuthorityChanged
	}
	return nil
}

// Join the legacy worker's bounded evidence with the independent local rows.
// The ordinary publisher repeats the generation and authority checks on commit.
func (s *Store) ClassifyShadowSeries(ctx context.Context, t GatewayPublicationTicket, classify func([]calendar.EventV2) bool, now time.Time) error {
	if !s.ShadowReads() || t.Grant.Metadata.Provider != "google" || !now.Before(t.Grant.HardVerifiedUntil) {
		return ErrAuthorityChanged
	}
	in, err := s.PreparePublication(ctx, t.State.CalendarID)
	if err != nil {
		return err
	}
	if in.Generation != t.State.Generation || in.binding.grant != t.Grant.Revision || in.ConnectionRevision != t.Grant.ConnectionRevision || in.binding.epoch != t.MutationEpoch || !in.Window.Start.Equal(t.State.WindowStart) || !in.Window.End.Equal(t.State.WindowEnd) {
		return ErrAuthorityChanged
	}
	in.SeriesComplete = classify(in.Events)
	in.SeriesCursor = ""
	in.VerifiedSeries = nil
	return s.PublishCalendar(ctx, in, now)
}
