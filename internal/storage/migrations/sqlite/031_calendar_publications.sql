CREATE TABLE calendar_publications (
 calendar_id TEXT PRIMARY KEY REFERENCES calendars(id) ON DELETE CASCADE,
 binding TEXT NOT NULL,
 generation BIGINT NOT NULL,
 mutation_epoch BIGINT NOT NULL,
 revision TEXT NOT NULL,
 window_start TEXT NOT NULL,
 window_end TEXT NOT NULL,
 succeeded_at TEXT NOT NULL,
 due_at TEXT NOT NULL,
 grant_revision TEXT NOT NULL,
 series_complete BOOLEAN NOT NULL,
 deletions_complete BOOLEAN NOT NULL,
 series_cursor TEXT NOT NULL,
 input_hash TEXT NOT NULL,
 verified_series TEXT NOT NULL
);
CREATE TABLE calendar_publication_events (
 calendar_id TEXT NOT NULL REFERENCES calendar_publications(calendar_id) ON DELETE CASCADE,
 event_id TEXT NOT NULL,
 series_id TEXT NOT NULL,
 is_master BOOLEAN NOT NULL,
 is_cancelled BOOLEAN NOT NULL,
 time_kind TEXT NOT NULL,
 range_start TEXT NOT NULL,
 range_end TEXT NOT NULL,
 payload_json TEXT NOT NULL,
 PRIMARY KEY(calendar_id,event_id)
);
CREATE INDEX calendar_publication_range ON calendar_publication_events(calendar_id,time_kind,range_start,range_end);
CREATE INDEX calendar_publication_series ON calendar_publication_events(calendar_id,series_id);
CREATE TABLE calendar_publication_changes (
 calendar_id TEXT NOT NULL REFERENCES calendars(id) ON DELETE CASCADE,
 event_id TEXT NOT NULL,
 binding TEXT NOT NULL,
 generation BIGINT NOT NULL,
 deleted BOOLEAN NOT NULL,
 payload_json TEXT NOT NULL,
 PRIMARY KEY(calendar_id,event_id)
);
CREATE TABLE calendar_publication_leases (
 calendar_id TEXT PRIMARY KEY REFERENCES calendars(id) ON DELETE CASCADE,
 generation BIGINT NOT NULL,
 grant_revision TEXT NOT NULL,
 expires_ms BIGINT NOT NULL
);
