-- The canonical root is independent of the caller's opaque binding/journal.
CREATE TABLE workspace (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    root TEXT NOT NULL,
    record BLOB
) STRICT;

CREATE TABLE objects (
    id BLOB PRIMARY KEY CHECK (length(id) = 32),
    kind INTEGER NOT NULL CHECK (kind BETWEEN 1 AND 4),
    size INTEGER NOT NULL CHECK (size >= 0),
    payload BLOB,
    path TEXT NOT NULL,
    offset INTEGER NOT NULL CHECK (offset >= 0)
) STRICT, WITHOUT ROWID;

CREATE TABLE parts (
    part INTEGER PRIMARY KEY CHECK (part >= 0),
    body BLOB
) STRICT;

CREATE TABLE paths (
    path TEXT PRIMARY KEY,
    id BLOB NOT NULL CHECK (length(id) = 32)
) STRICT, WITHOUT ROWID;

CREATE TABLE base_paths (
    path TEXT PRIMARY KEY,
    id BLOB NOT NULL CHECK (length(id) = 32)
) STRICT, WITHOUT ROWID;

CREATE TABLE base_blocks (
    id BLOB PRIMARY KEY CHECK (length(id) = 32),
    path TEXT NOT NULL,
    offset INTEGER NOT NULL CHECK (offset >= 0)
) STRICT, WITHOUT ROWID;

PRAGMA user_version = 1;
