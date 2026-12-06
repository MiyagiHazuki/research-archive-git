-- Persist binding in the metadata backup. Supplying two individually valid
-- paths must not accidentally attach a database to another user's data disk.
CREATE TABLE data_volume (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    id TEXT NOT NULL CHECK (length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
    layout_version INTEGER NOT NULL CHECK (layout_version=1)
) STRICT;
