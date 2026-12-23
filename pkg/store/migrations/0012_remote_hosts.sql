CREATE TABLE IF NOT EXISTS remote_hosts (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL UNIQUE,
    token_hash   TEXT NOT NULL UNIQUE,
    created_at   INTEGER NOT NULL,
    last_used_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS remote_sessions (
    host_id          TEXT NOT NULL,
    native_id        TEXT NOT NULL,
    instance_token   TEXT NOT NULL,
    session_id       TEXT NOT NULL UNIQUE,
    session_name     TEXT NOT NULL DEFAULT '',
    workspace        TEXT NOT NULL DEFAULT '',
    model            TEXT NOT NULL DEFAULT '',
    pid              INTEGER NOT NULL DEFAULT 0,
    started_at       INTEGER NOT NULL DEFAULT 0,
    last_seen_at     INTEGER NOT NULL DEFAULT 0,
    state            TEXT NOT NULL DEFAULT 'reconnecting',
    detail           TEXT NOT NULL DEFAULT '',
    oneshot          INTEGER NOT NULL DEFAULT 0,
    exited_at        INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (host_id, native_id, instance_token),
    FOREIGN KEY (host_id) REFERENCES remote_hosts(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_remote_sessions_host ON remote_sessions(host_id, last_seen_at);
