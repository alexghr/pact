-- Optional observed data for automated Chief signals. event_kind = '' means
-- the item carries no event (manual items, staff briefs, human messages).
ALTER TABLE inbox_items ADD COLUMN event_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE inbox_items ADD COLUMN event_at INTEGER;
ALTER TABLE inbox_items ADD COLUMN event_payload TEXT NOT NULL DEFAULT '';
ALTER TABLE inbox_items ADD COLUMN trigger_ref TEXT NOT NULL DEFAULT '';
