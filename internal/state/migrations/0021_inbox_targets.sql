-- Replace inbox_attempts and slot-based admission with target-queued inbox items.
CREATE TABLE inbox_items_new (
    id INTEGER PRIMARY KEY,
    parent_id INTEGER REFERENCES inbox_items_new(id),
    target TEXT NOT NULL DEFAULT 'chief',
    source TEXT NOT NULL DEFAULT 'manual',
    text TEXT NOT NULL,
    request_key TEXT UNIQUE,
    harness TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    effort TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'queued',
    detail TEXT NOT NULL DEFAULT '',
    execution_id INTEGER UNIQUE REFERENCES executions(id),
    created_at INTEGER NOT NULL,
    delivered_at INTEGER
);

INSERT INTO inbox_items_new(
    id, parent_id, target, source, text, request_key,
    harness, model, effort, status, detail, execution_id, created_at, delivered_at
)
SELECT
    i.id,
    NULL,
    CASE WHEN a.worker_execution IS NOT NULL THEN 'worker' ELSE 'chief' END,
    i.source,
    CASE WHEN a.worker_execution IS NOT NULL AND a.brief <> '' THEN a.brief ELSE i.text END,
    i.request_key,
    '',
    '',
    '',
    CASE
        WHEN i.queued THEN 'queued'
        WHEN a.phase IN ('reserved', 'triaging', 'dispatching') THEN 'running'
        WHEN a.phase IN ('succeeded', 'stopped') THEN 'completed'
        WHEN a.phase IN ('failed', 'workerFailed') THEN 'failed'
        WHEN a.phase IN ('interrupted', 'workerInterrupted', 'uncertain') THEN 'interrupted'
        ELSE 'queued'
    END,
    COALESCE(a.detail, ''),
    a.worker_execution,
    i.created_at,
    a.delivered_at
FROM inbox_items i
LEFT JOIN inbox_attempts a ON a.id = (
    SELECT MAX(id) FROM inbox_attempts WHERE item_id = i.id
);

DROP TABLE inbox_attempts;
DROP TABLE inbox_items;
ALTER TABLE inbox_items_new RENAME TO inbox_items;

CREATE INDEX inbox_queue ON inbox_items(target, id) WHERE status = 'queued';
CREATE INDEX inbox_items_by_parent ON inbox_items(parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX inbox_items_by_status ON inbox_items(target, status);

CREATE TABLE inbox_scheduler_new (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    enabled INTEGER NOT NULL DEFAULT 0
);
INSERT INTO inbox_scheduler_new(singleton, enabled)
SELECT singleton, enabled FROM inbox_scheduler;
DROP TABLE inbox_scheduler;
ALTER TABLE inbox_scheduler_new RENAME TO inbox_scheduler;
