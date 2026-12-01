-- V2.0-A remediation (independent review F-01, F-03, F-05, F-08, F-09).
-- Upgrades an existing 0002 database in place without deleting history.

-- F-01: every change that can alter a snapshot bumps the Workspace state
-- revision in the same transaction. Snapshots record the revision they were
-- computed from, so an older computation can never be published over a newer
-- one.
CREATE TABLE workspace_state (
  workspace_id    TEXT NOT NULL PRIMARY KEY REFERENCES workspaces (id),
  revision        INTEGER NOT NULL CHECK (revision >= 0),
  review_overflow INTEGER NOT NULL DEFAULT 0 CHECK (review_overflow >= 0),
  updated_at      TEXT NOT NULL
) STRICT;
INSERT INTO workspace_state (workspace_id, revision, updated_at) SELECT id, 1, created_at FROM workspaces;
ALTER TABLE snapshots ADD COLUMN state_revision INTEGER NOT NULL DEFAULT 0;

-- F-09: last observation time and an append-only, bounded observation log.
ALTER TABLE devices ADD COLUMN last_seen_at TEXT;
UPDATE devices SET last_seen_at = updated_at;

CREATE TABLE device_observations (
  workspace_id       TEXT NOT NULL REFERENCES workspaces (id),
  seq                INTEGER NOT NULL CHECK (seq >= 1),
  observed_at        TEXT NOT NULL,
  received_at        TEXT NOT NULL,
  source             TEXT NOT NULL,
  management_address TEXT NOT NULL,
  device_id          TEXT,
  review_id          TEXT,
  disposition        TEXT NOT NULL CHECK (disposition IN ('created', 'attached', 'provisional_refresh', 'isolated', 'late')),
  continuity         TEXT NOT NULL CHECK (continuity IN ('strong', 'weak_consistent', 'none')),
  evidence           TEXT NOT NULL CHECK (json_valid(evidence)),
  interface_count    INTEGER NOT NULL CHECK (interface_count >= 0),
  PRIMARY KEY (workspace_id, seq),
  FOREIGN KEY (workspace_id, device_id) REFERENCES devices (workspace_id, id),
  CHECK ((disposition = 'isolated') = (device_id IS NULL))
) STRICT;
CREATE INDEX device_observations_device ON device_observations (workspace_id, device_id, seq);
CREATE INDEX device_observations_address ON device_observations (workspace_id, management_address, seq);
CREATE INDEX device_observations_time ON device_observations (workspace_id, received_at);

-- F-08: pending-confirmation lifecycle.
ALTER TABLE identity_reviews ADD COLUMN conflict_type TEXT NOT NULL DEFAULT 'legacy' CHECK (conflict_type IN (
  'legacy', 'multiple_strong_matches', 'same_kind_conflict', 'model_mismatch', 'device_in_conflict',
  'provisional_strong_claim', 'weak_only_match', 'vendor_conflict', 'duplicate_interface_name',
  'port_kind_conflict', 'link_local_unresolved', 'link_remote_unresolved', 'link_same_port', 'migration_collision'));
ALTER TABLE identity_reviews ADD COLUMN evidence_key TEXT NOT NULL DEFAULT '';
ALTER TABLE identity_reviews ADD COLUMN first_seen TEXT;
ALTER TABLE identity_reviews ADD COLUMN last_seen TEXT;
ALTER TABLE identity_reviews ADD COLUMN occurrences INTEGER NOT NULL DEFAULT 1 CHECK (occurrences >= 1);
ALTER TABLE identity_reviews ADD COLUMN resolution TEXT CHECK (resolution IS NULL OR resolution IN (
  'confirmed_same', 'confirmed_replacement', 'kept_separate', 'evidence_rejected', 'superseded'));
ALTER TABLE identity_reviews ADD COLUMN resolved_by TEXT;
ALTER TABLE identity_reviews ADD COLUMN resolved_at TEXT;
ALTER TABLE identity_reviews ADD COLUMN resolution_audit_seq INTEGER;
UPDATE identity_reviews SET first_seen = created_at, last_seen = created_at, evidence_key = 'legacy:' || id;
CREATE UNIQUE INDEX identity_reviews_pending_key
  ON identity_reviews (workspace_id, subject, evidence_key) WHERE state = 'pending';
CREATE INDEX identity_reviews_state ON identity_reviews (workspace_id, state, last_seen);

CREATE TRIGGER identity_reviews_insert_consistent BEFORE INSERT ON identity_reviews
WHEN (NEW.state = 'resolved') <> (NEW.resolution IS NOT NULL AND NEW.resolved_by IS NOT NULL AND NEW.resolved_at IS NOT NULL)
BEGIN SELECT RAISE(ABORT, 'review resolution fields must match its state'); END;
CREATE TRIGGER identity_reviews_update_consistent BEFORE UPDATE ON identity_reviews
WHEN (NEW.state = 'resolved') <> (NEW.resolution IS NOT NULL AND NEW.resolved_by IS NOT NULL AND NEW.resolved_at IS NOT NULL)
BEGIN SELECT RAISE(ABORT, 'review resolution fields must match its state'); END;
CREATE TRIGGER identity_reviews_resolved_final BEFORE UPDATE ON identity_reviews
WHEN OLD.state = 'resolved'
BEGIN SELECT RAISE(ABORT, 'resolved identity reviews are final'); END;

-- F-03: bounded audit retention. Rows may only be pruned below a recorded
-- anchor that keeps the hash of the last pruned row, so the remaining chain
-- still verifies from the anchor.
CREATE TABLE audit_anchors (
  through_seq INTEGER NOT NULL PRIMARY KEY,
  entry_hash  TEXT NOT NULL,
  pruned_rows INTEGER NOT NULL CHECK (pruned_rows >= 1),
  reason      TEXT NOT NULL,
  created_at  TEXT NOT NULL
) STRICT;
CREATE TRIGGER audit_anchors_no_update BEFORE UPDATE ON audit_anchors
BEGIN SELECT RAISE(ABORT, 'audit_anchors is append-only'); END;
CREATE TRIGGER audit_anchors_no_delete BEFORE DELETE ON audit_anchors
BEGIN SELECT RAISE(ABORT, 'audit_anchors is append-only'); END;
DROP TRIGGER audit_log_no_delete;
CREATE TRIGGER audit_log_no_delete BEFORE DELETE ON audit_log
WHEN OLD.seq > (SELECT ifnull(max(through_seq), 0) FROM audit_anchors)
BEGIN SELECT RAISE(ABORT, 'audit_log rows can only be pruned below a recorded anchor'); END;

-- F-05: normalise free-text vendor scopes of existing strong serial evidence.
-- Unknown vendors are no longer identity; collisions are never merged.
CREATE TEMP TABLE vendor_alias (alias TEXT PRIMARY KEY, canonical TEXT NOT NULL);
INSERT INTO vendor_alias (alias, canonical) VALUES
  ('cisco', 'cisco'), ('cisco systems', 'cisco'), ('cisco systems, inc.', 'cisco'), ('cisco systems inc', 'cisco'),
  ('cisco systems inc.', 'cisco'), ('ciscosystems', 'cisco'),
  ('hillstone', 'hillstone'), ('hillstone networks', 'hillstone'), ('hillstone networks inc.', 'hillstone'),
  ('ubiquiti', 'ubiquiti'), ('ubiquiti inc.', 'ubiquiti'), ('ubiquiti networks', 'ubiquiti'), ('ubnt', 'ubiquiti'),
  ('huawei', 'huawei'), ('huawei technologies', 'huawei'), ('huawei technologies co., ltd.', 'huawei'),
  ('h3c', 'h3c'), ('new h3c technologies', 'h3c'),
  ('juniper', 'juniper'), ('juniper networks', 'juniper'), ('juniper networks, inc.', 'juniper'),
  ('aruba', 'aruba'), ('aruba networks', 'aruba'), ('hpe', 'hpe'), ('hewlett packard enterprise', 'hpe'),
  ('ruijie', 'ruijie'), ('ruijie networks', 'ruijie'), ('fortinet', 'fortinet'), ('palo alto networks', 'paloalto'),
  ('mikrotik', 'mikrotik'), ('tp-link', 'tplink'), ('dell', 'dell');

CREATE TEMP TABLE serial_norm AS
SELECT e.rowid AS rid, e.workspace_id, e.device_id, e.value, e.scope,
       (SELECT canonical FROM vendor_alias WHERE alias = lower(trim(e.scope))) AS canonical
FROM device_evidence e
WHERE e.kind = 'serial' AND e.confidence = 'strong' AND e.valid_to IS NULL;

-- Unknown vendor scope: keep the row as weak history only.
UPDATE device_evidence SET confidence = 'weak'
WHERE rowid IN (SELECT rid FROM serial_norm WHERE canonical IS NULL);

-- Collisions: the same canonical serial held by different devices.
CREATE TEMP TABLE serial_collision AS
SELECT workspace_id, canonical, value FROM serial_norm WHERE canonical IS NOT NULL
GROUP BY workspace_id, canonical, value HAVING count(DISTINCT device_id) > 1;

INSERT INTO identity_reviews (workspace_id, id, subject, reason, candidates, observation, state, created_at,
                              conflict_type, evidence_key, first_seen, last_seen)
SELECT c.workspace_id, 'rev_mig_' || lower(hex(randomblob(12))), 'device',
       'migration: one serial held by several devices after vendor normalisation',
       (SELECT json_group_array(DISTINCT n.device_id) FROM serial_norm n
         WHERE n.workspace_id = c.workspace_id AND n.canonical = c.canonical AND n.value = c.value),
       json_object('serial_scope', c.canonical), 'pending', strftime('%Y-%m-%dT%H:%M:%fZ', 'now'),
       'migration_collision', 'migration:' || c.canonical || ':' || c.value,
       strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
FROM serial_collision c;

UPDATE devices SET identity_state = 'conflict'
WHERE EXISTS (SELECT 1 FROM serial_norm n JOIN serial_collision c
                ON c.workspace_id = n.workspace_id AND c.canonical = n.canonical AND c.value = n.value
              WHERE n.workspace_id = devices.workspace_id AND n.device_id = devices.id);

-- A device holding two different active serials (possible with free-text
-- scopes) is a conflict too.
UPDATE devices SET identity_state = 'conflict'
WHERE (SELECT count(DISTINCT value) FROM serial_norm n
       WHERE n.workspace_id = devices.workspace_id AND n.device_id = devices.id AND n.canonical IS NOT NULL) > 1;

-- Same device, same canonical serial in several spellings: keep the oldest row.
UPDATE device_evidence SET valid_to = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE rowid IN (
  SELECT n.rid FROM serial_norm n
  WHERE n.canonical IS NOT NULL
    AND NOT EXISTS (SELECT 1 FROM serial_collision c WHERE c.workspace_id = n.workspace_id AND c.canonical = n.canonical AND c.value = n.value)
    AND n.rid <> (SELECT min(m.rid) FROM serial_norm m
                  WHERE m.workspace_id = n.workspace_id AND m.device_id = n.device_id AND m.canonical = n.canonical AND m.value = n.value));

-- Non-colliding rows take the canonical scope.
UPDATE device_evidence
SET scope = (SELECT canonical FROM serial_norm WHERE rid = device_evidence.rowid)
WHERE rowid IN (
  SELECT n.rid FROM serial_norm n
  WHERE n.canonical IS NOT NULL AND n.canonical <> n.scope
    AND NOT EXISTS (SELECT 1 FROM serial_collision c WHERE c.workspace_id = n.workspace_id AND c.canonical = n.canonical AND c.value = n.value))
  AND valid_to IS NULL;

-- Devices left without any strong evidence are provisional again.
UPDATE devices SET identity_state = 'provisional'
WHERE identity_state = 'verified'
  AND NOT EXISTS (SELECT 1 FROM device_evidence e WHERE e.workspace_id = devices.workspace_id AND e.device_id = devices.id
                  AND e.confidence = 'strong' AND e.valid_to IS NULL);

DROP TABLE serial_collision;
DROP TABLE serial_norm;
DROP TABLE vendor_alias;
