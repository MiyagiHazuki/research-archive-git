-- Bind a restore's idempotency key to both the expected HEAD and the
-- requested historical snapshot, even after that snapshot is pruned.
ALTER TABLE sessions ADD COLUMN source_commit TEXT
 CHECK(source_commit IS NULL OR (length(source_commit)=64 AND source_commit NOT GLOB '*[^0-9a-f]*'));
