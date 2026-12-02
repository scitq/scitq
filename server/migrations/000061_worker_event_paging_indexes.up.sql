-- The events panel lists one worker's events, optionally of one level,
-- newest first: WHERE worker_id = $1 [AND level = $2] ORDER BY event_id DESC
-- LIMIT n. With these indexes the query reads exactly the rows it returns,
-- however many events a permanent worker has accumulated.
CREATE INDEX idx_worker_event_worker_level_id ON worker_event (worker_id, level, event_id DESC);
CREATE INDEX idx_worker_event_worker_id ON worker_event (worker_id, event_id DESC);
CREATE INDEX idx_worker_event_level_id ON worker_event (level, event_id DESC);
DROP INDEX IF EXISTS idx_worker_event_worker;
DROP INDEX IF EXISTS idx_worker_event_level;
