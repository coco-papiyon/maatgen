ALTER TABLE sessions ADD COLUMN updated_at_ms INTEGER NOT NULL DEFAULT 0;

WITH activity_times(session_id, timestamp) AS (
    SELECT id, created_at FROM sessions
    UNION ALL SELECT id, closed_at FROM sessions WHERE closed_at IS NOT NULL
    UNION ALL SELECT session_id, created_at FROM events
    UNION ALL SELECT session_id, COALESCE(finished_at, started_at, created_at) FROM runs
), latest AS (
    SELECT session_id, CAST(ROUND(MAX(unixepoch(timestamp, 'subsec')) * 1000) AS INTEGER) AS updated_at_ms
    FROM activity_times
    GROUP BY session_id
)
UPDATE sessions
SET updated_at_ms = latest.updated_at_ms
FROM latest
WHERE sessions.id = latest.session_id;

CREATE INDEX sessions_updated_at_idx ON sessions(updated_at_ms DESC, id DESC);
