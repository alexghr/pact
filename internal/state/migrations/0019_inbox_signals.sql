ALTER TABLE inbox_items RENAME COLUMN assignment TO text;
ALTER TABLE inbox_items RENAME COLUMN origin TO source;

CREATE INDEX inbox_queue ON inbox_items(id) WHERE queued;
CREATE INDEX inbox_attempts_by_phase ON inbox_attempts(phase);
