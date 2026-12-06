-- Management audit: deliberately excludes request bodies, token material,
-- arbitrary exception text, and values merely supplied by the remote peer.
CREATE TABLE admin_audit (
 seq INTEGER PRIMARY KEY,
 time_ns INTEGER NOT NULL, uid INTEGER NOT NULL CHECK(uid>=0), gid INTEGER NOT NULL CHECK(gid>=0),
 action TEXT NOT NULL CHECK(length(action) BETWEEN 1 AND 40),
 target TEXT NOT NULL CHECK(length(target)<=130), outcome TEXT NOT NULL CHECK(length(outcome) BETWEEN 1 AND 48)
) STRICT;
CREATE INDEX admin_audit_time ON admin_audit(time_ns DESC,seq DESC);
CREATE INDEX admin_audit_action_time ON admin_audit(action,time_ns DESC,seq DESC);
