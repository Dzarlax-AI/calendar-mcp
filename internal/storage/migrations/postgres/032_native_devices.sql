CREATE TABLE native_devices (
    id TEXT PRIMARY KEY,
    owner_login TEXT NOT NULL,
    name TEXT NOT NULL,
    token_hash TEXT NOT NULL UNIQUE,
    created_ms BIGINT NOT NULL,
    revoked_ms BIGINT
);
CREATE INDEX native_devices_owner_idx ON native_devices(owner_login, created_ms);
