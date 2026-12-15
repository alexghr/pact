-- Chief can watch for one future event from a configured source: an event
-- watch matches a published event by source, kind and exact top-level payload
-- fields (watch_match, a JSON object) and expires unfired at expires_at.
-- One published event can satisfy several watches, which then share the
-- delivered item, so fired_inbox_id is no longer unique.
ALTER TABLE chief_wakeups RENAME TO chief_wakeups_old;

CREATE TABLE chief_wakeups (
    id INTEGER PRIMARY KEY,
    source_inbox_id INTEGER REFERENCES inbox_items(id),
    kind TEXT NOT NULL CHECK (kind IN ('time', 'inbox_end', 'event')),
    note TEXT NOT NULL,
    wake_at INTEGER,
    hop INTEGER NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'fired', 'cancelled', 'expired')),
    fired_inbox_id INTEGER REFERENCES inbox_items(id),
    created_at INTEGER NOT NULL,
    fired_at INTEGER,
    cancelled_at INTEGER,
    watch_inbox_id INTEGER REFERENCES inbox_items(id),
    watch_source TEXT,
    watch_kind TEXT,
    watch_match TEXT,
    expires_at INTEGER,
    CHECK ((kind = 'event') = (watch_source IS NOT NULL AND watch_kind IS NOT NULL
        AND watch_match IS NOT NULL AND expires_at IS NOT NULL)),
    CHECK ((kind = 'time' AND wake_at IS NOT NULL AND watch_inbox_id IS NULL)
        OR (kind = 'inbox_end' AND wake_at IS NULL AND watch_inbox_id IS NOT NULL)
        OR (kind = 'event' AND wake_at IS NULL AND watch_inbox_id IS NULL))
);

INSERT INTO chief_wakeups
SELECT *, NULL, NULL, NULL, NULL FROM chief_wakeups_old;

DROP TABLE chief_wakeups_old;

CREATE INDEX chief_wakeups_pending_time ON chief_wakeups(wake_at)
    WHERE status = 'pending' AND kind = 'time';

CREATE UNIQUE INDEX chief_wakeups_pending_inbox ON chief_wakeups(watch_inbox_id)
    WHERE status = 'pending';

CREATE INDEX chief_wakeups_pending_event ON chief_wakeups(watch_source, watch_kind)
    WHERE status = 'pending' AND kind = 'event';

CREATE INDEX chief_wakeups_fired_inbox ON chief_wakeups(fired_inbox_id);
