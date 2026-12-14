package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

type NativeDevice struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Created int64  `json:"created_ms"`
}

func deviceDigest(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

func (s *Store) IssueDevice(ctx context.Context, owner, name string) (NativeDevice, string, error) {
	if owner == "" || name == "" {
		return NativeDevice{}, "", errors.New("missing device metadata")
	}
	secret := make([]byte, 32)
	rand.Read(secret)
	token := "dayline_" + base64.RawURLEncoding.EncodeToString(secret)
	device := NativeDevice{ID: rand.Text(), Name: name, Created: time.Now().UnixMilli()}
	_, err := s.db.ExecContext(ctx, s.query("INSERT INTO native_devices (id, owner_login, name, token_hash, created_ms) VALUES (?,?,?,?,?)"), device.ID, owner, name, deviceDigest(token), device.Created)
	if err != nil {
		return NativeDevice{}, "", err
	}
	return device, token, nil
}

func (s *Store) DeviceOwner(ctx context.Context, token string) (string, error) {
	if len(token) != 51 || !strings.HasPrefix(token, "dayline_") {
		return "", nil
	}
	var owner string
	err := s.db.QueryRowContext(ctx, s.query("SELECT owner_login FROM native_devices WHERE token_hash=? AND revoked_ms IS NULL"), deviceDigest(token)).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return owner, err
}

func (s *Store) ListDevices(ctx context.Context, owner string) ([]NativeDevice, error) {
	rows, err := s.db.QueryContext(ctx, s.query("SELECT id,name,created_ms FROM native_devices WHERE owner_login=? AND revoked_ms IS NULL ORDER BY created_ms DESC,id"), owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	devices := []NativeDevice{}
	for rows.Next() {
		var d NativeDevice
		if err := rows.Scan(&d.ID, &d.Name, &d.Created); err != nil {
			return nil, err
		}
		devices = append(devices, d)
	}
	return devices, rows.Err()
}

func (s *Store) RevokeDevice(ctx context.Context, owner, id string) error {
	result, err := s.db.ExecContext(ctx, s.query("UPDATE native_devices SET revoked_ms=? WHERE id=? AND owner_login=? AND revoked_ms IS NULL"), time.Now().UnixMilli(), id, owner)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrNotFound
	}
	return nil
}
