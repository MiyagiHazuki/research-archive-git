-- The verified data volume holds the registry itself. These fields bind the
-- live metadata to its registry, record the last atomic restore, and keep
-- the next automatic backup deadline across restarts (nanoseconds UTC).
CREATE TABLE backup_control (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 registry_id TEXT NOT NULL DEFAULT '' CHECK(registry_id='' OR (length(registry_id)=32 AND registry_id NOT GLOB '*[^0-9a-f]*')),
 restore_generation TEXT NOT NULL DEFAULT '' CHECK(restore_generation='' OR (length(restore_generation)=32 AND restore_generation NOT GLOB '*[^0-9a-f]*')),
 next_due_ns INTEGER NOT NULL DEFAULT 0 CHECK(next_due_ns>=0)
) STRICT;
INSERT INTO backup_control(singleton) VALUES(1);

-- A status query can complete during database replacement. Its bounded audit
-- event is journaled outside the replacement and replayed exactly once.
ALTER TABLE admin_audit ADD COLUMN cutover_event TEXT CHECK(cutover_event IS NULL OR length(cutover_event)=32);
CREATE UNIQUE INDEX audit_cutover_once ON admin_audit(cutover_event) WHERE cutover_event IS NOT NULL;
