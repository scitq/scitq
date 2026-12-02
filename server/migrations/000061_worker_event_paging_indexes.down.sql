CREATE INDEX idx_worker_event_worker ON worker_event (worker_id);
CREATE INDEX idx_worker_event_level  ON worker_event (level);
DROP INDEX IF EXISTS idx_worker_event_worker_level_id;
DROP INDEX IF EXISTS idx_worker_event_worker_id;
DROP INDEX IF EXISTS idx_worker_event_level_id;
