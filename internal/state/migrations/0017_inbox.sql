CREATE TABLE inbox_items (
    id INTEGER PRIMARY KEY,
    request_key TEXT UNIQUE,
    assignment TEXT NOT NULL,
    origin TEXT NOT NULL DEFAULT 'manual',
    created_at INTEGER NOT NULL,
    status TEXT NOT NULL DEFAULT 'queued'
);
