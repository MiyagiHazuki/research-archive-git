-- Session ownership follows the immutable storage key. Public IDs are opaque.
CREATE TABLE sessions (
 id TEXT PRIMARY KEY NOT NULL, storage_key TEXT NOT NULL REFERENCES namespaces(storage_key),
 repo_id TEXT NOT NULL, operation TEXT NOT NULL CHECK(operation IN ('push','pull','restore')),
 idem TEXT, base_head TEXT, target TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('CREATED','RESERVED','UPLOADING','VERIFYING','COMMITTED','ABORTED','EXPIRED','FAILED')),
 created_ns INTEGER NOT NULL, expires_ns INTEGER NOT NULL, result TEXT, failure TEXT,
 manifest_hash TEXT, part_count INTEGER, UNIQUE(storage_key,repo_id,operation,idem)
) STRICT;
CREATE INDEX sessions_owner_state ON sessions(storage_key,state,id);
CREATE INDEX sessions_expiry ON sessions(state,expires_ns);
CREATE TABLE manifest_parts (
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 part INTEGER NOT NULL CHECK(part>=0), digest BLOB NOT NULL CHECK(length(digest)=32), size_bytes INTEGER NOT NULL CHECK(size_bytes>0),
 PRIMARY KEY(session,part)
) STRICT, WITHOUT ROWID;
CREATE TABLE staged_objects (
 session TEXT NOT NULL, part INTEGER NOT NULL, id TEXT NOT NULL, kind INTEGER NOT NULL CHECK(kind BETWEEN 1 AND 4), size_bytes INTEGER NOT NULL CHECK(size_bytes BETWEEN 1 AND 4194304), payload BLOB,
 units INTEGER NOT NULL CHECK(units>=1), PRIMARY KEY(session,id), FOREIGN KEY(session,part) REFERENCES manifest_parts(session,part) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
CREATE TABLE staged_edges (
 session TEXT NOT NULL, source TEXT NOT NULL, ordinal INTEGER NOT NULL, target TEXT NOT NULL, kind INTEGER NOT NULL, expected_length INTEGER,
 PRIMARY KEY(session,source,ordinal), FOREIGN KEY(session,source) REFERENCES staged_objects(session,id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
CREATE TABLE leases (
 session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE, storage_key TEXT NOT NULL REFERENCES namespaces(storage_key),
 id TEXT NOT NULL, kind INTEGER NOT NULL, size_bytes INTEGER NOT NULL, units INTEGER NOT NULL CHECK(units>=1),
 PRIMARY KEY(session,id)
) STRICT, WITHOUT ROWID;
CREATE INDEX leases_by_object ON leases(storage_key,id,session);
-- Commit records survive snapshot pruning and repository deletion. repo_id is
-- an immutable identity, independent of a reused name. Retained content is in snapshot_objects.
CREATE TABLE commits (
 repo_id TEXT NOT NULL, id TEXT NOT NULL, storage_key TEXT NOT NULL REFERENCES namespaces(storage_key),
 parent TEXT, root TEXT NOT NULL, author TEXT NOT NULL, time_ns INTEGER NOT NULL, message TEXT NOT NULL, summary TEXT NOT NULL,
 retained INTEGER NOT NULL CHECK(retained IN(0,1)), PRIMARY KEY(repo_id,id)
) STRICT, WITHOUT ROWID;
CREATE TABLE snapshot_objects (
 repo_id TEXT NOT NULL, commit_id TEXT NOT NULL, storage_key TEXT NOT NULL, id TEXT NOT NULL,
 kind INTEGER NOT NULL, size_bytes INTEGER NOT NULL, units INTEGER NOT NULL CHECK(units>=1),
 PRIMARY KEY(repo_id,commit_id,id), FOREIGN KEY(repo_id,commit_id) REFERENCES commits(repo_id,id), FOREIGN KEY(storage_key,id) REFERENCES objects(storage_key,id)
) STRICT, WITHOUT ROWID;
CREATE INDEX snapshots_by_object ON snapshot_objects(storage_key,id);
