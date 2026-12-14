-- Fired wakeups now carry a typed event and are delivered like any other
-- event. Backfill items fired before this migration from their wakeup and the
-- watched task's current outcome, using the same fields and detail bound as
-- wakeupEvent. chief_wakeups.fired_inbox_id still links each item to its
-- wakeup.
UPDATE inbox_items AS f
SET event_kind = CASE w.kind WHEN 'time' THEN 'timer.due' ELSE 'staff.ended' END,
    event_at = CASE w.kind WHEN 'time' THEN w.wake_at ELSE COALESCE(NULLIF(x.finished_at, 0), w.fired_at) END,
    trigger_ref = 'wakeup #' || w.id,
    event_payload = CASE w.kind WHEN 'time' THEN '' ELSE json_patch(json_patch(json_patch(
        json_object('inboxId', i.id, 'target', i.target, 'status', i.status),
        CASE WHEN x.session_id IS NULL THEN '{}' ELSE json_object('sessionId', x.session_id) END),
        CASE WHEN i.detail = '' THEN '{}' ELSE json_object('detail', substr(i.detail, 1, 1000)) END),
        CASE WHEN i.report = '' THEN '{}' ELSE json_object('report', i.report) END)
    END
FROM chief_wakeups AS w
LEFT JOIN inbox_items AS i ON i.id = w.watch_inbox_id
LEFT JOIN executions AS x ON x.id = i.execution_id
WHERE w.fired_inbox_id = f.id AND f.event_kind = '';

UPDATE inbox_items SET source = 'event' WHERE source = 'wakeup';
