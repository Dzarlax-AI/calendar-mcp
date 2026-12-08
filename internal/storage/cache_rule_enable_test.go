package storage

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strconv"
	"testing"
	"time"

	"calendar-mcp/internal/calendar"
	"calendar-mcp/internal/credentials"
)

// cacheEnableFixture is a paused cached rule whose Google source has a
// verified projection, as the source poller leaves it after each poll.
type cacheEnableFixture struct {
	s                      *Store
	prefix, source, target string
	rule                   string
	start, end             time.Time
	revision               int64
	runs                   int
}

func newCacheEnableFixture(t *testing.T, s *Store, prefix string) *cacheEnableFixture {
	t.Helper()
	ctx := t.Context()
	cipher, err := credentials.NewCipher(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	s.SetArtifactCipher(cipher)
	now := time.Now().UTC().Truncate(time.Second)
	f := &cacheEnableFixture{s: s, prefix: prefix, source: prefix + "source", target: prefix + "target", rule: prefix + "rule", start: now.Add(-time.Hour), end: now.AddDate(0, 0, 15)}
	if err = s.CreateConnection(ctx, Connection{ID: prefix + "account", Provider: "google", AccountFingerprint: prefix + "account", Status: "connected", EncryptedCredentials: []byte("synthetic"), CredentialVersion: 1, ScopesJSON: "[]", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{f.source, f.target} {
		if err = s.UpsertCalendar(ctx, Calendar{ID: id, ConnectionID: prefix + "account", ProviderCalendarID: id, Name: id, CanRead: true, CanWrite: true, DiscoveredAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.CreateRule(ctx, Rule{ID: f.rule, SourceCalendarID: f.source, TargetCalendarID: f.target, State: "paused", SyncMode: "cached_instances", IntervalSeconds: 600, LookaheadDays: 14, RecurrenceMode: "preserve", NotificationPolicy: "none", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, s.query(`UPDATE calendars SET timezone='UTC' WHERE id=?`), f.source); err != nil {
		t.Fatal(err)
	}
	if err = s.EnsureCalendarSyncStates(ctx, now, SyncWindow{Start: f.start, End: f.end}); err != nil {
		t.Fatal(err)
	}
	// Publish revision 1 through the normal staging path to create the guard,
	// then mark it verified with an empty removal journal.
	payload := f.payload(t, "Weekly sync")
	base := int64(0)
	in := ProjectionSnapshotInput{CalendarID: f.source, StageID: prefix + "stage-0000000001", Timezone: "UTC", BaseRevision: &base, WindowStart: f.start, WindowEnd: f.end, CompletedAt: now, Cursor: "cursor-1", Payload: payload, Complete: true}
	if err = s.StageProjectionSnapshot(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err = s.PublishProjectionSnapshot(ctx, f.source, in.StageID); err != nil {
		t.Fatal(err)
	}
	seedVerifiedProjectionSnapshot(t, s, f.source, 1)
	if _, err = s.db.ExecContext(ctx, s.query(`INSERT INTO projection_revision_provenance(calendar_id,revision,observations) VALUES(?,?,?)`), f.source, 1, []byte(`[]`)); err != nil {
		t.Fatal(err)
	}
	f.revision = 1
	f.markPolled(t, "cursor-1", now)
	return f
}

func (f *cacheEnableFixture) payload(t *testing.T, title string) []byte {
	t.Helper()
	at := f.start.Add(2 * time.Hour)
	events := []calendar.EventV2{{ID: "event", CalendarID: f.source, Provider: "google", Title: title, Start: calendar.EventTime{DateTime: at.Format(time.RFC3339), TimeZone: "UTC"}, End: calendar.EventTime{DateTime: at.Add(time.Hour).Format(time.RFC3339), TimeZone: "UTC"}}}
	payload, err := encodeProjectionSnapshotPayload(events, f.source)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func (f *cacheEnableFixture) markPolled(t *testing.T, cursor string, at time.Time) {
	t.Helper()
	if _, err := f.s.db.ExecContext(t.Context(), f.s.query(`UPDATE calendar_sync_state SET status='ready',cursor=?,window_start=?,window_end=?,last_success_at=? WHERE calendar_id=?`), cursor, f.start, f.end, at, f.source); err != nil {
		t.Fatal(err)
	}
}

// publish simulates one source poll: a new verified revision with a new
// cursor and completion time, and the given content and removal journal.
func (f *cacheEnableFixture) publish(t *testing.T, payload []byte, observations string) {
	t.Helper()
	ctx := t.Context()
	f.revision++
	now := time.Now().UTC()
	cursor := "cursor-" + strconv.FormatInt(f.revision, 10)
	if _, err := f.s.db.ExecContext(ctx, f.s.query(`INSERT INTO projection_snapshots(calendar_id,revision,stage_id,guard_epoch,base_revision,window_start,window_end,completed_at,timezone,cursor,payload,verified) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`), f.source, f.revision, f.prefix+"stage-"+cursor, 0, f.revision-1, f.start, f.end, now, "UTC", cursor, payload, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.ExecContext(ctx, f.s.query(`INSERT INTO projection_revision_provenance(calendar_id,revision,observations) VALUES(?,?,?)`), f.source, f.revision, []byte(observations)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.ExecContext(ctx, f.s.query(`UPDATE projection_mutation_guards SET revision=? WHERE calendar_id=?`), f.revision, f.source); err != nil {
		t.Fatal(err)
	}
	f.markPolled(t, cursor, now)
}

// dryRun stores a successful preview the way the worker does: it reads the
// current source snapshot and records the revision, digest and rule version.
func (f *cacheEnableFixture) dryRun(t *testing.T, withDigest bool) SyncRunPreview {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	snapshot, err := f.s.ReadProjectionPreviewSnapshot(ctx, f.source, f.start, f.end, now, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.ContentDigest == "" {
		t.Fatal("preview snapshot has no content digest")
	}
	version, err := f.s.RuleConfigVersion(ctx, f.rule)
	if err != nil {
		t.Fatal(err)
	}
	preview := SyncRunPreview{Entries: []SyncRunPreviewEntry{}, SourceRevision: snapshot.Revision, RuleConfigVersion: version, TargetStatus: "not_checked"}
	if withDigest {
		preview.SourceDigest = snapshot.ContentDigest
	}
	f.runs++
	suffix := strconv.Itoa(f.runs)
	if err = f.s.EnqueueJob(ctx, Job{ID: f.prefix + "job" + suffix, RuleID: f.rule, Kind: "dry_run", State: "pending", AvailableAt: now, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	job, err := f.s.ClaimJob(ctx, f.prefix+"worker", now)
	if err != nil || job == nil || job.RuleID != f.rule {
		t.Fatalf("claim: %+v %v", job, err)
	}
	if err = f.s.StartRun(ctx, Run{ID: f.prefix + "run" + suffix, JobID: job.ID, RuleID: f.rule, Trigger: "dry_run", Outcome: "running", StartedAt: now, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	stored := preview
	if err = f.s.FinishRun(ctx, f.prefix+"run"+suffix, *job, "succeeded", now, Run{Preview: &stored}); err != nil {
		t.Fatal(err)
	}
	return preview
}

func (f *cacheEnableFixture) enable(t *testing.T) error {
	t.Helper()
	return f.s.EnableCachedRuleIfReady(t.Context(), f.rule, time.Now().UTC(), 15*time.Minute)
}

func (f *cacheEnableFixture) state(t *testing.T) string {
	t.Helper()
	rule, err := f.s.RuleByID(t.Context(), f.rule)
	if err != nil {
		t.Fatal(err)
	}
	return rule.State
}

func TestEnableCachedRuleAcceptsUnchangedNewerRevisionSQLite(t *testing.T) {
	runEnableAcceptsUnchangedNewerRevision(t, newSQLiteStore(t), "")
}

func runEnableAcceptsUnchangedNewerRevision(t *testing.T, s *Store, prefix string) {
	f := newCacheEnableFixture(t, s, prefix)
	f.dryRun(t, true)
	// Two polls later nothing changed, but each poll published a revision.
	f.publish(t, f.payload(t, "Weekly sync"), `[]`)
	f.publish(t, f.payload(t, "Weekly sync"), `[]`)
	if err := f.enable(t); err != nil {
		t.Fatalf("enable after unchanged polls: %v", err)
	}
	if state := f.state(t); state != "enabled" {
		t.Fatalf("state = %s", state)
	}
}

func TestEnableCachedRuleRefusesChangedSourceSQLite(t *testing.T) {
	runEnableRefusesChangedSource(t, newSQLiteStore(t), "")
}

func runEnableRefusesChangedSource(t *testing.T, s *Store, prefix string) {
	f := newCacheEnableFixture(t, s, prefix)
	f.dryRun(t, true)
	f.publish(t, f.payload(t, "Renamed meeting"), `[]`)
	err := f.enable(t)
	if !errors.Is(err, ErrCachePreviewStale) || !errors.Is(err, ErrCacheExecutionIneligible) {
		t.Fatalf("changed event enabled or wrong error: %v", err)
	}
	// Reverting the content is not enough on its own: the removal journal
	// changed too, and the preview did not see that removal.
	f.publish(t, f.payload(t, "Weekly sync"), `[{"Removal":{"ObjectID":"gone","Reason":"provider_cancellation"},"PreviousIdentity":"identity","Unresolved":false}]`)
	if err = f.enable(t); !errors.Is(err, ErrCachePreviewStale) {
		t.Fatalf("new removal enabled: %v", err)
	}
	if state := f.state(t); state != "paused" {
		t.Fatalf("state = %s", state)
	}
	// A fresh dry run of the current content authorizes it.
	f.dryRun(t, true)
	if err = f.enable(t); err != nil {
		t.Fatalf("enable after new dry run: %v", err)
	}
}

func TestEnableCachedRuleStalePreviewCasesSQLite(t *testing.T) {
	t.Run("legacy preview without digest needs exact revision", func(t *testing.T) {
		f := newCacheEnableFixture(t, newSQLiteStore(t), "")
		f.dryRun(t, false)
		f.publish(t, f.payload(t, "Weekly sync"), `[]`)
		if err := f.enable(t); !errors.Is(err, ErrCachePreviewStale) {
			t.Fatalf("digestless preview enabled a newer revision: %v", err)
		}
	})
	t.Run("rule configuration changed", func(t *testing.T) {
		f := newCacheEnableFixture(t, newSQLiteStore(t), "")
		f.dryRun(t, true)
		if _, err := f.s.db.ExecContext(t.Context(), `UPDATE sync_rules SET config_version=config_version+1 WHERE id=?`, f.rule); err != nil {
			t.Fatal(err)
		}
		if err := f.enable(t); !errors.Is(err, ErrCachePreviewStale) {
			t.Fatalf("old configuration enabled: %v", err)
		}
	})
	t.Run("preview expired", func(t *testing.T) {
		f := newCacheEnableFixture(t, newSQLiteStore(t), "")
		f.dryRun(t, true)
		if _, err := f.s.db.ExecContext(t.Context(), `UPDATE sync_run_previews SET expires_at=?`, time.Now().UTC().Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := f.enable(t); !errors.Is(err, ErrCachePreviewStale) {
			t.Fatalf("expired preview enabled: %v", err)
		}
	})
	t.Run("preview expired and payload cleared", func(t *testing.T) {
		f := newCacheEnableFixture(t, newSQLiteStore(t), "")
		f.dryRun(t, true)
		expired := time.Now().UTC().Add(-time.Minute)
		if _, err := f.s.db.ExecContext(t.Context(), `UPDATE sync_run_previews SET expires_at=?`, expired); err != nil {
			t.Fatal(err)
		}
		if err := f.s.ExpireSyncRunPreviews(t.Context(), time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		var cleared bool
		if err := f.s.db.QueryRowContext(t.Context(), `SELECT payload IS NULL FROM sync_run_previews`).Scan(&cleared); err != nil || !cleared {
			t.Fatalf("payload not cleared: %v %v", cleared, err)
		}
		if err := f.enable(t); !errors.Is(err, ErrCachePreviewStale) {
			t.Fatalf("expired, cleared preview: %v, want stale preview", err)
		}
	})
	t.Run("unexpired preview without payload is ineligible", func(t *testing.T) {
		f := newCacheEnableFixture(t, newSQLiteStore(t), "")
		f.dryRun(t, true)
		if _, err := f.s.db.ExecContext(t.Context(), `UPDATE sync_run_previews SET payload=NULL`); err != nil {
			t.Fatal(err)
		}
		err := f.enable(t)
		if !errors.Is(err, ErrCacheExecutionIneligible) || errors.Is(err, ErrCachePreviewStale) {
			t.Fatalf("unexpired preview without payload: %v", err)
		}
	})
	t.Run("digest cannot authorize an older revision", func(t *testing.T) {
		f := newCacheEnableFixture(t, newSQLiteStore(t), "")
		f.publish(t, f.payload(t, "Weekly sync"), `[]`)
		f.dryRun(t, true)
		if _, err := f.s.db.ExecContext(t.Context(), `UPDATE projection_mutation_guards SET revision=1 WHERE calendar_id=?`, f.source); err != nil {
			t.Fatal(err)
		}
		f.markPolled(t, "cursor-1", time.Now().UTC())
		if err := f.enable(t); !errors.Is(err, ErrCachePreviewStale) {
			t.Fatalf("older revision enabled: %v", err)
		}
	})
	t.Run("source not ready is not a stale preview", func(t *testing.T) {
		f := newCacheEnableFixture(t, newSQLiteStore(t), "")
		f.dryRun(t, true)
		if _, err := f.s.db.ExecContext(t.Context(), `UPDATE calendar_sync_state SET status='failed' WHERE calendar_id=?`, f.source); err != nil {
			t.Fatal(err)
		}
		err := f.enable(t)
		if !errors.Is(err, ErrProjectionSnapshotUnavailable) || errors.Is(err, ErrCachePreviewStale) {
			t.Fatalf("unready source: %v", err)
		}
	})
}

func TestProjectionContentDigestIgnoresOrderButNotContent(t *testing.T) {
	a := calendar.EventV2{ID: "a", Title: "A"}
	b := calendar.EventV2{ID: "b", Title: "B"}
	first, err := projectionContentDigest("UTC", []calendar.EventV2{a, b}, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, _ := projectionContentDigest("UTC", []calendar.EventV2{b, a}, nil)
	if first != second {
		t.Fatal("digest depends on event order")
	}
	for name, changed := range map[string]func() (string, error){
		"title": func() (string, error) {
			c := b
			c.Title = "C"
			return projectionContentDigest("UTC", []calendar.EventV2{a, c}, nil)
		},
		"timezone": func() (string, error) {
			return projectionContentDigest("Europe/Belgrade", []calendar.EventV2{a, b}, nil)
		},
		"attendees": func() (string, error) {
			c := b
			c.SourceAttendeesComplete = true
			return projectionContentDigest("UTC", []calendar.EventV2{a, c}, nil)
		},
		"removed": func() (string, error) { return projectionContentDigest("UTC", []calendar.EventV2{a}, nil) },
	} {
		got, err := changed()
		if err != nil || got == first {
			t.Fatalf("%s change not detected: %v", name, err)
		}
	}
}
