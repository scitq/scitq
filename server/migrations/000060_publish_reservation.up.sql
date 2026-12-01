-- A publish folder chosen for `{unique_suffix}` is reserved when the
-- workflow is submitted, so a second workflow submitted before the first
-- publishes anything cannot pick the same folder. The primary key makes the
-- reservation atomic; it goes with the workflow when the workflow is deleted.
CREATE TABLE publish_reservation (
    uri         TEXT PRIMARY KEY,
    workflow_id INTEGER NOT NULL REFERENCES workflow(workflow_id) ON DELETE CASCADE,
    reserved_at TIMESTAMP NOT NULL DEFAULT NOW()
);
CREATE INDEX publish_reservation_workflow_idx ON publish_reservation(workflow_id);
