-- V2.0-C C3/C4: configuration drafts, pre-flight results, apply
-- operations and the runtime applied revision per module. Revisions stay in
-- workspace_config (append-only, monotonic); restoring an old configuration
-- creates a new revision.

-- One editable draft per Workspace and user; its body is the candidate
-- aggregate with secrets already sealed (never plaintext).
CREATE TABLE config_drafts (
  workspace_id  TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
  id            TEXT NOT NULL CHECK (length(id) BETWEEN 8 AND 64),
  owner         TEXT NOT NULL,
  base_revision INTEGER NOT NULL CHECK (base_revision >= 1),
  body          TEXT NOT NULL CHECK (json_valid(body) AND length(body) <= 1048576),
  digest        TEXT NOT NULL CHECK (length(digest) = 64),
  version       INTEGER NOT NULL CHECK (version >= 1),
  created_at    TEXT NOT NULL,
  updated_at    TEXT NOT NULL,
  PRIMARY KEY (workspace_id, id)
) STRICT;
CREATE INDEX config_drafts_owner ON config_drafts (workspace_id, owner);

-- Pre-flight results bound to the candidate digest, the base revision, the
-- lifecycle generation, the evidence digest and an expiry.
CREATE TABLE config_preflights (
  workspace_id     TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
  id               TEXT NOT NULL CHECK (length(id) BETWEEN 8 AND 64),
  draft_id         TEXT NOT NULL,
  candidate_digest TEXT NOT NULL CHECK (length(candidate_digest) = 64),
  base_revision    INTEGER NOT NULL,
  generation       INTEGER NOT NULL,
  evidence_digest  TEXT NOT NULL,
  ok               INTEGER NOT NULL CHECK (ok IN (0, 1)),
  result           TEXT NOT NULL CHECK (json_valid(result)),
  created_by       TEXT NOT NULL,
  created_at       TEXT NOT NULL,
  expires_at       TEXT NOT NULL,
  PRIMARY KEY (workspace_id, id)
) STRICT;

-- Apply / recovery operations: a persisted intent and its state machine
-- (Pending / Applying / Applied / Failed / Recovering / Recovered /
-- RecoveryFailed). Steps record what was actually achieved per module:
-- persisted, runtime_loaded, published, sampled, verified.
CREATE TABLE config_operations (
  workspace_id    TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
  id              TEXT NOT NULL CHECK (length(id) BETWEEN 8 AND 64),
  request_key     TEXT NOT NULL CHECK (length(request_key) BETWEEN 8 AND 128),
  request_digest  TEXT NOT NULL,
  kind            TEXT NOT NULL CHECK (kind IN ('apply', 'recovery', 'restore')),
  parent_id       TEXT,
  from_revision   INTEGER NOT NULL,
  to_revision     INTEGER NOT NULL,
  generation      INTEGER NOT NULL,
  modules         TEXT NOT NULL CHECK (json_valid(modules)),
  state           TEXT NOT NULL CHECK (state IN ('pending', 'applying', 'applied', 'failed', 'recovering', 'recovered', 'recovery_failed')),
  steps           TEXT NOT NULL CHECK (json_valid(steps)),
  attempts        INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  rechecks        INTEGER NOT NULL DEFAULT 0 CHECK (rechecks >= 0),
  next_check_at   TEXT,
  deadline_at     TEXT NOT NULL,
  error_reason    TEXT,
  actor           TEXT NOT NULL,
  audit_seq       INTEGER,
  created_at      TEXT NOT NULL,
  updated_at      TEXT NOT NULL,
  PRIMARY KEY (workspace_id, id),
  UNIQUE (workspace_id, request_key)
) STRICT;
-- At most one unfinished operation per Workspace.
CREATE UNIQUE INDEX config_operations_inflight ON config_operations (workspace_id)
  WHERE state IN ('pending', 'applying', 'recovering');
CREATE INDEX config_operations_due ON config_operations (state, next_check_at);

-- The revision each runtime module verified for a Workspace (Runtime
-- Applied Revision), separate from the active config revision.
CREATE TABLE config_runtime_state (
  workspace_id     TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
  module           TEXT NOT NULL,
  applied_revision INTEGER NOT NULL,
  generation       INTEGER NOT NULL,
  verified_at      TEXT NOT NULL,
  operation_id     TEXT NOT NULL,
  PRIMARY KEY (workspace_id, module)
) STRICT;
