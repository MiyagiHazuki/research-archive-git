-- Work between fencing a scope and releasing its durable leases. A row
-- survives process death; recovery must finish it before opening listeners.
CREATE TABLE lifecycle_intents (
 storage_key TEXT NOT NULL REFERENCES namespaces(storage_key), owner TEXT NOT NULL,
 repo_id TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '',
 action TEXT NOT NULL CHECK (action IN ('user.disable','user.delete','repo.delete','tx.abort')),
 PRIMARY KEY(storage_key,repo_id,session_id)
) STRICT, WITHOUT ROWID;

-- In-memory admission gates drain live workers, while these guards keep a
-- committed fence in force until cleanup (including recovery) has finished.
CREATE TRIGGER fence_session_creation BEFORE INSERT ON sessions WHEN EXISTS (
 SELECT 1 FROM lifecycle_intents i WHERE i.storage_key=NEW.storage_key AND i.session_id='' AND (i.repo_id='' OR i.repo_id=NEW.repo_id)
) BEGIN SELECT RAISE(ABORT,'resource is fenced'); END;
CREATE TRIGGER fence_head_change BEFORE UPDATE OF head ON repositories WHEN EXISTS (
 SELECT 1 FROM lifecycle_intents i JOIN namespaces n USING(storage_key) WHERE n.username=NEW.owner AND i.session_id='' AND (i.repo_id='' OR i.repo_id=NEW.id)
) BEGIN SELECT RAISE(ABORT,'resource is fenced'); END;
