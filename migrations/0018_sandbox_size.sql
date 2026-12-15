-- 0018_sandbox_size.sql: the vCPUs and memory a sandbox asked for.
--
-- Zero means the sandbox took the runtime's default size. Both are written at
-- creation and never change.
ALTER TABLE sandboxes ADD COLUMN IF NOT EXISTS cpu_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sandboxes ADD COLUMN IF NOT EXISTS memory_mb INTEGER NOT NULL DEFAULT 0;
