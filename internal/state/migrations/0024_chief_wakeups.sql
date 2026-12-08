ALTER TABLE inbox_items ADD COLUMN wakeup_hop INTEGER NOT NULL DEFAULT 0;

CREATE TABLE chief_wakeups (
    id INTEGER PRIMARY KEY,
    source_inbox_id INTEGER NOT NULL REFERENCES inbox_items(id),
    kind TEXT NOT NULL CHECK (kind IN ('time')),
    note TEXT NOT NULL,
    wake_at INTEGER NOT NULL,
    hop INTEGER NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'fired', 'cancelled')),
    fired_inbox_id INTEGER UNIQUE REFERENCES inbox_items(id),
    created_at INTEGER NOT NULL,
    fired_at INTEGER,
    cancelled_at INTEGER
);

CREATE INDEX chief_wakeups_pending_time ON chief_wakeups(wake_at)
    WHERE status = 'pending' AND kind = 'time';
