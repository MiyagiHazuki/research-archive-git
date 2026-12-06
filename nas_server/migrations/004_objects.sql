-- Owner namespaces use an opaque, permanent key, independent of the NAS login.
-- A deleted login can later be recreated without inheriting its former namespace.
CREATE TABLE namespaces (
    storage_key TEXT PRIMARY KEY NOT NULL DEFAULT (lower(hex(randomblob(16)))),
    username TEXT UNIQUE REFERENCES users(username) ON DELETE SET NULL,
    CHECK (length(storage_key)=32 AND storage_key NOT GLOB '*[^0-9a-f]*')
) STRICT;
INSERT INTO namespaces(username) SELECT username FROM users;
CREATE TRIGGER users_namespace AFTER INSERT ON users
BEGIN
    INSERT INTO namespaces(username) VALUES(NEW.username);
END;

-- A row is an inventory entry, not a grant or a live snapshot reference.
-- There are no rows for in-flight writes. Empty inventories need no mount.
CREATE TABLE objects (
    storage_key TEXT NOT NULL REFERENCES namespaces(storage_key),
    id TEXT NOT NULL CHECK (length(id)=64 AND id NOT GLOB '*[^0-9a-f]*'),
    kind INTEGER NOT NULL CHECK (kind BETWEEN 1 AND 4),
    size_bytes INTEGER NOT NULL CHECK (size_bytes BETWEEN 1 AND 4194304),
    payload BLOB,
    stored_ns INTEGER NOT NULL,
    PRIMARY KEY (storage_key,id),
    CHECK ((kind=1 AND payload IS NULL) OR (kind<>1 AND payload IS NOT NULL AND length(payload)=size_bytes))
) STRICT, WITHOUT ROWID;

-- References are extracted only from validated canonical bytes. A target may
-- arrive later in the session; completeness and kind are verified at finalize.
CREATE TABLE object_edges (
    storage_key TEXT NOT NULL,
    source TEXT NOT NULL,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    target TEXT NOT NULL CHECK (length(target)=64 AND target NOT GLOB '*[^0-9a-f]*'),
    kind INTEGER NOT NULL CHECK (kind BETWEEN 1 AND 4),
    expected_length INTEGER CHECK (expected_length>0),
    PRIMARY KEY(storage_key,source,ordinal),
    FOREIGN KEY(storage_key,source) REFERENCES objects(storage_key,id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
