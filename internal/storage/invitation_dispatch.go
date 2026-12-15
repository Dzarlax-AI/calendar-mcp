package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"calendar-mcp/internal/calendar"
	"github.com/google/uuid"
)

// Invalidate the input digest so the next publication rechecks series even
// when its working set has not caught up. Normal digests are hex only.
const invitationPending = "rsvp:"

func (s *Store) BeginInvitationDispatch(ctx context.Context, id string) (func(context.Context, *calendar.EventV2) error, error) {
	op := uuid.NewString()
	ids := []string{id}
	err := s.BeginExclusiveDispatch(ctx, ExclusiveDispatchRequest{OperationID: op, TargetKey: GlobalSyncDispatchKey, RequestHash: digestPublication(op), Kind: "run", CalendarIDs: ids, Now: time.Now().UTC(), invitation: s.SharedReads()})
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, event *calendar.EventV2) error {
		return s.releaseExclusiveDispatch(ctx, op, ids, time.Now().UTC(), func(ctx context.Context, tx *sql.Tx, op string, now time.Time) error {
			if !s.SharedReads() {
				return nil
			}
			return s.advanceInvitationSnapshot(ctx, tx, id, op, now, true, event)
		})
	}, nil
}

func (s *Store) invitationAccess(ctx context.Context, tx *sql.Tx, id string, b publicationBinding, now time.Time) (bool, error) {
	if !b.primary || b.grant == "" {
		return false, nil
	}
	grants, err := s.gatewayCalendarGrants(ctx, tx, now, id)
	return len(grants) == 1 && grants[0].Revision == b.grant && grants[0].Class != GatewayMetadataOnly, err
}

// Carry only the immediately preceding authorized snapshot across each
// half of this reservation. Never repair a gap left by another writer.
func (s *Store) advanceInvitationSnapshot(ctx context.Context, tx *sql.Tx, id, op string, now time.Time, finish bool, event *calendar.EventV2) error {
	b, err := s.publicationBinding(ctx, tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if ok, err := s.invitationAccess(ctx, tx, id, b, now); err != nil || !ok {
		return err
	}
	marker := invitationPending + op
	query := `UPDATE calendar_publications SET mutation_epoch=?,input_hash=?
 WHERE calendar_id=? AND binding=? AND grant_revision=? AND mutation_epoch=?
 AND NOT EXISTS(SELECT 1 FROM projection_mutation_intents WHERE calendar_id=? AND mutation_id<>?)`
	args := []any{b.epoch, marker, id, b.key, b.grant, b.epoch - 1, id, ":" + op}
	if finish {
		query += " AND input_hash=?"
		args = append(args, marker)
	}
	res, err := tx.ExecContext(ctx, s.query(query), args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 || event == nil {
		return err
	}
	if _, err := publicationRow(id, b.provider, *event); err != nil {
		return nil
	}
	return s.recordPublicationChange(ctx, tx, id, event.ID, event)
}
