package storage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNativeDevices(t *testing.T) {
	test := func(t *testing.T, url string) {
		ctx := t.Context()
		s, err := Open(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.CheckSchema(ctx); err != nil {
			t.Fatal(err)
		}
		device, token, err := s.IssueDevice(ctx, "example", "tablet")
		if err != nil {
			t.Fatal(err)
		}
		defer s.db.ExecContext(ctx, s.query("DELETE FROM native_devices WHERE id=?"), device.ID)
		var hash string
		if err := s.db.QueryRowContext(ctx, s.query("SELECT token_hash FROM native_devices WHERE id=?"), device.ID).Scan(&hash); err != nil || hash == token || len(hash) != 64 {
			t.Fatal("invalid stored digest")
		}
		if owner, err := s.DeviceOwner(ctx, token); err != nil || owner != "example" {
			t.Fatal("unknown device")
		}
		if err := s.RevokeDevice(ctx, "example", device.ID); err != nil {
			t.Fatal(err)
		}
		if owner, err := s.DeviceOwner(ctx, token); err != nil || owner != "" {
			t.Fatal("revocation failed")
		}
	}
	t.Run("sqlite", func(t *testing.T) { test(t, "sqlite://"+filepath.Join(t.TempDir(), "db")) })
	if url := os.Getenv("TEST_POSTGRES_URL"); url != "" {
		t.Run("postgres", func(t *testing.T) { test(t, url) })
	}
}
