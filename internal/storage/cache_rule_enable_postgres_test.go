//go:build integration

package storage

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"
)

func newCacheEnablePostgresStore(t *testing.T) (*Store, string) {
	t.Helper()
	databaseURL := os.Getenv("TEST_POSTGRES_URL")
	if databaseURL == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	s, err := Open(t.Context(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err = s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	prefix := "enable" + strconv.FormatInt(time.Now().UnixNano(), 10) + "-"
	// Other Postgres tests count rows globally, so remove everything this
	// fixture created. Deletion order follows foreign keys.
	t.Cleanup(func() {
		ctx := context.Background()
		like := prefix + "%"
		for _, q := range []string{
			`DELETE FROM sync_run_previews WHERE run_id IN (SELECT id FROM sync_runs WHERE rule_id LIKE $1)`,
			`DELETE FROM sync_runs WHERE rule_id LIKE $1`,
			`DELETE FROM sync_jobs WHERE rule_id LIKE $1`,
			`DELETE FROM sync_rules WHERE id LIKE $1`,
			`DELETE FROM projection_revision_provenance WHERE calendar_id LIKE $1`,
			`DELETE FROM projection_snapshots WHERE calendar_id LIKE $1`,
			`DELETE FROM projection_snapshot_staging WHERE calendar_id LIKE $1`,
			`DELETE FROM projection_mutation_guards WHERE calendar_id LIKE $1`,
			`DELETE FROM calendar_sync_state WHERE calendar_id LIKE $1`,
			`DELETE FROM calendars WHERE id LIKE $1`,
			`DELETE FROM connections WHERE id LIKE $1`,
		} {
			if _, err := s.db.ExecContext(ctx, q, like); err != nil {
				t.Logf("cleanup %q: %v", q, err)
			}
		}
	})
	return s, prefix
}

func TestEnableCachedRuleAcceptsUnchangedNewerRevisionPostgres(t *testing.T) {
	s, prefix := newCacheEnablePostgresStore(t)
	runEnableAcceptsUnchangedNewerRevision(t, s, prefix)
}

func TestEnableCachedRuleRefusesChangedSourcePostgres(t *testing.T) {
	s, prefix := newCacheEnablePostgresStore(t)
	runEnableRefusesChangedSource(t, s, prefix)
}
