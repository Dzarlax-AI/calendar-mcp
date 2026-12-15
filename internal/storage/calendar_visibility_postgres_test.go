//go:build integration

package storage

import (
	"testing"
	"time"
)

func TestPostgresCalendarVisibility(t *testing.T) {
	ctx := t.Context()
	s := newAuthorityPostgresStore(t, 32)
	now := time.Now().UTC()
	if err := s.CreateConnection(ctx, Connection{ScopesJSON: "[]", ID: "account", Provider: "google", AccountFingerprint: "test", DisplayName: "test", Status: "connected", EncryptedCredentials: []byte("fixture"), CredentialVersion: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	c := Calendar{ID: "google:account:primary", ConnectionID: "account", ProviderCalendarID: "primary", Name: "test", CanRead: true, GooglePrimary: true, DiscoveredAt: now}
	if err := s.UpsertCalendar(ctx, c); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE calendars SET detail_receipt='owner:2316b34a-b35e-46cb-bce9-dbd51b3bb203' WHERE id=$1", c.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, hidden := range []bool{false, true} {
		if hidden {
			if err := s.SetCalendarVisibility(ctx, c.ID, true); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := s.ListAllCalendars(ctx)
		if err != nil || len(rows) != 1 || rows[0].HiddenByDefault != hidden || !rows[0].InvitationEligible() || rows[0].CanWrite {
			t.Fatal("unexpected calendar after migration", err)
		}
		catalog, err := s.CachedCalendarCatalog(ctx)
		if err != nil || len(catalog) != 1 || !catalog[0].InvitationEligible {
			t.Fatal("agenda grant inconsistent", err)
		}
	}
}
