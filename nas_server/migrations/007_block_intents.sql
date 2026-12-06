-- Crash journal for writes that can outlive their HTTP request. Recovery
-- visits only recorded shards rather than scanning a multi-terabyte disk.
CREATE TABLE block_intents (
    storage_key TEXT NOT NULL REFERENCES namespaces(storage_key),
    id TEXT NOT NULL CHECK (length(id)=64 AND id NOT GLOB '*[^0-9a-f]*'),
    size_bytes INTEGER NOT NULL CHECK (size_bytes BETWEEN 1 AND 4194304),
    PRIMARY KEY(storage_key,id)
) STRICT, WITHOUT ROWID;
