-- Garbage collection bookkeeping.
--
-- gc_age is the grace clock of an indexed Block that no retained snapshot,
-- lease, write journal entry or backup pin holds. Triggers start the row when
-- such protection is lost or an unprotected Block is first indexed, and drop
-- it when protection returns, so the collector sees a Block only after its
-- clock has run for the grace period. Blocks already unreferenced here start
-- their clock at migration time: nothing the first run removes is younger
-- than a day.
CREATE TABLE gc_age (
    storage_key TEXT NOT NULL REFERENCES namespaces(storage_key),
    id TEXT NOT NULL CHECK (length(id)=64 AND id NOT GLOB '*[^0-9a-f]*'),
    since_sec INTEGER NOT NULL CHECK (since_sec > 0),
    PRIMARY KEY(storage_key, id),
    FOREIGN KEY(storage_key, id) REFERENCES objects(storage_key, id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

INSERT INTO gc_age(storage_key, id, since_sec)
SELECT o.storage_key, o.id, unixepoch() FROM objects o
WHERE o.kind=1
  AND NOT EXISTS (SELECT 1 FROM snapshot_objects s WHERE s.storage_key=o.storage_key AND s.id=o.id)
  AND NOT EXISTS (SELECT 1 FROM leases l WHERE l.storage_key=o.storage_key AND l.id=o.id)
  AND NOT EXISTS (SELECT 1 FROM block_intents i WHERE i.storage_key=o.storage_key AND i.id=o.id);

-- A claim is the collector's durable decision to remove one Block. While it
-- stands no snapshot, lease, journal entry or pin may name the Block, so a
-- push uploading the same content again fails at its reservation and retries
-- once the claim is gone, rather than referencing bytes about to be unlinked.
CREATE TABLE gc_claims (
    storage_key TEXT NOT NULL REFERENCES namespaces(storage_key),
    id TEXT NOT NULL CHECK (length(id)=64 AND id NOT GLOB '*[^0-9a-f]*'),
    claimed_sec INTEGER NOT NULL CHECK (claimed_sec > 0),
    PRIMARY KEY(storage_key, id),
    FOREIGN KEY(storage_key, id) REFERENCES objects(storage_key, id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- backup_pins hold the Blocks a metadata backup still depends on until that
-- backup is retired. Only the backup system writes and removes them.
CREATE TABLE backup_pins (
    backup_id TEXT NOT NULL CHECK (length(backup_id) BETWEEN 1 AND 128),
    storage_key TEXT NOT NULL REFERENCES namespaces(storage_key),
    id TEXT NOT NULL CHECK (length(id)=64 AND id NOT GLOB '*[^0-9a-f]*'),
    PRIMARY KEY(backup_id, storage_key, id)
) STRICT, WITHOUT ROWID;
CREATE INDEX backup_pins_by_object ON backup_pins(storage_key, id);

-- Protection gained drops the clock.
CREATE TRIGGER gc_hold_snapshot AFTER INSERT ON snapshot_objects WHEN NEW.kind=1 BEGIN
    DELETE FROM gc_age WHERE storage_key=NEW.storage_key AND id=NEW.id;
END;
CREATE TRIGGER gc_hold_lease AFTER INSERT ON leases WHEN NEW.kind=1 BEGIN
    DELETE FROM gc_age WHERE storage_key=NEW.storage_key AND id=NEW.id;
END;
CREATE TRIGGER gc_hold_intent AFTER INSERT ON block_intents BEGIN
    DELETE FROM gc_age WHERE storage_key=NEW.storage_key AND id=NEW.id;
END;
CREATE TRIGGER gc_hold_pin AFTER INSERT ON backup_pins BEGIN
    DELETE FROM gc_age WHERE storage_key=NEW.storage_key AND id=NEW.id;
END;

-- Protection lost restarts the clock when nothing else holds the indexed
-- Block. The snapshot probe comes first: after a push settles it is the
-- protection that ends the evaluation at one lookup.
CREATE TRIGGER gc_release_snapshot AFTER DELETE ON snapshot_objects WHEN OLD.kind=1 AND NOT EXISTS (
    SELECT 1 FROM snapshot_objects s WHERE s.storage_key=OLD.storage_key AND s.id=OLD.id)
    AND NOT EXISTS (SELECT 1 FROM leases l WHERE l.storage_key=OLD.storage_key AND l.id=OLD.id)
    AND NOT EXISTS (SELECT 1 FROM block_intents i WHERE i.storage_key=OLD.storage_key AND i.id=OLD.id)
    AND NOT EXISTS (SELECT 1 FROM backup_pins p WHERE p.storage_key=OLD.storage_key AND p.id=OLD.id)
    AND EXISTS (SELECT 1 FROM objects o WHERE o.storage_key=OLD.storage_key AND o.id=OLD.id AND o.kind=1)
BEGIN
    INSERT INTO gc_age(storage_key, id, since_sec) VALUES(OLD.storage_key, OLD.id, unixepoch())
    ON CONFLICT(storage_key, id) DO UPDATE SET since_sec=excluded.since_sec;
END;
CREATE TRIGGER gc_release_lease AFTER DELETE ON leases WHEN OLD.kind=1 AND NOT EXISTS (
    SELECT 1 FROM snapshot_objects s WHERE s.storage_key=OLD.storage_key AND s.id=OLD.id)
    AND NOT EXISTS (SELECT 1 FROM leases l WHERE l.storage_key=OLD.storage_key AND l.id=OLD.id)
    AND NOT EXISTS (SELECT 1 FROM block_intents i WHERE i.storage_key=OLD.storage_key AND i.id=OLD.id)
    AND NOT EXISTS (SELECT 1 FROM backup_pins p WHERE p.storage_key=OLD.storage_key AND p.id=OLD.id)
    AND EXISTS (SELECT 1 FROM objects o WHERE o.storage_key=OLD.storage_key AND o.id=OLD.id AND o.kind=1)
BEGIN
    INSERT INTO gc_age(storage_key, id, since_sec) VALUES(OLD.storage_key, OLD.id, unixepoch())
    ON CONFLICT(storage_key, id) DO UPDATE SET since_sec=excluded.since_sec;
END;
CREATE TRIGGER gc_release_intent AFTER DELETE ON block_intents WHEN NOT EXISTS (
    SELECT 1 FROM snapshot_objects s WHERE s.storage_key=OLD.storage_key AND s.id=OLD.id)
    AND NOT EXISTS (SELECT 1 FROM leases l WHERE l.storage_key=OLD.storage_key AND l.id=OLD.id)
    AND NOT EXISTS (SELECT 1 FROM block_intents i WHERE i.storage_key=OLD.storage_key AND i.id=OLD.id)
    AND NOT EXISTS (SELECT 1 FROM backup_pins p WHERE p.storage_key=OLD.storage_key AND p.id=OLD.id)
    AND EXISTS (SELECT 1 FROM objects o WHERE o.storage_key=OLD.storage_key AND o.id=OLD.id AND o.kind=1)
BEGIN
    INSERT INTO gc_age(storage_key, id, since_sec) VALUES(OLD.storage_key, OLD.id, unixepoch())
    ON CONFLICT(storage_key, id) DO UPDATE SET since_sec=excluded.since_sec;
END;
CREATE TRIGGER gc_release_pin AFTER DELETE ON backup_pins WHEN NOT EXISTS (
    SELECT 1 FROM snapshot_objects s WHERE s.storage_key=OLD.storage_key AND s.id=OLD.id)
    AND NOT EXISTS (SELECT 1 FROM leases l WHERE l.storage_key=OLD.storage_key AND l.id=OLD.id)
    AND NOT EXISTS (SELECT 1 FROM block_intents i WHERE i.storage_key=OLD.storage_key AND i.id=OLD.id)
    AND NOT EXISTS (SELECT 1 FROM backup_pins p WHERE p.storage_key=OLD.storage_key AND p.id=OLD.id)
    AND EXISTS (SELECT 1 FROM objects o WHERE o.storage_key=OLD.storage_key AND o.id=OLD.id AND o.kind=1)
BEGIN
    INSERT INTO gc_age(storage_key, id, since_sec) VALUES(OLD.storage_key, OLD.id, unixepoch())
    ON CONFLICT(storage_key, id) DO UPDATE SET since_sec=excluded.since_sec;
END;

-- A Block indexed while unprotected starts its clock at indexing.
CREATE TRIGGER gc_age_block AFTER INSERT ON objects WHEN NEW.kind=1 AND NOT EXISTS (
    SELECT 1 FROM snapshot_objects s WHERE s.storage_key=NEW.storage_key AND s.id=NEW.id)
    AND NOT EXISTS (SELECT 1 FROM leases l WHERE l.storage_key=NEW.storage_key AND l.id=NEW.id)
    AND NOT EXISTS (SELECT 1 FROM block_intents i WHERE i.storage_key=NEW.storage_key AND i.id=NEW.id)
    AND NOT EXISTS (SELECT 1 FROM backup_pins p WHERE p.storage_key=NEW.storage_key AND p.id=NEW.id)
BEGIN
    INSERT INTO gc_age(storage_key, id, since_sec) VALUES(NEW.storage_key, NEW.id, unixepoch())
    ON CONFLICT(storage_key, id) DO UPDATE SET since_sec=excluded.since_sec;
END;

-- Nothing may name a claimed Block until its claim is resolved.
CREATE TRIGGER gc_claimed_snapshot BEFORE INSERT ON snapshot_objects WHEN NEW.kind=1 AND EXISTS (
    SELECT 1 FROM gc_claims c WHERE c.storage_key=NEW.storage_key AND c.id=NEW.id)
BEGIN SELECT RAISE(ABORT, 'block claimed by garbage collection'); END;
CREATE TRIGGER gc_claimed_lease BEFORE INSERT ON leases WHEN NEW.kind=1 AND EXISTS (
    SELECT 1 FROM gc_claims c WHERE c.storage_key=NEW.storage_key AND c.id=NEW.id)
BEGIN SELECT RAISE(ABORT, 'block claimed by garbage collection'); END;
CREATE TRIGGER gc_claimed_intent BEFORE INSERT ON block_intents WHEN EXISTS (
    SELECT 1 FROM gc_claims c WHERE c.storage_key=NEW.storage_key AND c.id=NEW.id)
BEGIN SELECT RAISE(ABORT, 'block claimed by garbage collection'); END;
CREATE TRIGGER gc_claimed_pin BEFORE INSERT ON backup_pins WHEN EXISTS (
    SELECT 1 FROM gc_claims c WHERE c.storage_key=NEW.storage_key AND c.id=NEW.id)
BEGIN SELECT RAISE(ABORT, 'block claimed by garbage collection'); END;

-- The index row of a Block leaves only under a claim, and never while a
-- snapshot, lease, journal entry or pin still holds it.
CREATE TRIGGER gc_unindex BEFORE DELETE ON objects WHEN OLD.kind=1 AND (
    NOT EXISTS (SELECT 1 FROM gc_claims c WHERE c.storage_key=OLD.storage_key AND c.id=OLD.id)
    OR EXISTS (SELECT 1 FROM snapshot_objects s WHERE s.storage_key=OLD.storage_key AND s.id=OLD.id)
    OR EXISTS (SELECT 1 FROM leases l WHERE l.storage_key=OLD.storage_key AND l.id=OLD.id)
    OR EXISTS (SELECT 1 FROM block_intents i WHERE i.storage_key=OLD.storage_key AND i.id=OLD.id)
    OR EXISTS (SELECT 1 FROM backup_pins p WHERE p.storage_key=OLD.storage_key AND p.id=OLD.id))
BEGIN SELECT RAISE(ABORT, 'block index is held or unclaimed'); END;
