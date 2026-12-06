CREATE TABLE repositories (
    id    TEXT PRIMARY KEY NOT NULL CHECK (length(id) = 32 AND id NOT GLOB '*[^0-9a-f]*'),
    owner TEXT NOT NULL REFERENCES users(username),
    name  TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 64 AND name NOT GLOB '*[^A-Za-z0-9_.-]*' AND name NOT GLOB '[_.-]*'),
    head  TEXT CHECK (head IS NULL OR (length(head) = 64 AND head NOT GLOB '*[^0-9a-f]*')),
    UNIQUE (owner, name)
) STRICT;

CREATE INDEX repositories_by_owner ON repositories(owner, id);

CREATE TABLE quota_usage (
    username         TEXT PRIMARY KEY NOT NULL REFERENCES users(username),
    used_bytes       INTEGER NOT NULL DEFAULT 0 CHECK (used_bytes >= 0),
    reserved_bytes   INTEGER NOT NULL DEFAULT 0 CHECK (reserved_bytes >= 0),
    used_objects     INTEGER NOT NULL DEFAULT 0 CHECK (used_objects >= 0),
    reserved_objects INTEGER NOT NULL DEFAULT 0 CHECK (reserved_objects >= 0)
) STRICT;

INSERT INTO quota_usage (username) SELECT username FROM users;
