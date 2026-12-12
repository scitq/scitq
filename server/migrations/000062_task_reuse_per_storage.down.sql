-- Keep the most recent entry of each key.
DELETE FROM task_reuse a USING task_reuse b
 WHERE a.reuse_key = b.reuse_key
   AND (a.created_at, a.storage) < (b.created_at, b.storage);
ALTER TABLE task_reuse DROP CONSTRAINT task_reuse_pkey;
ALTER TABLE task_reuse DROP COLUMN storage;
ALTER TABLE task_reuse ADD PRIMARY KEY (reuse_key);
