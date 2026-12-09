-- An interactive Chief schedules wakeups without an originating inbox item.
ALTER TABLE chief_wakeups RENAME TO chief_wakeups_old;

CREATE TABLE chief_wakeups (
    id INTEGER PRIMARY KEY,
    source_inbox_id INTEGER REFERENCES inbox_items(id),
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

INSERT INTO chief_wakeups
SELECT * FROM chief_wakeups_old;

DROP TABLE chief_wakeups_old;

CREATE INDEX chief_wakeups_pending_time ON chief_wakeups(wake_at)
    WHERE status = 'pending' AND kind = 'time';
