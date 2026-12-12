-- One reuse entry per (key, storage): a task's result cached on OVH S3 and the
-- same result cached on Azure are both kept, and a run reuses the copy on its
-- own workspace storage (scheme://authority, '' for a local path).
ALTER TABLE task_reuse ADD COLUMN storage TEXT
    GENERATED ALWAYS AS (COALESCE(substring(output_path FROM '^[^:]+://[^/]+'), '')) STORED;
ALTER TABLE task_reuse DROP CONSTRAINT task_reuse_pkey;
ALTER TABLE task_reuse ADD PRIMARY KEY (reuse_key, storage);
