package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"

	"calendar-mcp/internal/calendar"
)

var ErrCalendarSyncLeaseLost = errors.New("calendar sync lease is no longer owned by this worker")

// ListDueEventSyncQuarantine returns at most limit active repairable objects
// for a calendar already owned by state. The caller must still apply its
// result through the lease-protected mutation method below.
func (s *Store) ListDueEventSyncQuarantine(ctx context.Context, state CalendarSyncState, now time.Time, limit int) ([]CalendarSyncQuarantine, error) {
	if state.CalendarID == "" || state.LeaseOwner == "" {
		return nil, ErrCalendarSyncLeaseLost
	}
	if limit <= 0 {
		return []CalendarSyncQuarantine{}, nil
	}
	q := `SELECT calendar_id, object_id, etag, error_code, first_seen_at, last_seen_at, next_repair_at, repair_attempts, active, provider_mutation_authorized_etag
		FROM calendar_sync_quarantine WHERE calendar_id=? AND active=? AND next_repair_at<=?
		ORDER BY next_repair_at, object_id LIMIT ?`
	rows, err := s.db.QueryContext(ctx, s.query(q), state.CalendarID, true, now, limit)
	if err != nil {
		return nil, fmt.Errorf("list due event sync quarantine: %w", err)
	}
	defer func() { _ = rows.Close() }()
	items := make([]CalendarSyncQuarantine, 0, limit)
	for rows.Next() {
		var item CalendarSyncQuarantine
		if err := rows.Scan(&item.CalendarID, &item.ObjectID, &item.ETag, &item.ErrorCode, &item.FirstSeenAt, &item.LastSeenAt, &item.NextRepairAt, &item.RepairAttempts, &item.Active, &item.ProviderMutationAuthorizedETag); err != nil {
			return nil, fmt.Errorf("scan due event sync quarantine: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate due event sync quarantine: %w", err)
	}
	return items, nil
}

// ListActiveEventSyncQuarantineDiagnostics returns a bounded, paginated
// operator view. The raw payload is deliberately excluded; callers must use
// GetRawEventSyncArtifact with the exact object identity after authorization.
func (s *Store) ListActiveEventSyncQuarantineDiagnostics(ctx context.Context, limit, offset int) ([]EventSyncQuarantineDiagnostic, error) {
	if limit <= 0 {
		return []EventSyncQuarantineDiagnostic{}, nil
	}
	if offset < 0 {
		return nil, errors.New("event sync quarantine offset must not be negative")
	}
	q := `SELECT q.calendar_id, q.object_id, q.etag, q.error_code, q.first_seen_at, q.last_seen_at, q.next_repair_at, q.repair_attempts, q.active,
		c.name, conn.provider, s.status, s.last_success_at, s.last_error_code,
		a.etag, a.payload_sha256, a.content_type, a.provider_status, a.provider_reason, a.truncated, a.captured_at, a.expires_at
		FROM calendar_sync_quarantine q
		JOIN calendars c ON c.id=q.calendar_id
		JOIN connections conn ON conn.id=c.connection_id
		LEFT JOIN calendar_sync_state s ON s.calendar_id=q.calendar_id
		LEFT JOIN calendar_sync_raw_artifacts a ON a.calendar_id=q.calendar_id AND a.object_id=q.object_id AND a.etag=q.etag AND a.expires_at>?
		WHERE q.active=?
		ORDER BY q.last_seen_at DESC, q.calendar_id, q.object_id LIMIT ? OFFSET ?`
	rows, err := s.db.QueryContext(ctx, s.query(q), time.Now().UTC(), true, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list active event sync quarantine diagnostics: %w", err)
	}
	defer func() { _ = rows.Close() }()
	items := make([]EventSyncQuarantineDiagnostic, 0, limit)
	for rows.Next() {
		item, err := scanEventSyncQuarantineDiagnostic(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active event sync quarantine diagnostics: %w", err)
	}
	return items, nil
}

// GetActiveEventSyncQuarantineDiagnostic returns one active object plus safe
// artifact metadata. It never decrypts the artifact payload.
func (s *Store) GetActiveEventSyncQuarantineDiagnostic(ctx context.Context, calendarID, objectID string) (*EventSyncQuarantineDiagnostic, error) {
	if calendarID == "" || objectID == "" {
		return nil, ErrNotFound
	}
	q := `SELECT q.calendar_id, q.object_id, q.etag, q.error_code, q.first_seen_at, q.last_seen_at, q.next_repair_at, q.repair_attempts, q.active,
		c.name, conn.provider, s.status, s.last_success_at, s.last_error_code,
		a.etag, a.payload_sha256, a.content_type, a.provider_status, a.provider_reason, a.truncated, a.captured_at, a.expires_at
		FROM calendar_sync_quarantine q
		JOIN calendars c ON c.id=q.calendar_id
		JOIN connections conn ON conn.id=c.connection_id
		LEFT JOIN calendar_sync_state s ON s.calendar_id=q.calendar_id
		LEFT JOIN calendar_sync_raw_artifacts a ON a.calendar_id=q.calendar_id AND a.object_id=q.object_id AND a.etag=q.etag AND a.expires_at>?
		WHERE q.calendar_id=? AND q.object_id=? AND q.active=?`
	item, err := scanEventSyncQuarantineDiagnostic(s.db.QueryRowContext(ctx, s.query(q), time.Now().UTC(), calendarID, objectID, true))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get active event sync quarantine diagnostic: %w", err)
	}
	return &item, nil
}

// ListRecentEventSyncProviderCorrections returns the bounded operator audit
// trail for repairs that changed provider data and then passed revalidation.
// It deliberately does not join quarantine: corrected objects are resolved.
func (s *Store) ListRecentEventSyncProviderCorrections(ctx context.Context, limit int) ([]EventSyncProviderCorrection, error) {
	if limit <= 0 {
		return []EventSyncProviderCorrection{}, nil
	}
	rows, err := s.db.QueryContext(ctx, s.query(`SELECT p.calendar_id, p.object_id, p.outcome, p.corrected_at, c.name, conn.provider
		FROM calendar_sync_provider_corrections p
		JOIN calendars c ON c.id=p.calendar_id
		JOIN connections conn ON conn.id=c.connection_id
		ORDER BY p.corrected_at DESC, p.calendar_id, p.object_id LIMIT ?`), limit)
	if err != nil {
		return nil, fmt.Errorf("list recent event sync provider corrections: %w", err)
	}
	defer func() { _ = rows.Close() }()
	items := make([]EventSyncProviderCorrection, 0, limit)
	for rows.Next() {
		var item EventSyncProviderCorrection
		if err := rows.Scan(&item.CalendarID, &item.ObjectID, &item.Outcome, &item.CorrectedAt, &item.CalendarName, &item.Provider); err != nil {
			return nil, fmt.Errorf("scan recent event sync provider correction: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate recent event sync provider corrections: %w", err)
	}
	return items, nil
}

// ScheduleEventSyncObjectRepair makes one active object due now and wakes an
// unleased calendar so the worker can claim it immediately. A row that is
// already due is left untouched, making repeated operator requests harmless.
func (s *Store) ScheduleEventSyncObjectRepair(ctx context.Context, calendarID, objectID, expectedETag string, now time.Time) (bool, error) {
	if calendarID == "" || objectID == "" || expectedETag == "" {
		return false, ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin schedule event sync object repair: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Match the worker's state -> quarantine order. An expired lease can
	// otherwise let a scheduler hold quarantine while waiting on the worker.
	// A missing sync state is allowed, preserving authorization semantics.
	if s.dialect == DialectSQLite {
		if _, err := tx.ExecContext(ctx, s.query(`UPDATE calendar_sync_state SET updated_at=updated_at WHERE calendar_id=?`), calendarID); err != nil {
			return false, fmt.Errorf("lock event sync repair schedule: %w", err)
		}
	} else {
		var locked string
		err := tx.QueryRowContext(ctx, s.query(`SELECT calendar_id FROM calendar_sync_state WHERE calendar_id=? FOR NO KEY UPDATE`), calendarID).Scan(&locked)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("lock event sync repair schedule: %w", err)
		}
	}
	// The diagnostics handler is the authenticated operator boundary. Bind the
	// grant to the current ETag so a later provider version needs a new click.
	authorization, err := tx.ExecContext(ctx, s.query(`UPDATE calendar_sync_quarantine
		SET provider_mutation_authorized_etag=etag
		WHERE calendar_id=? AND object_id=? AND active=? AND etag=?`), calendarID, objectID, true, expectedETag)
	if err != nil {
		return false, fmt.Errorf("authorize event sync object repair: %w", err)
	}
	authorized, err := authorization.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read event sync object repair authorization: %w", err)
	}
	if authorized == 0 {
		var active bool
		if err := tx.QueryRowContext(ctx, s.query(`SELECT active FROM calendar_sync_quarantine WHERE calendar_id=? AND object_id=?`), calendarID, objectID).Scan(&active); errors.Is(err, sql.ErrNoRows) || !active {
			return false, ErrNotFound
		} else if err != nil {
			return false, fmt.Errorf("read event sync object repair authorization: %w", err)
		}
		return false, ErrEventSyncRepairETagMismatch
	}
	result, err := tx.ExecContext(ctx, s.query(`UPDATE calendar_sync_quarantine SET next_repair_at=?
		WHERE calendar_id=? AND object_id=? AND active=? AND etag=? AND next_repair_at>?`), now, calendarID, objectID, true, expectedETag, now)
	if err != nil {
		return false, fmt.Errorf("schedule event sync object repair: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read scheduled event sync object repair: %w", err)
	}
	var active bool
	err = tx.QueryRowContext(ctx, s.query(`SELECT active FROM calendar_sync_quarantine WHERE calendar_id=? AND object_id=?`), calendarID, objectID).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) || !active {
		return false, ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("read event sync object repair: %w", err)
	}
	// A parked/future calendar is otherwise invisible to ClaimDueCalendarSync.
	// Do not disturb an active lease; the current worker owns its schedule.
	if _, err := tx.ExecContext(ctx, s.query(s.eventSyncTimeComparisons(`UPDATE calendar_sync_state SET next_sync_at=?, updated_at=?
		WHERE calendar_id=? AND next_sync_at>? AND (lease_owner IS NULL OR lease_until IS NULL OR lease_until<=?)`)), now, now, calendarID, now, now); err != nil {
		return false, fmt.Errorf("wake calendar for event sync repair: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit event sync object repair: %w", err)
	}
	return changed == 1, nil
}

// ConsumeEventSyncProviderMutationAuthorization atomically spends the
// operator's ETag-bound authorization while the worker still owns the
// calendar lease. A process crash after this point requires a fresh explicit
// operator action instead of risking an unapproved provider mutation retry.
func (s *Store) ConsumeEventSyncProviderMutationAuthorization(ctx context.Context, state CalendarSyncState, calendarID, objectID, etag string, now time.Time) (bool, error) {
	if state.CalendarID == "" || state.LeaseOwner == "" || state.CalendarID != calendarID || objectID == "" || etag == "" {
		return false, ErrCalendarSyncLeaseLost
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin consume event sync repair authorization: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockCalendarSyncLease(ctx, s, tx, state, now); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, s.query(`UPDATE calendar_sync_quarantine SET provider_mutation_authorized_etag=''
		WHERE calendar_id=? AND object_id=? AND active=? AND etag=? AND provider_mutation_authorized_etag=?`), calendarID, objectID, true, etag, etag)
	if err != nil {
		return false, fmt.Errorf("consume event sync repair authorization: %w", err)
	}
	consumed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read consumed event sync repair authorization: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit event sync repair authorization: %w", err)
	}
	return consumed == 1, nil
}

func scanEventSyncQuarantineDiagnostic(row scanner) (EventSyncQuarantineDiagnostic, error) {
	var item EventSyncQuarantineDiagnostic
	var lastSuccess sql.NullTime
	var syncStatus, lastError sql.NullString
	var artifactETag, hash, contentType, providerReason sql.NullString
	var providerStatus sql.NullInt64
	var truncated sql.NullBool
	var captured, expires sql.NullTime
	if err := row.Scan(&item.CalendarID, &item.ObjectID, &item.ETag, &item.ErrorCode, &item.FirstSeenAt, &item.LastSeenAt, &item.NextRepairAt, &item.RepairAttempts, &item.Active,
		&item.CalendarName, &item.Provider, &syncStatus, &lastSuccess, &lastError,
		&artifactETag, &hash, &contentType, &providerStatus, &providerReason, &truncated, &captured, &expires); err != nil {
		return item, err
	}
	item.SyncStatus, item.LastErrorCode = syncStatus.String, lastError.String
	if lastSuccess.Valid {
		item.LastSuccessAt = &lastSuccess.Time
	}
	if artifactETag.Valid {
		item.Artifact = &RawEventSyncArtifactMetadata{ETag: artifactETag.String, PayloadSHA256: hash.String, ContentType: contentType.String, ProviderStatus: int(providerStatus.Int64), ProviderReason: providerReason.String, Truncated: truncated.Bool, CapturedAt: captured.Time, ExpiresAt: expires.Time}
	}
	return item, nil
}

// ApplyEventSyncObjectRepair applies a single repair outcome while the same
// calendar lease remains current. It never changes the opaque main cursor.
func (s *Store) ApplyEventSyncObjectRepair(ctx context.Context, state CalendarSyncState, batch EventSyncRepairBatch, now time.Time) error {
	if state.CalendarID == "" || state.LeaseOwner == "" || batch.ObjectID == "" {
		return ErrCalendarSyncLeaseLost
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin event sync object repair: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockCalendarSyncLease(ctx, s, tx, state, now); err != nil {
		return err
	}
	switch batch.Outcome {
	case calendar.EventSyncObjectReplaceMembership, calendar.EventSyncObjectProviderCorrected:
		if len(batch.Upserts) == 0 {
			return errors.New("repair replacement requires event membership")
		}
		members := make(map[string]struct{}, len(batch.Upserts))
		for _, upsert := range batch.Upserts {
			if upsert.SourceObjectID != "" && upsert.SourceObjectID != batch.ObjectID {
				return errors.New("repair membership object does not match quarantine object")
			}
			members[upsert.Event.ID] = struct{}{}
		}
		if err := tombstoneMissingObjectMembers(ctx, s, tx, state.CalendarID, batch.ObjectID, members, state.Generation, now); err != nil {
			return err
		}
		for _, upsert := range batch.Upserts {
			event := upsert.Event
			event.CalendarID = state.CalendarID
			if err := upsertCachedEvent(ctx, s, tx, event, batch.ObjectID, state.Generation, now); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, s.query(`INSERT INTO calendar_sync_objects(calendar_id, object_id, etag, sync_generation)
			VALUES (?, ?, ?, ?) ON CONFLICT(calendar_id, object_id) DO UPDATE SET etag=excluded.etag, sync_generation=excluded.sync_generation`), state.CalendarID, batch.ObjectID, batch.ETag, state.Generation); err != nil {
			return fmt.Errorf("upsert repaired calendar sync object: %w", err)
		}
		if err := clearEventSyncQuarantine(ctx, s, tx, state.CalendarID, batch.ObjectID); err != nil {
			return err
		}
		if batch.Outcome == calendar.EventSyncObjectProviderCorrected {
			if _, err := tx.ExecContext(ctx, s.query(`INSERT INTO calendar_sync_provider_corrections(calendar_id, object_id, outcome, corrected_at)
				VALUES (?, ?, ?, ?)`), state.CalendarID, batch.ObjectID, string(batch.Outcome), now); err != nil {
				return fmt.Errorf("record provider correction: %w", err)
			}
		}
	case calendar.EventSyncObjectAbsentFromProjection, calendar.EventSyncObjectProviderDeleted:
		if _, err := tx.ExecContext(ctx, s.query(`UPDATE cached_events SET deleted=?, sync_generation=?, synced_at=?
			WHERE calendar_id=? AND source_object_id=? AND deleted=?`), true, state.Generation, now, state.CalendarID, batch.ObjectID, false); err != nil {
			return fmt.Errorf("tombstone repaired object membership: %w", err)
		}
		if _, err := tx.ExecContext(ctx, s.query(`DELETE FROM calendar_sync_objects WHERE calendar_id=? AND object_id=?`), state.CalendarID, batch.ObjectID); err != nil {
			return fmt.Errorf("delete repaired calendar sync object: %w", err)
		}
		if err := clearEventSyncQuarantine(ctx, s, tx, state.CalendarID, batch.ObjectID); err != nil {
			return err
		}
	case calendar.EventSyncObjectStillQuarantined:
		if batch.Warning == nil || batch.Warning.ObjectID != batch.ObjectID || batch.Warning.ErrorCode != string(calendar.EventSyncProtocol) {
			return errors.New("repair quarantine result requires matching protocol warning")
		}
		if err := upsertEventSyncWarning(ctx, s, tx, state.CalendarID, *batch.Warning, now); err != nil {
			return err
		}
		if batch.NextRepairAt != nil {
			if _, err := tx.ExecContext(ctx, s.query(`UPDATE calendar_sync_quarantine SET next_repair_at=?, repair_attempts=repair_attempts+1
				WHERE calendar_id=? AND object_id=? AND active=?`), *batch.NextRepairAt, state.CalendarID, batch.ObjectID, true); err != nil {
				return fmt.Errorf("reschedule quarantined repair: %w", err)
			}
		}
	default:
		return errors.New("unknown event sync repair outcome")
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit event sync object repair: %w", err)
	}
	return nil
}

// EnsureCalendarSyncStates creates projection state for every readable
// calendar. Existing cursors and leases are intentionally preserved.
func (s *Store) EnsureCalendarSyncStates(ctx context.Context, now time.Time, window SyncWindow) error {
	if !window.End.After(window.Start) {
		return errors.New("calendar sync window end must be after start")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin ensure calendar sync states: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	fenceID, fenced, err := s.acquireSourceStateFenceTx(ctx, tx, now)
	if err != nil {
		return fmt.Errorf("fence calendar window update: %w", err)
	}
	rows, err := tx.QueryContext(ctx, s.query(`SELECT c.id, conn.provider, EXISTS(SELECT 1 FROM sync_rules r WHERE r.source_calendar_id=c.id AND r.sync_mode=? AND r.state<>'archived')
		FROM calendars c JOIN connections conn ON conn.id=c.connection_id
		WHERE c.can_read=? AND c.enabled=? AND conn.status=? ORDER BY conn.id,c.id`), "cached_instances", true, true, "connected")
	if err != nil {
		return fmt.Errorf("list readable calendars: %w", err)
	}
	type calendarSource struct {
		id, provider string
		copySource   bool
	}
	var calendars []calendarSource
	for rows.Next() {
		var value calendarSource
		if err := rows.Scan(&value.id, &value.provider, &value.copySource); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan readable calendar: %w", err)
		}
		calendars = append(calendars, value)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate readable calendars: %w", err)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, value := range calendars {
		if value.copySource && !fenced {
			continue
		}
		if err := lockCalendarConnection(ctx, s, tx, value.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.query(`INSERT INTO calendar_sync_state(calendar_id, strategy, cursor, window_start, window_end, generation, status, next_sync_at, updated_at)
			VALUES (?, ?, '', ?, ?, 0, 'pending', ?, ?) ON CONFLICT(calendar_id) DO NOTHING`), value.id, value.provider, window.Start, window.End, now, now); err != nil {
			return fmt.Errorf("create calendar sync state: %w", err)
		}
		state, err := selectCalendarSyncStateForUpdate(ctx, s, tx, value.id)
		if err != nil {
			return fmt.Errorf("read calendar sync state: %w", err)
		}
		if state.WindowStart.Equal(window.Start) && state.WindowEnd.Equal(window.End) {
			continue
		}
		res, err := tx.ExecContext(ctx, s.query(s.eventSyncTimeComparisons(`UPDATE calendar_sync_state
			SET strategy=?, cursor='', window_start=?, window_end=?, generation=generation+1,
				status=CASE WHEN status='parked' THEN status ELSE ? END,
				next_sync_at=CASE WHEN status='parked' THEN next_sync_at ELSE ? END,
				last_error_code=CASE WHEN status='parked' THEN last_error_code ELSE NULL END,
				lease_owner=NULL, lease_until=NULL, updated_at=?
			WHERE calendar_id=? AND (lease_until IS NULL OR lease_until<=?)`)), value.provider, window.Start, window.End,
			"pending", now, now, value.id, now)
		if err != nil {
			return fmt.Errorf("reset calendar sync window: %w", err)
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			// A current lease owns this state. Its frozen window remains valid
			// until the worker succeeds, fails, or its lease expires.
			continue
		}
	}
	if fenced {
		if err = s.releaseSourceStateFenceTx(ctx, tx, fenceID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit ensure calendar sync states: %w", err)
	}
	return nil
}

// ClaimDueCalendarSync atomically takes one due or stale calendar lease.
func (s *Store) ClaimDueCalendarSync(ctx context.Context, workerID string, now, leaseUntil time.Time) (*CalendarSyncState, error) {
	if workerID == "" {
		return nil, errors.New("calendar sync worker ID is required")
	}
	if !leaseUntil.After(now) {
		return nil, errors.New("calendar sync lease must end after it starts")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin calendar sync claim: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	fenceID, fenced, err := s.acquireSourceStateFenceTx(ctx, tx, now)
	if err != nil {
		return nil, fmt.Errorf("fence calendar claim: %w", err)
	}
	q := `SELECT ss.calendar_id, ss.strategy, ss.cursor, ss.window_start, ss.window_end, ss.generation, ss.status, ss.next_sync_at,
		ss.last_started_at, ss.last_success_at, ss.last_error_code, ss.lease_owner, ss.lease_until
		FROM calendar_sync_state ss
		JOIN calendars c ON c.id=ss.calendar_id
		JOIN connections conn ON conn.id=c.connection_id
		WHERE (ss.status IN (?, ?, ?, ?, ?) OR (ss.status='parked' AND ss.last_error_code='auth' AND conn.provider='apple'))
			AND conn.status=? AND c.can_read=? AND c.enabled=? AND ss.next_sync_at<=? AND (ss.lease_until IS NULL OR ss.lease_until<=?)
			AND (? OR NOT EXISTS (SELECT 1 FROM sync_rules r WHERE r.source_calendar_id=ss.calendar_id AND r.sync_mode='cached_instances' AND r.state<>'archived'))
		ORDER BY ss.next_sync_at, ss.calendar_id LIMIT 1`
	if s.dialect == DialectSQLite && s.sqliteTimeUnit != 0 {
		q = strings.Replace(q, "ORDER BY ss.next_sync_at,", "ORDER BY "+s.sqliteInstantKey("ss.next_sync_at")+",", 1)
	}
	state, err := s.scanCalendarSyncState(tx.QueryRowContext(ctx, s.query(s.eventSyncTimeComparisons(s.timeProjection(q, "ss.window_start", "ss.window_end", "ss.next_sync_at", "ss.last_started_at", "ss.last_success_at", "ss.lease_until"))), "pending", "ready", "failed", "degraded", "syncing", "connected", true, true, now, now, fenced))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("select due calendar sync: %w", err)
	}
	// Lock the connection before the selected state, matching authority changes.
	state, err = selectCalendarSyncStateForUpdate(ctx, s, tx, state.CalendarID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, s.query(s.eventSyncTimeComparisons(`UPDATE calendar_sync_state
  SET generation=generation+1,status=?,lease_owner=?,lease_until=?,last_started_at=?,updated_at=?,
      last_success_at=CASE WHEN status='parked' AND last_error_code='auth' THEN NULL ELSE last_success_at END
  WHERE calendar_id=? AND generation=? AND next_sync_at<=? AND (lease_until IS NULL OR lease_until<=?)
   AND (status IN (?,?,?,?,?) OR (status='parked' AND last_error_code='auth' AND EXISTS(SELECT 1 FROM calendars c JOIN connections conn ON conn.id=c.connection_id WHERE c.id=calendar_sync_state.calendar_id AND conn.provider='apple')))
   AND EXISTS(SELECT 1 FROM calendars c JOIN connections conn ON conn.id=c.connection_id WHERE c.id=calendar_sync_state.calendar_id AND conn.status=? AND c.can_read=? AND c.enabled=TRUE)`)), "syncing", workerID, leaseUntil, now, now, state.CalendarID, state.Generation, now, now, "pending", "ready", "failed", "degraded", "syncing", "connected", true)
	if err != nil {
		return nil, fmt.Errorf("claim calendar sync: %w", err)
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if changed != 1 {
		return nil, nil
	}
	if fenced {
		if err = s.releaseSourceStateFenceTx(ctx, tx, fenceID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit calendar sync claim: %w", err)
	}
	state.Generation++
	if state.Status == "parked" && state.LastErrorCode == "auth" {
		state.LastSuccessAt = nil
	}
	state.Status, state.LeaseOwner, state.LeaseUntil, state.LastStartedAt = "syncing", workerID, &leaseUntil, &now
	return &state, nil
}

// RenewCalendarSyncLease extends a current worker claim without changing the
// cursor or state. The new deadline must be strictly later than the stored one.
func (s *Store) RenewCalendarSyncLease(ctx context.Context, state CalendarSyncState, now, leaseUntil time.Time) error {
	if !leaseUntil.After(now) {
		return ErrCalendarSyncLeaseLost
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin renew calendar sync lease: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockCalendarSyncLease(ctx, s, tx, state, now); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, s.query(s.eventSyncTimeComparisons(`UPDATE calendar_sync_state SET lease_until=?, updated_at=?
		WHERE calendar_id=? AND generation=? AND status=? AND lease_owner=? AND lease_until>? AND lease_until<?`)), leaseUntil, now,
		state.CalendarID, state.Generation, "syncing", state.LeaseOwner, now, leaseUntil)
	if err != nil {
		return fmt.Errorf("renew calendar sync lease: %w", err)
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrCalendarSyncLeaseLost
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit renew calendar sync lease: %w", err)
	}
	return nil
}

// ApplyEventSyncPage applies a page only while its claim is current. Cursor
// replacement and a full-generation sweep happen only on the final page.
func (s *Store) ApplyEventSyncPage(ctx context.Context, state CalendarSyncState, batch EventSyncBatch, final bool, now time.Time) error {
	if state.CalendarID == "" || state.LeaseOwner == "" {
		return ErrCalendarSyncLeaseLost
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin event sync page: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockCalendarSyncLease(ctx, s, tx, state, now); err != nil {
		return err
	}
	if err := s.applyEventSyncPageTx(ctx, tx, state, batch, final, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit event sync page: %w", err)
	}
	return nil
}

// applyEventSyncPageTx applies a page in an existing transaction. The caller
// must hold the current calendar sync lease and commits or rolls back all
// related projection and cursor updates together.
func (s *Store) applyEventSyncPageTx(ctx context.Context, tx *sql.Tx, state CalendarSyncState, batch EventSyncBatch, final bool, now time.Time) error {
	if zone := safeDiscoveryTimezone("google", batch.SourceTimeZone); zone != "" {
		_, err := tx.ExecContext(ctx, s.query(`UPDATE calendars SET timezone=? WHERE id=? AND timezone='' AND EXISTS (SELECT 1 FROM connections WHERE connections.id=calendars.connection_id AND connections.provider='google')`), zone, state.CalendarID)
		if err != nil {
			return fmt.Errorf("save source calendar timezone: %w", err)
		}
	}
	degradedCode := ""
	if batch.Degraded {
		degradedCode = batch.ErrorCode
		if degradedCode == "" {
			degradedCode = string(calendar.EventSyncProtocol)
		}
		if degradedCode != string(calendar.EventSyncProtocol) || !safeCalendarSyncCode(degradedCode) {
			return ErrInvalidSyncCode
		}
	}
	for _, warning := range batch.Warnings {
		if warning.ObjectID == "" || warning.ErrorCode != string(calendar.EventSyncProtocol) {
			return ErrInvalidSyncCode
		}
	}
	syncedAt := now
	objectMembers := make(map[string]map[string]struct{}, len(batch.Upserts))
	for _, upsert := range batch.Upserts {
		event := upsert.Event
		if event.CalendarID == "" {
			event.CalendarID = state.CalendarID
		}
		if event.CalendarID != state.CalendarID {
			return fmt.Errorf("event %q belongs to calendar %q, not claimed calendar %q", event.ID, event.CalendarID, state.CalendarID)
		}
		sourceObjectID := upsert.SourceObjectID
		if sourceObjectID == "" {
			sourceObjectID = event.ID
		}
		if sourceObjectID == "" {
			return errors.New("cached event source object ID is required")
		}
		members := objectMembers[sourceObjectID]
		if members == nil {
			members = make(map[string]struct{})
			objectMembers[sourceObjectID] = members
		}
		members[event.ID] = struct{}{}
	}
	deletedObjects := make(map[string]struct{}, len(batch.DeletedObjectIDs))
	for _, objectID := range batch.DeletedObjectIDs {
		if objectID == "" {
			return errors.New("deleted source object ID is required")
		}
		deletedObjects[objectID] = struct{}{}
	}
	for _, sourceObjectID := range batch.ReplacedObjectIDs {
		if sourceObjectID == "" {
			return errors.New("replaced source object ID is required")
		}
		if _, deleted := deletedObjects[sourceObjectID]; deleted {
			return fmt.Errorf("source object %q cannot be replaced and deleted in one batch", sourceObjectID)
		}
		members := objectMembers[sourceObjectID]
		if len(members) == 0 {
			return fmt.Errorf("replacement source object %q has no event membership; use DeletedObjectIDs for an empty object", sourceObjectID)
		}
		if err := tombstoneMissingObjectMembers(ctx, s, tx, state.CalendarID, sourceObjectID, members, state.Generation, syncedAt); err != nil {
			return err
		}
	}
	// Warnings are written before successful data. A valid upsert/delete for
	// the same object below clears it in this transaction, so stale warnings
	// can never win over confirmed provider state.
	for _, warning := range batch.Warnings {
		if err := upsertEventSyncWarning(ctx, s, tx, state.CalendarID, warning, syncedAt); err != nil {
			return err
		}
	}
	for _, upsert := range batch.Upserts {
		event := upsert.Event
		if event.CalendarID == "" {
			event.CalendarID = state.CalendarID
		}
		sourceObjectID := upsert.SourceObjectID
		if sourceObjectID == "" {
			sourceObjectID = event.ID
		}
		if err := upsertCachedEvent(ctx, s, tx, event, sourceObjectID, state.Generation, syncedAt); err != nil {
			return err
		}
		if err := clearEventSyncQuarantine(ctx, s, tx, state.CalendarID, sourceObjectID); err != nil {
			return err
		}
	}
	for _, eventID := range batch.DeletedEventIDs {
		if err := tombstoneCachedEvent(ctx, s, tx, calendar.EventRef{CalendarID: state.CalendarID, EventID: eventID}, state.Generation, syncedAt); err != nil {
			return err
		}
		if err := clearEventSyncQuarantine(ctx, s, tx, state.CalendarID, eventID); err != nil {
			return err
		}
	}
	for _, object := range batch.Objects {
		if object.ObjectID == "" {
			return errors.New("sync object ID is required")
		}
		if _, err := tx.ExecContext(ctx, s.query(`INSERT INTO calendar_sync_objects(calendar_id, object_id, etag, sync_generation)
			VALUES (?, ?, ?, ?) ON CONFLICT(calendar_id, object_id) DO UPDATE SET etag=excluded.etag, sync_generation=excluded.sync_generation`), state.CalendarID, object.ObjectID, object.ETag, state.Generation); err != nil {
			return fmt.Errorf("upsert calendar sync object: %w", err)
		}
	}
	for _, objectID := range batch.DeletedObjectIDs {
		if _, err := tx.ExecContext(ctx, s.query(`UPDATE cached_events SET deleted=?, sync_generation=?, synced_at=?
			WHERE calendar_id=? AND source_object_id=? AND deleted=?`), true, state.Generation, syncedAt, state.CalendarID, objectID, false); err != nil {
			return fmt.Errorf("tombstone cached events for deleted object: %w", err)
		}
		if _, err := tx.ExecContext(ctx, s.query(`DELETE FROM calendar_sync_objects WHERE calendar_id=? AND object_id=?`), state.CalendarID, objectID); err != nil {
			return fmt.Errorf("delete calendar sync object: %w", err)
		}
		if err := clearEventSyncQuarantine(ctx, s, tx, state.CalendarID, objectID); err != nil {
			return err
		}
	}
	if final {
		var activeQuarantine bool
		if err := tx.QueryRowContext(ctx, s.query(`SELECT EXISTS(
			SELECT 1 FROM calendar_sync_quarantine WHERE calendar_id=? AND active=?)`), state.CalendarID, true).Scan(&activeQuarantine); err != nil {
			return fmt.Errorf("check active event sync quarantine: %w", err)
		}
		finalDegraded := batch.Degraded || activeQuarantine
		if finalDegraded && degradedCode == "" {
			degradedCode = string(calendar.EventSyncProtocol)
		}
		nextSyncAt := state.NextSyncAt
		if batch.NextSyncAt != nil {
			nextSyncAt = *batch.NextSyncAt
		}
		if batch.FullSync {
			// A malformed object can be absent from the valid replacement pages;
			// do not delete its last known membership or inventory until repair
			// resolves it. The active quarantine table is the authoritative
			// exclusion set, including warnings committed on earlier pages.
			if _, err := tx.ExecContext(ctx, s.query(`DELETE FROM cached_events
				WHERE calendar_id=? AND sync_generation<>? AND NOT EXISTS (
					SELECT 1 FROM calendar_sync_quarantine q WHERE q.calendar_id=cached_events.calendar_id
						AND q.object_id=cached_events.source_object_id AND q.active=?
				)`), state.CalendarID, state.Generation, true); err != nil {
				return fmt.Errorf("sweep cached event generation: %w", err)
			}
			if _, err := tx.ExecContext(ctx, s.query(`DELETE FROM calendar_sync_objects
				WHERE calendar_id=? AND sync_generation<>? AND NOT EXISTS (
					SELECT 1 FROM calendar_sync_quarantine q WHERE q.calendar_id=calendar_sync_objects.calendar_id
						AND q.object_id=calendar_sync_objects.object_id AND q.active=?
				)`), state.CalendarID, state.Generation, true); err != nil {
				return fmt.Errorf("sweep calendar sync object generation: %w", err)
			}
		}
		if finalDegraded {
			res, err := tx.ExecContext(ctx, s.query(s.eventSyncTimeComparisons(`UPDATE calendar_sync_state
				SET cursor=?, status=?, next_sync_at=?, last_success_at=?, last_error_code=?, lease_owner=NULL, lease_until=NULL, updated_at=?
				WHERE calendar_id=? AND generation=? AND status=? AND lease_owner=? AND lease_until>?`)), state.Cursor, "degraded", nextSyncAt, syncedAt, degradedCode, syncedAt, state.CalendarID, state.Generation, "syncing", state.LeaseOwner, now)
			if err != nil {
				return fmt.Errorf("degrade calendar sync: %w", err)
			}
			changed, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if changed != 1 {
				return ErrCalendarSyncLeaseLost
			}
		} else {
			res, err := tx.ExecContext(ctx, s.query(s.eventSyncTimeComparisons(`UPDATE calendar_sync_state
			SET cursor=?, status=?, next_sync_at=?, last_success_at=?, last_error_code=NULL, lease_owner=NULL, lease_until=NULL, updated_at=?
			WHERE calendar_id=? AND generation=? AND status=? AND lease_owner=? AND lease_until>?`)), batch.NextCursor, "ready", nextSyncAt, syncedAt, syncedAt, state.CalendarID, state.Generation, "syncing", state.LeaseOwner, now)
			if err != nil {
				return fmt.Errorf("finish calendar sync: %w", err)
			}
			changed, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if changed != 1 {
				return ErrCalendarSyncLeaseLost
			}
		}
	}
	return nil
}

// FailCalendarSync releases the claim without changing the authoritative
// cursor, allowing the next worker to safely replay from that cursor.
func (s *Store) FailCalendarSync(ctx context.Context, state CalendarSyncState, code string, now, next time.Time) error {
	if state.CalendarID == "" || state.LeaseOwner == "" {
		return ErrCalendarSyncLeaseLost
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin failed calendar sync: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockCalendarSyncLease(ctx, s, tx, state, now); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, s.query(s.eventSyncTimeComparisons(`UPDATE calendar_sync_state
		SET status=?, next_sync_at=?, last_error_code=?, lease_owner=NULL, lease_until=NULL, updated_at=?
		WHERE calendar_id=? AND generation=? AND status=? AND lease_owner=? AND lease_until>?`)), "failed", next, nullString(code), now, state.CalendarID, state.Generation, "syncing", state.LeaseOwner, now)
	if err != nil {
		return fmt.Errorf("fail calendar sync: %w", err)
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrCalendarSyncLeaseLost
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit failed calendar sync: %w", err)
	}
	return nil
}

// AppleAuthRecheckInterval bounds automatic recovery attempts after an account
// is unlocked. The existing encrypted credentials and opaque cursor are reused.
const AppleAuthRecheckInterval = 15 * time.Minute

// ParkCalendarSync retains the failure for manual recovery. Apple auth failures
// also become eligible for a read-only sync attempt after a durable delay.
func (s *Store) ParkCalendarSync(ctx context.Context, state CalendarSyncState, code string, now time.Time) error {
	if state.CalendarID == "" || state.LeaseOwner == "" {
		return ErrCalendarSyncLeaseLost
	}
	if !safeCalendarSyncCode(code) {
		return ErrInvalidSyncCode
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin park calendar sync: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockCalendarSyncLease(ctx, s, tx, state, now); err != nil {
		return err
	}
	// Fence listing cursors for a denied source without affecting siblings.
	// A permission denial requires replacement. Apple auth rechecks retain
	// their existing cursor and cadence.
	var invalidate bool
	if code == "auth" || code == "permission" {
		if err := tx.QueryRowContext(ctx, s.query(`SELECT conn.provider IN ('apple','microsoft')
			FROM calendars c JOIN connections conn ON conn.id=c.connection_id WHERE c.id=?`), state.CalendarID).Scan(&invalidate); err != nil {
			return err
		}
	}
	replace := invalidate && code == "permission"
	res, err := tx.ExecContext(ctx, s.query(s.eventSyncTimeComparisons(`UPDATE calendar_sync_state
		SET status=?, last_error_code=?,
			cursor=CASE WHEN ? THEN '' ELSE cursor END,
			last_success_at=CASE WHEN ? THEN NULL ELSE last_success_at END,
			next_sync_at=CASE WHEN ?='auth' AND EXISTS (
				SELECT 1 FROM calendars c JOIN connections conn ON conn.id=c.connection_id
				WHERE c.id=calendar_sync_state.calendar_id AND conn.provider='apple'
			) THEN ? ELSE next_sync_at END,
			lease_owner=NULL, lease_until=NULL, updated_at=?
		WHERE calendar_id=? AND generation=? AND status=? AND lease_owner=? AND lease_until>?`)), "parked", code, replace, invalidate, code, now.Add(AppleAuthRecheckInterval), now, state.CalendarID, state.Generation, "syncing", state.LeaseOwner, now)
	if err != nil {
		return fmt.Errorf("park calendar sync: %w", err)
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrCalendarSyncLeaseLost
	}
	if invalidate {
		if _, err := tx.ExecContext(ctx, s.query(`UPDATE calendars SET detail_receipt=? WHERE id=?`), uuid.NewString(), state.CalendarID); err != nil {
			return err
		}
	}
	if replace {
		if err := s.purgeAuthorizedProjection(ctx, tx, projectionCalendarScope, state.CalendarID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit park calendar sync: %w", err)
	}
	return nil
}

// ScheduleCalendarSync makes one parked, failed, or ready calendar due now.
// A live lease always wins; resetCursor may only invalidate an unleased state.
func (s *Store) ScheduleCalendarSync(ctx context.Context, calendarID string, now time.Time, resetCursor bool) error {
	if calendarID == "" {
		return ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin schedule calendar sync: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	state, err := selectCalendarSyncStateForUpdate(ctx, s, tx, calendarID)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, s.query(s.eventSyncTimeComparisons(`UPDATE calendar_sync_state
		SET status=?, next_sync_at=?, cursor=CASE WHEN ? OR last_error_code='permission' THEN '' ELSE cursor END,
			generation=CASE WHEN ? OR last_error_code='permission' THEN generation+1 ELSE generation END,
			last_success_at=CASE WHEN last_error_code IN ('auth','permission') THEN NULL ELSE last_success_at END,
			last_error_code=NULL, lease_owner=NULL, lease_until=NULL, updated_at=?
		WHERE calendar_id=? AND (lease_until IS NULL OR lease_until<=?)
			AND EXISTS (SELECT 1 FROM calendars c JOIN connections conn ON conn.id=c.connection_id
				WHERE c.id=calendar_sync_state.calendar_id AND c.can_read=? AND c.enabled=? AND conn.status=?)`)), "pending", now, resetCursor, resetCursor, now, calendarID, now, true, true, "connected")
	if err != nil {
		return fmt.Errorf("schedule calendar sync: %w", err)
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 1 {
		if state.LastErrorCode == "permission" {
			if err := s.purgeAuthorizedProjection(ctx, tx, projectionCalendarScope, calendarID); err != nil {
				return err
			}
			var provider, priorReceipt string
			if err := tx.QueryRowContext(ctx, s.query(`SELECT conn.provider,cal.detail_receipt FROM calendars cal
				JOIN connections conn ON conn.id=cal.connection_id WHERE cal.id=?`), calendarID).Scan(&provider, &priorReceipt); err != nil {
				return err
			}
			receipt := renewedSelectionReceipt(provider, priorReceipt)
			if _, err := tx.ExecContext(ctx, s.query(`UPDATE calendars SET detail_receipt=? WHERE id=?`), receipt, calendarID); err != nil {
				return err
			}
		}
		return tx.Commit()
	}
	var eligible int
	if err := tx.QueryRowContext(ctx, s.query(`SELECT COUNT(*) FROM calendars c JOIN connections conn ON conn.id=c.connection_id
		WHERE c.id=? AND c.can_read=? AND c.enabled=? AND conn.status=?`), calendarID, true, true, "connected").Scan(&eligible); err != nil {
		return fmt.Errorf("check calendar sync eligibility: %w", err)
	}
	if eligible == 0 {
		return ErrCalendarSyncIneligible
	}
	return ErrCalendarSyncActive
}

// ResetCalendarSync invalidates an opaque provider cursor after a provider
// reset response. The cursor clear and generation change are one CAS-protected
// transaction, so any page from the old cursor can no longer finish or sweep.
func (s *Store) ResetCalendarSync(ctx context.Context, state CalendarSyncState, now time.Time) (*CalendarSyncState, error) {
	if state.CalendarID == "" || state.LeaseOwner == "" {
		return nil, ErrCalendarSyncLeaseLost
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin calendar sync reset: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockCalendarSyncLease(ctx, s, tx, state, now); err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, s.query(s.eventSyncTimeComparisons(`UPDATE calendar_sync_state
		SET cursor='', generation=generation+1, updated_at=?
		WHERE calendar_id=? AND generation=? AND status=? AND lease_owner=? AND lease_until>?`)), now, state.CalendarID, state.Generation, "syncing", state.LeaseOwner, now)
	if err != nil {
		return nil, fmt.Errorf("reset calendar sync: %w", err)
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if changed != 1 {
		return nil, ErrCalendarSyncLeaseLost
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit calendar sync reset: %w", err)
	}
	state.Cursor = ""
	state.Generation++
	return &state, nil
}

func (s *Store) ListCachedEvents(ctx context.Context, calendarIDs []string, start, end time.Time) ([]calendar.EventV2, []CachedSourceStatus, error) {
	return s.listCachedEvents(ctx, calendarIDs, start, end, false)
}

// ListVisibleCachedEvents returns the projection after revalidating source
// grants. Mutation reconciliation uses ListCachedEvents and its writer tickets.
func (s *Store) ListVisibleCachedEvents(ctx context.Context, calendarIDs []string, start, end time.Time) ([]calendar.EventV2, []CachedSourceStatus, error) {
	if s.SharedReads() {
		return s.listPublications(ctx, calendarIDs, start, end, "", time.Now().UTC())
	}
	events, statuses, err := s.listCachedEvents(ctx, calendarIDs, start, end, true)
	if err == nil && s.publicationMode == "shadow" {
		s.comparePublication(ctx, calendarIDs, start, end, events, statuses)
	}
	return events, statuses, err
}

func (s *Store) listCachedEvents(ctx context.Context, calendarIDs []string, start, end time.Time, checkGrants bool) ([]calendar.EventV2, []CachedSourceStatus, error) {
	if !end.After(start) {
		return nil, nil, errors.New("cached event range end must be after start")
	}
	if len(calendarIDs) == 0 {
		return []calendar.EventV2{}, []CachedSourceStatus{}, nil
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(calendarIDs)), ",")
	args := make([]any, 0, len(calendarIDs)+2)
	for _, id := range calendarIDs {
		args = append(args, id)
	}
	allDayEnd := end.UTC()
	if allDayEnd.Hour() != 0 || allDayEnd.Minute() != 0 || allDayEnd.Second() != 0 || allDayEnd.Nanosecond() != 0 {
		allDayEnd = allDayEnd.AddDate(0, 0, 1)
	}
	eventArgs := append(append([]any{}, args...), true, true, "connected", false, end, start, allDayEnd.Format(calendar.DateLayout), start.UTC().Format(calendar.DateLayout))
	columns := "e.payload_json"
	if checkGrants {
		columns += ", e.calendar_id"
	}
	q := fmt.Sprintf(`SELECT %s FROM cached_events e
		JOIN calendars c ON c.id=e.calendar_id
		JOIN connections conn ON conn.id=c.connection_id
		WHERE e.calendar_id IN (%s) AND c.can_read=? AND c.enabled=? AND conn.status=? AND e.deleted=? AND (
			(start_at IS NOT NULL AND start_at<? AND end_at>?) OR
			(start_date IS NOT NULL AND start_date<? AND end_date>?)
		) ORDER BY e.start_at IS NULL, e.start_at, e.start_date, e.event_id`, columns, placeholders)
	if s.dialect == DialectSQLite {
		// The default SQLite driver stores time.Time as time.String(). Current
		// writers use UTC; older writers retained the source offset. Keep the
		// indexed range bounded, then check legacy candidates by exact instant.
		// Go's RFC3339 parser admits offsets up to 25 hours.
		lower, upper := start.UTC().Add(-26*time.Hour), end.UTC().Add(26*time.Hour)
		lowerBound, upperBound := lower.Format("2006-01-02"), upper.Format("2006-01-02")+"~"
		if lower.Year() < 0 {
			lowerBound = "0000"
		}
		if upper.Year() > 9999 {
			upperBound = "9999~"
		}
		q = sqliteCachedEventsRangeQuery(placeholders, checkGrants)
		if s.sqliteTimeUnit != 0 {
			q = sqliteIntegerCachedEventsRangeQuery(placeholders, checkGrants)
		}
		eventArgs = append(append([]any{}, args...), true, "connected", upperBound, lowerBound, end.UTC().String(), start.UTC().String())
		if s.sqliteTimeUnit != 0 {
			upperTick, err := sqliteTimeTick(end, s.sqliteTimeUnit, true)
			if err != nil {
				return nil, nil, err
			}
			lowerTick, err := sqliteTimeTick(start, s.sqliteTimeUnit, false)
			if err != nil {
				return nil, nil, err
			}
			eventArgs = append(eventArgs, args...)
			eventArgs = append(eventArgs, true, "connected", upperTick, lowerTick)
		}
		eventArgs = append(eventArgs, args...)
		eventArgs = append(eventArgs, true, "connected", allDayEnd.Format(calendar.DateLayout), start.UTC().Format(calendar.DateLayout))
	}
	var initial map[string]cachedSourceGrant
	query := s.db.QueryContext
	var tx *sql.Tx
	if checkGrants {
		options := &sql.TxOptions{ReadOnly: true}
		if s.dialect == DialectPostgres {
			options.Isolation = sql.LevelRepeatableRead
		}
		var err error
		tx, err = s.db.BeginTx(ctx, options)
		if err != nil {
			return nil, nil, fmt.Errorf("begin cached event snapshot: %w", err)
		}
		defer tx.Rollback()
		initial, err = s.captureCachedSourceGrants(ctx, tx, placeholders, args)
		if err != nil {
			return nil, nil, err
		}
		query = tx.QueryContext
	}
	rows, err := query(ctx, s.query(q), eventArgs...)
	if err != nil {
		return nil, nil, fmt.Errorf("list cached events: %w", err)
	}
	defer rows.Close()
	events := make([]calendar.EventV2, 0)
	decode := func(payload []byte, sourceID string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var event calendar.EventV2
		if err := json.Unmarshal(payload, &event); err != nil {
			return fmt.Errorf("decode cached event: %w", err)
		}
		// Recurrence-expanded clients must not receive series masters.
		if event.InstanceKind != "seriesMaster" {
			if checkGrants {
				event.CalendarID = sourceID
			}
			events = append(events, event)
		}
		return nil
	}
	const maxRawBytes = 8 << 20
	const maxRawRows = 8192
	type rawEvent struct {
		payload  []byte
		sourceID string
	}
	var buffered []rawEvent
	rawBytes := 0
	streaming := s.dialect != DialectSQLite
	flush := func() error {
		for i := range buffered {
			row := buffered[i]
			buffered[i] = rawEvent{}
			if err := decode(row.payload, row.sourceID); err != nil {
				return err
			}
		}
		buffered = nil
		rawBytes = 0
		return nil
	}
	var payload []byte
	var legacyTimes sql.NullString
	scanArgs := []any{&payload}
	if s.dialect == DialectSQLite {
		scanArgs = append(scanArgs, &legacyTimes)
	}
	var sourceID string
	if checkGrants {
		scanArgs = append(scanArgs, &sourceID)
	}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if err := rows.Scan(scanArgs...); err != nil {
			return nil, nil, fmt.Errorf("scan cached event: %w", err)
		}
		if legacyTimes.Valid {
			legacyStart, legacyEnd, _ := strings.Cut(legacyTimes.String, "|")
			legacyStartAt, err := parseLegacySQLiteInstant(legacyStart, s.sqliteTimeLocation)
			if err != nil {
				return nil, nil, fmt.Errorf("parse cached event start: %w", err)
			}
			legacyEndAt, err := parseLegacySQLiteInstant(legacyEnd, s.sqliteTimeLocation)
			if err != nil {
				return nil, nil, fmt.Errorf("parse cached event end: %w", err)
			}
			if !legacyStartAt.Before(end) || !legacyEndAt.After(start) {
				continue
			}
		}
		if !streaming && (len(buffered) == maxRawRows || len(payload) > maxRawBytes-rawBytes) {
			if err := flush(); err != nil {
				return nil, nil, err
			}
			streaming = true
		}
		if streaming {
			if err := decode(payload, sourceID); err != nil {
				return nil, nil, err
			}
		} else {
			buffered = append(buffered, rawEvent{payload, sourceID})
			rawBytes += len(payload)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	if tx != nil {
		// Release SQLite before decoding when the result fits in the buffer.
		if err := tx.Commit(); err != nil {
			return nil, nil, fmt.Errorf("close cached event snapshot: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := flush(); err != nil {
		return nil, nil, err
	}
	if checkGrants {
		return s.filterCachedSourceGrants(ctx, placeholders, args, initial, events)
	}
	statusRows, err := s.db.QueryContext(ctx, s.query(fmt.Sprintf(`SELECT c.id, conn.provider, ss.status, %s, ss.last_error_code, %s, %s, %s
		FROM calendars c JOIN connections conn ON conn.id=c.connection_id JOIN calendar_sync_state ss ON ss.calendar_id=c.id
		WHERE c.id IN (%s) AND c.can_read=? AND c.enabled=? AND conn.status=? ORDER BY c.id`, s.cachedStatusTime("ss.last_success_at"), s.cachedStatusTime("ss.next_sync_at"), s.cachedStatusTime("ss.window_start"), s.cachedStatusTime("ss.window_end"), placeholders)), append(args, true, true, "connected")...)
	if err != nil {
		return nil, nil, fmt.Errorf("list cached source status: %w", err)
	}
	defer statusRows.Close()
	sources := make([]CachedSourceStatus, 0, len(calendarIDs))
	for statusRows.Next() {
		var status CachedSourceStatus
		statusTime := cachedStatusTime{unit: s.sqliteTimeUnit, location: s.sqliteTimeLocation}
		lastSuccess := statusTime
		var errorCode sql.NullString
		nextSync, windowStart, windowEnd := statusTime, statusTime, statusTime
		if err := statusRows.Scan(&status.CalendarID, &status.Provider, &status.Status, &lastSuccess, &errorCode, &nextSync, &windowStart, &windowEnd); err != nil {
			return nil, nil, fmt.Errorf("scan cached source status: %w", err)
		}
		if lastSuccess.Valid {
			status.LastSuccessAt = &lastSuccess.Time
		}
		status.NextSyncAt = &nextSync.Time
		status.WindowStart, status.WindowEnd = windowStart.Time, windowEnd.Time
		status.ErrorCode = errorCode.String
		status.Stale = status.LastSuccessAt == nil || nextSync.Time.Before(time.Now().UTC())
		sources = append(sources, status)
	}
	if err := statusRows.Err(); err != nil {
		return nil, nil, err
	}
	return events, sources, nil
}

// sqliteCachedEventsRangeQuery keeps both range branches eligible for their indexes.
func sqliteCachedEventsRangeQuery(placeholders string, checkGrants bool) string {
	canonical := `(substr(e.start_at, -10)=' +0000 UTC' AND substr(e.end_at, -10)=' +0000 UTC')`
	output, selection := "", ""
	if checkGrants {
		output, selection = ", selected.calendar_id", ", e.calendar_id"
	}
	// Sort the row keys before fetching the payload once by rowid. The
	// unbounded LIMIT/OFFSET keeps SQLite from flattening the ordered scan.
	return fmt.Sprintf(`SELECT
			(SELECT payload_json FROM cached_events WHERE rowid=selected.event_row_id),
			selected.legacy_times%s
		FROM (
			SELECT e.rowid AS event_row_id,
			CASE WHEN NOT %s THEN e.start_at || '|' || e.end_at END AS legacy_times,
			0 AS all_day, e.start_at, e.start_date, e.event_id%s
			FROM cached_events e JOIN calendars c ON c.id=e.calendar_id
			JOIN connections conn ON conn.id=c.connection_id
			WHERE e.calendar_id IN (%s) AND c.can_read=? AND c.enabled=TRUE AND conn.status=? AND e.deleted=0
			AND e.start_at<? AND e.end_at>=?
			AND ((e.start_at<? AND e.end_at>?) OR NOT %s)
			UNION ALL
			SELECT e.rowid, NULL, 1, e.start_at, e.start_date, e.event_id%s
			FROM cached_events e JOIN calendars c ON c.id=e.calendar_id
			JOIN connections conn ON conn.id=c.connection_id
			WHERE e.calendar_id IN (%s) AND c.can_read=? AND c.enabled=TRUE AND conn.status=? AND e.deleted=0
			AND e.start_at IS NULL AND e.start_date<? AND e.end_date>?
			ORDER BY all_day, start_at, start_date, event_id LIMIT -1 OFFSET 0
		) selected`, output, canonical, selection, placeholders, canonical, selection, placeholders)
}

// sqliteIntegerCachedEventsRangeQuery adds a disjoint integer branch while
// retaining the legacy text and all-day index scans.
func sqliteIntegerCachedEventsRangeQuery(placeholders string, checkGrants bool) string {
	q := sqliteCachedEventsRangeQuery(placeholders, checkGrants)
	// SQLite sorts INTEGER before TEXT. Bound both sides in the index so
	// this branch skips even future integer rows before applying the type check.
	q = strings.Replace(q, "AND e.start_at<? AND e.end_at>=?", "AND e.start_at>='' AND e.start_at<? AND e.end_at>=? AND typeof(e.start_at)='text'", 1)
	selection := ""
	if checkGrants {
		selection = ", e.calendar_id"
	}
	arm := fmt.Sprintf(`UNION ALL
 SELECT e.rowid, NULL, 0, e.start_at, e.start_date, e.event_id%s
 FROM cached_events e JOIN calendars c ON c.id=e.calendar_id
 JOIN connections conn ON conn.id=c.connection_id
 WHERE e.calendar_id IN (%s) AND c.can_read=? AND c.enabled=TRUE AND conn.status=? AND e.deleted=0
 AND typeof(e.start_at)='integer' AND typeof(e.end_at)='integer' AND e.start_at<? AND e.end_at>?
			`, selection, placeholders)
	return strings.Replace(q, "UNION ALL", arm+"UNION ALL", 1)
}

// sqliteTimeTick calculates a mathematical floor or ceiling without overflowing.
func sqliteTimeTick(t time.Time, unit int64, ceil bool) (int64, error) {
	n := new(big.Int).Mul(big.NewInt(t.Unix()), big.NewInt(unit))
	nanosPerTick := int64(time.Second) / unit
	n.Add(n, big.NewInt(int64(t.Nanosecond())/nanosPerTick))
	if ceil && int64(t.Nanosecond())%nanosPerTick != 0 {
		n.Add(n, big.NewInt(1))
	}
	if !n.IsInt64() {
		return 0, errors.New("cached event range overflows configured SQLite timestamp unit")
	}
	return n.Int64(), nil
}

// parseLegacySQLiteInstant reads the default modernc time.Time binding. Its
// zone name can itself be numeric, which Go's MST layout cannot parse.
func parseLegacySQLiteInstant(value string, location *time.Location) (time.Time, error) {
	// The driver's optional sqlite and datetime formats, and RFC3339-style
	// values, have no separate zone-name field. Offset-free values use the
	// connection's configured timezone, which defaults to UTC.
	if location == nil {
		location = time.UTC
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05.999999999"} {
		if instant, err := time.ParseInLocation(layout, value, location); err == nil {
			return instant, nil
		}
	}
	parts := strings.Fields(value)
	if len(parts) != 4 || len(parts[2]) != 5 || (parts[2][0] != '+' && parts[2][0] != '-') {
		return time.Time{}, fmt.Errorf("invalid SQLite time %q", value)
	}
	wall, err := time.Parse("2006-01-02 15:04:05.999999999", parts[0]+" "+parts[1])
	if err != nil {
		return time.Time{}, err
	}
	var hours, minutes int
	if _, err := fmt.Sscanf(parts[2][1:], "%2d%2d", &hours, &minutes); err != nil || hours > 25 || minutes > 59 {
		return time.Time{}, fmt.Errorf("invalid SQLite time offset %q", parts[2])
	}
	offset := time.Duration(hours*60+minutes) * time.Minute
	if parts[2][0] == '-' {
		offset = -offset
	}
	return wall.Add(-offset), nil
}

func (s *Store) UpsertCachedEvent(ctx context.Context, event calendar.EventV2, syncedAt time.Time) error {
	if event.CalendarID == "" {
		return errors.New("cached event calendar ID is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin upsert cached event: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	state, err := selectCalendarSyncStateForUpdate(ctx, s, tx, event.CalendarID)
	if err != nil {
		return err
	}
	if err := upsertCachedEvent(ctx, s, tx, event, event.ID, state.Generation, syncedAt); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit upsert cached event: %w", err)
	}
	return nil
}

func (s *Store) DeleteCachedEvent(ctx context.Context, ref calendar.EventRef, syncedAt time.Time) error {
	if ref.CalendarID == "" || ref.EventID == "" {
		return errors.New("cached event reference requires calendar and event IDs")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete cached event: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	state, err := selectCalendarSyncStateForUpdate(ctx, s, tx, ref.CalendarID)
	if err != nil {
		return err
	}
	if err := tombstoneCachedEvent(ctx, s, tx, ref, state.Generation, syncedAt); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete cached event: %w", err)
	}
	return nil
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func upsertCachedEvent(ctx context.Context, s *Store, db execer, event calendar.EventV2, sourceObjectID string, generation int64, syncedAt time.Time) error {
	if event.ID == "" {
		return errors.New("cached event ID is required")
	}
	if err := calendar.ValidateEventTimeRangeV2(event.Start, event.End); err != nil {
		return fmt.Errorf("invalid cached event %q: %w", event.ID, err)
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("encode cached event: %w", err)
	}
	var startAt, endAt any
	var startDate, endDate any
	if event.Start.IsAllDay() {
		startDate, endDate = event.Start.Date, event.End.Date
	} else {
		startInstant, parseErr := event.Start.Instant()
		if parseErr != nil {
			return fmt.Errorf("parse cached event start: %w", parseErr)
		}
		endInstant, parseErr := event.End.Instant()
		if parseErr != nil {
			return fmt.Errorf("parse cached event end: %w", parseErr)
		}
		startAt, endAt = startInstant.UTC(), endInstant.UTC()
		if s.sqliteTimeUnit != 0 {
			// Bind checked integer scalars directly: modernc's UnixNano
			// conversion would silently wrap times outside the int64 range.
			startAt, parseErr = sqliteTimeTick(startInstant, s.sqliteTimeUnit, false)
			if parseErr != nil {
				return fmt.Errorf("encode cached event start: %w", parseErr)
			}
			endAt, parseErr = sqliteTimeTick(endInstant, s.sqliteTimeUnit, false)
			if parseErr != nil {
				return fmt.Errorf("encode cached event end: %w", parseErr)
			}
		}
	}
	q := `INSERT INTO cached_events(calendar_id, event_id, source_object_id, etag, payload_json, start_at, end_at,
		start_date, end_date, deleted, sync_generation, provider_updated_at, synced_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(calendar_id, event_id) DO UPDATE SET source_object_id=excluded.source_object_id, etag=excluded.etag,
		payload_json=excluded.payload_json, start_at=excluded.start_at, end_at=excluded.end_at, start_date=excluded.start_date,
		end_date=excluded.end_date, deleted=excluded.deleted, sync_generation=excluded.sync_generation,
		provider_updated_at=excluded.provider_updated_at, synced_at=excluded.synced_at`
	if _, err := db.ExecContext(ctx, s.query(q), event.CalendarID, event.ID, sourceObjectID, event.ETag, payload, startAt, endAt,
		startDate, endDate, false, generation, event.Updated, syncedAt); err != nil {
		return fmt.Errorf("upsert cached event: %w", err)
	}
	return nil
}

func tombstoneCachedEvent(ctx context.Context, s *Store, db execer, ref calendar.EventRef, generation int64, syncedAt time.Time) error {
	q := `INSERT INTO cached_events(calendar_id, event_id, source_object_id, etag, payload_json, deleted, sync_generation, synced_at)
		VALUES (?, ?, '', '', ?, ?, ?, ?)
		ON CONFLICT(calendar_id, event_id) DO UPDATE SET deleted=excluded.deleted, sync_generation=excluded.sync_generation, synced_at=excluded.synced_at`
	if _, err := db.ExecContext(ctx, s.query(q), ref.CalendarID, ref.EventID, `{}`, true, generation, syncedAt); err != nil {
		return fmt.Errorf("tombstone cached event: %w", err)
	}
	return nil
}

func tombstoneMissingObjectMembers(ctx context.Context, s *Store, tx *sql.Tx, calendarID, sourceObjectID string, members map[string]struct{}, generation int64, syncedAt time.Time) error {
	rows, err := tx.QueryContext(ctx, s.query(`SELECT event_id FROM cached_events
		WHERE calendar_id=? AND source_object_id=? AND deleted=?`), calendarID, sourceObjectID, false)
	if err != nil {
		return fmt.Errorf("list cached object members: %w", err)
	}
	var missing []string
	for rows.Next() {
		var eventID string
		if err := rows.Scan(&eventID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan cached object member: %w", err)
		}
		if _, present := members[eventID]; !present {
			missing = append(missing, eventID)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate cached object members: %w", err)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, eventID := range missing {
		if err := tombstoneCachedEvent(ctx, s, tx, calendar.EventRef{CalendarID: calendarID, EventID: eventID}, generation, syncedAt); err != nil {
			return err
		}
	}
	return nil
}

func upsertEventSyncWarning(ctx context.Context, s *Store, tx *sql.Tx, calendarID string, warning EventSyncWarning, now time.Time) error {
	if warning.ObjectID == "" || warning.ErrorCode != string(calendar.EventSyncProtocol) {
		return ErrInvalidSyncCode
	}
	// Active rows have no expiry. A changed ETag (or a previously resolved row
	// becoming active again) resets repair backoff; identical observations keep
	// the existing schedule and attempt count.
	if _, err := tx.ExecContext(ctx, s.query(`INSERT INTO calendar_sync_quarantine
		(calendar_id, object_id, etag, error_code, first_seen_at, last_seen_at, next_repair_at, repair_attempts, active, provider_mutation_authorized_etag)
		VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, '')
		ON CONFLICT(calendar_id, object_id) DO UPDATE SET
			etag=excluded.etag, error_code=excluded.error_code, last_seen_at=excluded.last_seen_at,
			first_seen_at=CASE WHEN NOT calendar_sync_quarantine.active THEN excluded.first_seen_at ELSE calendar_sync_quarantine.first_seen_at END,
			next_repair_at=CASE WHEN NOT calendar_sync_quarantine.active OR calendar_sync_quarantine.etag<>excluded.etag THEN excluded.next_repair_at ELSE calendar_sync_quarantine.next_repair_at END,
			repair_attempts=CASE WHEN NOT calendar_sync_quarantine.active OR calendar_sync_quarantine.etag<>excluded.etag THEN 0 ELSE calendar_sync_quarantine.repair_attempts END,
			active=excluded.active,
			provider_mutation_authorized_etag=CASE WHEN NOT calendar_sync_quarantine.active OR calendar_sync_quarantine.etag<>excluded.etag THEN '' ELSE calendar_sync_quarantine.provider_mutation_authorized_etag END`), calendarID, warning.ObjectID, warning.ETag, warning.ErrorCode, now, now, now, true); err != nil {
		return fmt.Errorf("upsert event sync quarantine: %w", err)
	}
	if warning.Diagnostic != nil && s.artifactCipher != nil {
		if err := upsertRawEventArtifact(ctx, s, tx, calendarID, warning.ObjectID, warning.ETag, *warning.Diagnostic, now); err != nil {
			return err
		}
	}
	return nil
}

func upsertRawEventArtifact(ctx context.Context, s *Store, tx *sql.Tx, calendarID, objectID, etag string, diagnostic calendar.EventSyncDiagnostic, now time.Time) error {
	payload := diagnostic.RawPayload
	truncated := diagnostic.Truncated
	if len(payload) > calendar.MaxEventSyncDiagnosticBytes {
		payload = payload[:calendar.MaxEventSyncDiagnosticBytes]
		truncated = true
	}
	hash := sha256.Sum256(diagnostic.RawPayload)
	encrypted, err := s.artifactCipher.Encrypt(payload, []byte("calendar-sync-artifact\x00"+calendarID+"\x00"+objectID+"\x00"+etag))
	if err != nil {
		return fmt.Errorf("encrypt raw event artifact: %w", err)
	}
	expires := now.Add(7 * 24 * time.Hour)
	_, err = tx.ExecContext(ctx, s.query(`INSERT INTO calendar_sync_raw_artifacts
		(calendar_id, object_id, etag, payload_ciphertext, payload_sha256, content_type, provider_status, provider_reason, truncated, captured_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(calendar_id, object_id) DO UPDATE SET etag=excluded.etag, payload_ciphertext=excluded.payload_ciphertext,
		payload_sha256=excluded.payload_sha256, content_type=excluded.content_type, provider_status=excluded.provider_status,
		provider_reason=excluded.provider_reason, truncated=excluded.truncated, captured_at=excluded.captured_at, expires_at=excluded.expires_at`),
		calendarID, objectID, etag, encrypted, hex.EncodeToString(hash[:]), diagnostic.ContentType, diagnostic.ProviderStatus, diagnostic.ProviderReason, truncated, now, expires)
	if err != nil {
		return fmt.Errorf("upsert raw event artifact: %w", err)
	}
	return nil
}

// GetRawEventSyncArtifact is an operator-only diagnostic read. The database
// stores ciphertext; decryption happens only after the caller supplies the
// exact calendar/object identity used as AES-GCM associated data.
func (s *Store) GetRawEventSyncArtifact(ctx context.Context, calendarID, objectID, expectedETag string) (*RawEventSyncArtifact, error) {
	if s.artifactCipher == nil || calendarID == "" || objectID == "" {
		return nil, ErrNotFound
	}
	if expectedETag == "" {
		return nil, ErrNotFound
	}
	var artifact RawEventSyncArtifact
	var encrypted []byte
	var truncated bool
	err := s.db.QueryRowContext(ctx, s.query(`SELECT a.calendar_id, a.object_id, a.etag, a.payload_ciphertext, a.payload_sha256, a.content_type, a.provider_status, a.provider_reason, a.truncated, a.captured_at, a.expires_at
		FROM calendar_sync_raw_artifacts a JOIN calendar_sync_quarantine q ON q.calendar_id=a.calendar_id AND q.object_id=a.object_id AND q.etag=a.etag
		WHERE a.calendar_id=? AND a.object_id=? AND q.active=? AND a.etag=? AND a.expires_at>? ORDER BY a.captured_at DESC LIMIT 1`), calendarID, objectID, true, expectedETag, time.Now().UTC()).Scan(
		&artifact.CalendarID, &artifact.ObjectID, &artifact.ETag, &encrypted, &artifact.PayloadSHA256, &artifact.ContentType, &artifact.ProviderStatus, &artifact.ProviderReason, &truncated, &artifact.CapturedAt, &artifact.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read raw event artifact: %w", err)
	}
	decoded, err := s.artifactCipher.Decrypt(encrypted, []byte("calendar-sync-artifact\x00"+calendarID+"\x00"+objectID+"\x00"+artifact.ETag))
	if err != nil {
		return nil, fmt.Errorf("decrypt raw event artifact: %w", err)
	}
	artifact.RawPayload, artifact.Truncated = decoded, truncated
	return &artifact, nil
}

func (s *Store) DeleteExpiredRawEventArtifacts(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, s.query(`DELETE FROM calendar_sync_raw_artifacts WHERE expires_at<=?`), now)
	if err != nil {
		return fmt.Errorf("delete expired raw event artifacts: %w", err)
	}
	return nil
}

func clearEventSyncQuarantine(ctx context.Context, s *Store, tx *sql.Tx, calendarID, objectID string) error {
	if objectID == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, s.query(`UPDATE calendar_sync_quarantine SET active=?
		WHERE calendar_id=? AND object_id=? AND active=?`), false, calendarID, objectID, true); err != nil {
		return fmt.Errorf("resolve event sync quarantine: %w", err)
	}
	return nil
}

// lockCalendarConnection establishes connection -> sync-state order across
// authority transitions and projection writers.
func lockCalendarConnection(ctx context.Context, s *Store, tx *sql.Tx, calendarID string) error {
	if s.dialect == DialectSQLite {
		_, err := tx.ExecContext(ctx, s.query(`UPDATE connections SET updated_at=updated_at WHERE id=(SELECT connection_id FROM calendars WHERE id=?)`), calendarID)
		return err
	}
	var id string
	err := tx.QueryRowContext(ctx, s.query(`SELECT conn.id FROM connections conn JOIN calendars c ON c.connection_id=conn.id WHERE c.id=? FOR UPDATE OF conn`), calendarID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func lockCalendarSyncLease(ctx context.Context, s *Store, tx *sql.Tx, state CalendarSyncState, now time.Time) error {
	if err := lockCalendarConnection(ctx, s, tx, state.CalendarID); err != nil {
		return err
	}
	q := `SELECT calendar_id FROM calendar_sync_state
		WHERE calendar_id=? AND generation=? AND status=? AND lease_owner=? AND lease_until>?`
	if s.dialect == DialectPostgres {
		q += " FOR UPDATE"
	}
	var calendarID string
	err := tx.QueryRowContext(ctx, s.query(s.eventSyncTimeComparisons(q)), state.CalendarID, state.Generation, "syncing", state.LeaseOwner, now).Scan(&calendarID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrCalendarSyncLeaseLost
	}
	if err != nil {
		return fmt.Errorf("lock calendar sync lease: %w", err)
	}
	if s.dialect == DialectSQLite {
		// A matched no-op write acquires SQLite's writer lock before pages can
		// touch projection rows, serializing this lease with a reclaim attempt.
		res, err := tx.ExecContext(ctx, s.query(s.eventSyncTimeComparisons(`UPDATE calendar_sync_state SET updated_at=updated_at
			WHERE calendar_id=? AND generation=? AND status=? AND lease_owner=? AND lease_until>?`)), state.CalendarID, state.Generation, "syncing", state.LeaseOwner, now)
		if err != nil {
			return fmt.Errorf("serialize calendar sync lease: %w", err)
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return ErrCalendarSyncLeaseLost
		}
	}
	return nil
}

func selectCalendarSyncStateForUpdate(ctx context.Context, s *Store, tx *sql.Tx, calendarID string) (CalendarSyncState, error) {
	if err := lockCalendarConnection(ctx, s, tx, calendarID); err != nil {
		return CalendarSyncState{}, err
	}
	if s.dialect == DialectSQLite {
		// SQLite has no row-level FOR UPDATE. Taking a no-op writer lock before
		// reading prevents a concurrent lease completion from racing a window
		// reset decision in this transaction.
		if _, err := tx.ExecContext(ctx, s.query(`UPDATE calendar_sync_state SET updated_at=updated_at WHERE calendar_id=?`), calendarID); err != nil {
			return CalendarSyncState{}, fmt.Errorf("serialize calendar sync state: %w", err)
		}
	}
	q := `SELECT calendar_id, strategy, cursor, window_start, window_end, generation, status, next_sync_at,
		last_started_at, last_success_at, last_error_code, lease_owner, lease_until
		FROM calendar_sync_state WHERE calendar_id=?`
	if s.dialect == DialectPostgres {
		q += " FOR UPDATE"
	}
	return s.scanCalendarSyncState(tx.QueryRowContext(ctx, s.query(s.timeProjection(q, "window_start", "window_end", "next_sync_at", "last_started_at", "last_success_at", "lease_until")), calendarID))
}

func safeCalendarSyncCode(code string) bool {
	if len(code) == 0 || len(code) > 64 {
		return false
	}
	for _, value := range code {
		if (value < 'a' || value > 'z') && (value < '0' || value > '9') && value != '_' {
			return false
		}
	}
	return true
}

type scanner interface{ Scan(...any) error }

func (s *Store) scanCalendarSyncState(row scanner) (CalendarSyncState, error) {
	var state CalendarSyncState
	start, end, next, started, success, until := s.scanTime(), s.scanTime(), s.scanTime(), s.scanTime(), s.scanTime(), s.scanTime()
	var errorCode, owner sql.NullString
	if err := row.Scan(&state.CalendarID, &state.Strategy, &state.Cursor, &start, &end,
		&state.Generation, &state.Status, &next, &started, &success, &errorCode, &owner, &until); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return state, ErrNotFound
		}
		return state, err
	}
	state.WindowStart, state.WindowEnd, state.NextSyncAt = start.Time, end.Time, next.Time
	if started.Valid {
		state.LastStartedAt = &started.Time
	}
	if success.Valid {
		state.LastSuccessAt = &success.Time
	}
	if until.Valid {
		state.LeaseUntil = &until.Time
	}
	state.LastErrorCode, state.LeaseOwner = errorCode.String, owner.String
	return state, nil
}
