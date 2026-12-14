ALTER TABLE inbox_items ADD COLUMN report TEXT NOT NULL DEFAULT '';

ALTER TABLE chief_wakeups RENAME TO chief_wakeups_old;

CREATE TABLE chief_wakeups (
    id INTEGER PRIMARY KEY,
    source_inbox_id INTEGER REFERENCES inbox_items(id),
    kind TEXT NOT NULL CHECK (kind IN ('time', 'inbox_end')),
    note TEXT NOT NULL,
    wake_at INTEGER,
    hop INTEGER NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'fired', 'cancelled')),
    fired_inbox_id INTEGER UNIQUE REFERENCES inbox_items(id),
    created_at INTEGER NOT NULL,
    fired_at INTEGER,
    cancelled_at INTEGER,
    watch_inbox_id INTEGER REFERENCES inbox_items(id),
    CHECK ((kind = 'time' AND wake_at IS NOT NULL AND watch_inbox_id IS NULL)
        OR (kind = 'inbox_end' AND wake_at IS NULL AND watch_inbox_id IS NOT NULL))
);

INSERT INTO chief_wakeups
SELECT *, NULL FROM chief_wakeups_old;

DROP TABLE chief_wakeups_old;

CREATE INDEX chief_wakeups_pending_time ON chief_wakeups(wake_at)
    WHERE status = 'pending' AND kind = 'time';

-- Also covers the scheduler's readiness check across both kinds.
-- Timers have NULL watch_inbox_id and don't conflict.
CREATE UNIQUE INDEX chief_wakeups_pending_inbox ON chief_wakeups(watch_inbox_id)
    WHERE status = 'pending';
