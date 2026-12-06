-- An account's display language preference (language_spec.md §3). Null until
-- the user chooses; only the three canonical tags are stored, never an alias.
ALTER TABLE users ADD COLUMN language TEXT
    CHECK (language IS NULL OR language IN ('zh-Hant', 'zh-Hans', 'en'));

-- profile:language is scope bit 4. A CHECK cannot be edited in place, so the
-- grants table is rebuilt with the widened mask; every other rule is as in 002.
CREATE TABLE tokens_new (
    id          TEXT PRIMARY KEY NOT NULL,
    username    TEXT NOT NULL REFERENCES users(username),
    digest      BLOB NOT NULL UNIQUE CHECK (length(digest) = 32),
    scopes      INTEGER NOT NULL CHECK (scopes BETWEEN 1 AND 7),
    expires_at  TEXT NOT NULL,
    revoked     INTEGER NOT NULL DEFAULT 0 CHECK (revoked IN (0, 1))
) STRICT;
INSERT INTO tokens_new (id, username, digest, scopes, expires_at, revoked)
    SELECT id, username, digest, scopes, expires_at, revoked FROM tokens;
DROP TABLE tokens;
ALTER TABLE tokens_new RENAME TO tokens;
CREATE INDEX tokens_by_user ON tokens(username, id);
