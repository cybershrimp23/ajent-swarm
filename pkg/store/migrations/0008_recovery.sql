-- Restart recovery: structured launch options per child row so a restart can
-- relaunch a lost session the way it was launched (argv stays the display
-- summary), the startup recovery record of the sessions a restart lost
-- (payload is fleet's versioned JSON, the store never reads it), and the
-- chain survival columns plus successor rebinds so run history and job
-- targets follow the session a recreated session became.
ALTER TABLE children ADD COLUMN launch_mode TEXT NOT NULL DEFAULT '';
ALTER TABLE children ADD COLUMN launch_target TEXT NOT NULL DEFAULT '';
ALTER TABLE children ADD COLUMN model TEXT NOT NULL DEFAULT '';
ALTER TABLE children ADD COLUMN command_prefix TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS recovery (
    id          INTEGER PRIMARY KEY CHECK (id = 1),
    state       TEXT NOT NULL,
    created_at  INTEGER NOT NULL,            -- unix ms the loss was detected
    updated_at  INTEGER NOT NULL,            -- unix ms of the last write
    resolved_at INTEGER NOT NULL DEFAULT 0,  -- unix ms the lifecycle settled
    payload     TEXT NOT NULL DEFAULT '{}'
);

ALTER TABLE chains ADD COLUMN composed TEXT NOT NULL DEFAULT '';
ALTER TABLE chains ADD COLUMN final_attempt INTEGER NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS session_rebinds (
    old_id TEXT PRIMARY KEY,
    new_id TEXT NOT NULL,
    at     INTEGER NOT NULL             -- unix ms the rebind landed
);
