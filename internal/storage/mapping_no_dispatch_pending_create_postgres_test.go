//go:build integration

package storage

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"
)

func TestPostgresRestoreMappingAfterNoDispatchToPendingCreate(t *testing.T) {
	raw := os.Getenv("TEST_POSTGRES_URL")
	if raw == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || (u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") || u.Path == "" || u.Path == "/" || u.Query().Has("host") || u.Query().Has("hostaddr") || u.Query().Has("service") || os.Getenv("TEST_POSTGRES_DISPOSABLE") != "1" {
		t.Fatal("test requires TEST_POSTGRES_DISPOSABLE=1 and an explicit loopback PostgreSQL database URL")
	}
	for _, kind := range []string{"pending_update", "pending_delete"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			admin, err := Open(ctx, raw)
			if err != nil {
				t.Fatal(err)
			}
			defer admin.Close()
			schema := fmt.Sprintf("restore_create_%d", time.Now().UnixNano())
			if _, err = admin.db.ExecContext(ctx, `CREATE SCHEMA `+schema); err != nil {
				t.Fatal(err)
			}
			defer func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if _, err := admin.db.ExecContext(cleanup, `DROP SCHEMA `+schema+` CASCADE`); err != nil {
					t.Errorf("drop test schema: %v", err)
				}
			}()
			scoped := *u
			q := scoped.Query()
			q.Set("search_path", schema)
			scoped.RawQuery = q.Encode()
			s, err := Open(ctx, scoped.String())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err = s.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			testRestoreToPendingCreate(t, s, kind)
		})
	}
}
