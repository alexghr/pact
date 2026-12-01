ALTER TABLE inbox_items DROP COLUMN status;
ALTER TABLE inbox_items ADD COLUMN queued INTEGER NOT NULL DEFAULT 1;

CREATE TABLE inbox_scheduler (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    enabled INTEGER NOT NULL DEFAULT 0,
    active_limit INTEGER NOT NULL DEFAULT 1 CHECK (active_limit > 0)
);
INSERT INTO inbox_scheduler(singleton) VALUES (1);

CREATE TABLE inbox_attempts (
    id INTEGER PRIMARY KEY,
    item_id INTEGER NOT NULL REFERENCES inbox_items(id),
    phase TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    detail TEXT NOT NULL DEFAULT ''
);
CREATE INDEX inbox_attempts_by_item ON inbox_attempts(item_id, id);
