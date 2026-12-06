-- Long maintenance work runs inside ragd after the CLI that asked for it has
-- exited. Exactly one job is running at a time; admission is one statement.
-- A finished row keeps its final progress and a fixed error code, never the
-- text of a failure, until the operator or a later retention step removes it.
CREATE TABLE jobs (
 id TEXT PRIMARY KEY NOT NULL CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
 action TEXT NOT NULL CHECK(action IN ('gc.run','verify','reconcile','backup.meta','backup.restore')),
 state TEXT NOT NULL CHECK(state IN ('running','done','failed','canceled')),
 user TEXT NOT NULL DEFAULT '',
 started_ns INTEGER NOT NULL,
 finished_ns INTEGER,
 cancel_requested INTEGER NOT NULL DEFAULT 0 CHECK(cancel_requested IN (0,1)),
 phase TEXT NOT NULL DEFAULT '' CHECK(phase NOT GLOB '*[^a-z0-9_-]*'),
 scanned INTEGER NOT NULL DEFAULT 0 CHECK(scanned>=0),
 bytes INTEGER NOT NULL DEFAULT 0 CHECK(bytes>=0),
 candidates INTEGER NOT NULL DEFAULT 0 CHECK(candidates>=0),
 candidate_bytes INTEGER NOT NULL DEFAULT 0 CHECK(candidate_bytes>=0),
 reclaimed INTEGER NOT NULL DEFAULT 0 CHECK(reclaimed>=0),
 reclaimed_bytes INTEGER NOT NULL DEFAULT 0 CHECK(reclaimed_bytes>=0),
 problems INTEGER NOT NULL DEFAULT 0 CHECK(problems>=0),
 -- A fixed lowercase code, optionally followed by a colon and one object id.
 error TEXT NOT NULL DEFAULT '' CHECK(error NOT GLOB '*[^a-z0-9_:]*'),
 CHECK((state='running') = (finished_ns IS NULL)),
 CHECK((state='failed') = (error <> ''))
) STRICT;
CREATE INDEX jobs_listing ON jobs(state,started_ns DESC,id DESC);
CREATE INDEX jobs_last ON jobs(action,started_ns DESC,id DESC);
