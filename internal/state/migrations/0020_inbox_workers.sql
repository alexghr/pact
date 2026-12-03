-- The first execution, not the latest resume, owns dispatch evidence.
ALTER TABLE inbox_attempts ADD COLUMN worker_execution INTEGER REFERENCES executions(id);
CREATE UNIQUE INDEX inbox_worker_execution ON inbox_attempts(worker_execution) WHERE worker_execution IS NOT NULL;
ALTER TABLE inbox_attempts ADD COLUMN brief TEXT NOT NULL DEFAULT '';
ALTER TABLE inbox_attempts ADD COLUMN delivered_at INTEGER;
