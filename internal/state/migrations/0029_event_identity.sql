-- Identity of an event published by an external connector: the publisher's
-- name and its key for the event. Pact-internal events (wakeups) leave both
-- empty. Keys are scoped per source, so equal keys from different sources
-- remain distinct signals.
ALTER TABLE inbox_items ADD COLUMN event_source TEXT NOT NULL DEFAULT '';
ALTER TABLE inbox_items ADD COLUMN event_key TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX inbox_items_event_identity ON inbox_items(event_source, event_key)
    WHERE event_source != '';
