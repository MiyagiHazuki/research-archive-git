CREATE TABLE users (
    username    TEXT PRIMARY KEY NOT NULL,
    quota_bytes INTEGER NOT NULL CHECK (quota_bytes > 0),
    max_objects INTEGER CHECK (max_objects > 0),
    status      TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled'))
) STRICT;
