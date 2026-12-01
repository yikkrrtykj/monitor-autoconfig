-- V2.0-B0: collection entry readiness.
--
-- B0-1 identity review workflow: identity_reviews gains a revision (every
-- new occurrence changes the evidence a decision is based on) and the
-- stack/component conflict kinds; decisions are kept append-only in
-- identity_decisions with their idempotency key.
-- B0-3 stack and module identity: device_components and port_components.
-- B0-5 role revocation: principals.authz_version.
-- B0-6 observation intake: fingerprint, quality and collector on the
-- observation log.
--
-- identity_reviews is rebuilt because its conflict_type CHECK cannot be
-- altered in place. Every row is copied unchanged (revision 1), then the
-- indexes and lifecycle triggers of 0003/0005 are recreated identically.
CREATE TABLE identity_reviews_b0 (
  workspace_id         TEXT NOT NULL REFERENCES workspaces (id),
  id                   TEXT NOT NULL,
  subject              TEXT NOT NULL CHECK (subject IN ('device', 'port', 'link')),
  reason               TEXT NOT NULL,
  candidates           TEXT NOT NULL CHECK (json_valid(candidates)),
  observation          TEXT NOT NULL CHECK (json_valid(observation)),
  state                TEXT NOT NULL CHECK (state IN ('pending', 'resolved')),
  created_at           TEXT NOT NULL,
  conflict_type        TEXT NOT NULL DEFAULT 'legacy' CHECK (conflict_type IN (
    'legacy', 'multiple_strong_matches', 'same_kind_conflict', 'model_mismatch', 'device_in_conflict',
    'provisional_strong_claim', 'weak_only_match', 'vendor_conflict', 'duplicate_interface_name',
    'port_kind_conflict', 'link_local_unresolved', 'link_remote_unresolved', 'link_same_port', 'migration_collision',
    'stack_member_conflict', 'stack_continuity_unproven', 'component_conflict', 'component_evidence_missing')),
  evidence_key         TEXT NOT NULL DEFAULT '',
  first_seen           TEXT,
  last_seen            TEXT,
  occurrences          INTEGER NOT NULL DEFAULT 1 CHECK (occurrences >= 1),
  resolution           TEXT CHECK (resolution IS NULL OR resolution IN (
    'confirmed_same', 'confirmed_replacement', 'kept_separate', 'evidence_rejected', 'superseded')),
  resolved_by          TEXT,
  resolved_at          TEXT,
  resolution_audit_seq INTEGER,
  revision             INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
  PRIMARY KEY (workspace_id, id)
) STRICT;
INSERT INTO identity_reviews_b0 (workspace_id, id, subject, reason, candidates, observation, state, created_at, conflict_type,
  evidence_key, first_seen, last_seen, occurrences, resolution, resolved_by, resolved_at, resolution_audit_seq, revision)
SELECT workspace_id, id, subject, reason, candidates, observation, state, created_at, conflict_type,
  evidence_key, first_seen, last_seen, occurrences, resolution, resolved_by, resolved_at, resolution_audit_seq, 1
FROM identity_reviews;
DROP TABLE identity_reviews;
ALTER TABLE identity_reviews_b0 RENAME TO identity_reviews;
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

-- B0-1: one row per applied decision; the idempotency key is unique per
-- Workspace, so a repeated request returns the recorded result instead of
-- running again. Append-only.
CREATE TABLE identity_decisions (
  workspace_id     TEXT NOT NULL REFERENCES workspaces (id),
  id               TEXT NOT NULL,
  review_id        TEXT NOT NULL,
  request_key      TEXT NOT NULL CHECK (length(request_key) BETWEEN 8 AND 128),
  request_hash     TEXT NOT NULL,
  actor            TEXT NOT NULL,
  decision         TEXT NOT NULL CHECK (decision IN ('confirmed_same', 'confirmed_replacement', 'kept_separate', 'evidence_rejected')),
  target_device_id TEXT,
  review_revision  INTEGER NOT NULL,
  result           TEXT NOT NULL CHECK (json_valid(result)),
  audit_seq        INTEGER NOT NULL,
  decided_at       TEXT NOT NULL,
  PRIMARY KEY (workspace_id, id),
  UNIQUE (workspace_id, request_key),
  UNIQUE (workspace_id, review_id),
  FOREIGN KEY (workspace_id, review_id) REFERENCES identity_reviews (workspace_id, id)
) STRICT;
CREATE TRIGGER identity_decisions_no_update BEFORE UPDATE ON identity_decisions
BEGIN SELECT RAISE(ABORT, 'identity_decisions is append-only'); END;
CREATE TRIGGER identity_decisions_no_delete BEFORE DELETE ON identity_decisions
BEGIN SELECT RAISE(ABORT, 'identity_decisions is append-only'); END;

-- B0-3: stack members and modules of a device, each with a validity window.
-- slot is the position as reported (stack member number, module bay path);
-- serial is '' when the source did not report a usable serial. An active
-- serial belongs to one component of one device only.
CREATE TABLE device_components (
  workspace_id TEXT NOT NULL,
  device_id    TEXT NOT NULL,
  class        TEXT NOT NULL CHECK (class IN ('stack_member', 'module')),
  slot         TEXT NOT NULL CHECK (length(slot) BETWEEN 1 AND 64),
  scope        TEXT NOT NULL,
  serial       TEXT NOT NULL CHECK (length(serial) <= 64),
  model        TEXT NOT NULL DEFAULT '' CHECK (length(model) <= 64),
  role         TEXT NOT NULL DEFAULT '' CHECK (role IN ('', 'active', 'standby', 'member')),
  source       TEXT NOT NULL,
  valid_from   TEXT NOT NULL,
  valid_to     TEXT,
  PRIMARY KEY (workspace_id, device_id, class, slot, valid_from),
  FOREIGN KEY (workspace_id, device_id) REFERENCES devices (workspace_id, id),
  CHECK (valid_to IS NULL OR valid_to >= valid_from)
) STRICT;
CREATE UNIQUE INDEX device_components_active_slot
  ON device_components (workspace_id, device_id, class, slot) WHERE valid_to IS NULL;
CREATE UNIQUE INDEX device_components_active_serial
  ON device_components (workspace_id, scope, serial) WHERE valid_to IS NULL AND serial <> '' AND scope <> 'unscoped';
CREATE INDEX device_components_serial ON device_components (workspace_id, scope, serial, class);

-- B0-3: the physical component a stable port was observed on. A port's
-- history is never carried over to different hardware.
CREATE TABLE port_components (
  workspace_id TEXT NOT NULL,
  port_id      TEXT NOT NULL,
  class        TEXT NOT NULL CHECK (class IN ('stack_member', 'module')),
  slot         TEXT NOT NULL,
  scope        TEXT NOT NULL,
  serial       TEXT NOT NULL,
  valid_from   TEXT NOT NULL,
  valid_to     TEXT,
  PRIMARY KEY (workspace_id, port_id, valid_from),
  FOREIGN KEY (workspace_id, port_id) REFERENCES ports (workspace_id, id),
  CHECK (valid_to IS NULL OR valid_to >= valid_from)
) STRICT;
CREATE UNIQUE INDEX port_components_active ON port_components (workspace_id, port_id) WHERE valid_to IS NULL;

-- B0-5: every change of a principal's rights (grant, revoke, disable)
-- increments its authorisation version in the same transaction.
ALTER TABLE principals ADD COLUMN authz_version INTEGER NOT NULL DEFAULT 1 CHECK (authz_version >= 1);

-- B0-6: intake metadata. fingerprint is the SHA-256 of the canonical
-- observation (duplicate deliveries are recognised, not applied twice);
-- earlier rows keep '' (unknown).
ALTER TABLE device_observations ADD COLUMN fingerprint TEXT NOT NULL DEFAULT '';
ALTER TABLE device_observations ADD COLUMN collector TEXT NOT NULL DEFAULT '';
ALTER TABLE device_observations ADD COLUMN quality TEXT NOT NULL DEFAULT 'unspecified'
  CHECK (quality IN ('unspecified', 'complete', 'partial', 'timeout', 'error'));
CREATE INDEX device_observations_fingerprint
  ON device_observations (workspace_id, fingerprint) WHERE fingerprint <> '';
