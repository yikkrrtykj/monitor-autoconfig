-- B0-R11: one ifIndex reported by several interfaces of one walk is
-- ambiguous evidence (duplicate_if_index review). identity_reviews is
-- rebuilt as in 0007 (every row copied unchanged, revision kept) because
-- its conflict_type CHECK cannot be altered in place; identity_decisions
-- references it by (workspace_id, id), so it is set aside first (copied,
-- dropped; DROP TABLE fires no trigger) and recreated identically with
-- every row afterwards: no parent row is ever missing for a child.
CREATE TEMP TABLE identity_decisions_keep AS SELECT * FROM identity_decisions;
DROP TABLE identity_decisions;
CREATE TABLE identity_reviews_b0r (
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
    'stack_member_conflict', 'stack_continuity_unproven', 'component_conflict', 'component_evidence_missing',
    'duplicate_if_index')),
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
INSERT INTO identity_reviews_b0r (workspace_id, id, subject, reason, candidates, observation, state, created_at, conflict_type,
  evidence_key, first_seen, last_seen, occurrences, resolution, resolved_by, resolved_at, resolution_audit_seq, revision)
SELECT workspace_id, id, subject, reason, candidates, observation, state, created_at, conflict_type,
  evidence_key, first_seen, last_seen, occurrences, resolution, resolved_by, resolved_at, resolution_audit_seq, revision
FROM identity_reviews;
DROP TABLE identity_reviews;
ALTER TABLE identity_reviews_b0r RENAME TO identity_reviews;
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
INSERT INTO identity_decisions (workspace_id, id, review_id, request_key, request_hash, actor, decision, target_device_id,
  review_revision, result, audit_seq, decided_at)
SELECT workspace_id, id, review_id, request_key, request_hash, actor, decision, target_device_id,
  review_revision, result, audit_seq, decided_at FROM identity_decisions_keep;
DROP TABLE identity_decisions_keep;
