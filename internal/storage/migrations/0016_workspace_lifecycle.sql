-- V2.0-C C1: Workspace lifecycle. The immutable Workspace ID, its name,
-- the active config revision (workspaces.config_revision) and the
-- lifecycle generation are separate values. workspaces.status/mode stay
-- the runtime gate ('active' only while the lifecycle state is active) so
-- every existing activity check keeps working; this table holds the
-- lifecycle state, its generation and the descriptive metadata.
CREATE TABLE workspace_lifecycle (
  workspace_id TEXT NOT NULL PRIMARY KEY REFERENCES workspaces (id) ON DELETE CASCADE,
  state        TEXT NOT NULL CHECK (state IN ('active', 'disabled', 'archived', 'template', 'deleted')),
  -- Incremented on every state transition (ABA: active -> disabled ->
  -- active ends at a different generation than it started).
  generation   INTEGER NOT NULL CHECK (generation >= 1),
  description  TEXT NOT NULL DEFAULT '' CHECK (length(description) <= 1024),
  metadata     TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(metadata) AND length(metadata) <= 8192),
  -- The template a Workspace was created from (no inheritance of history,
  -- windows, samples or credentials).
  template_of  TEXT,
  updated_at   TEXT NOT NULL,
  updated_by   TEXT NOT NULL
) STRICT;

-- Append-only lifecycle history (never deleted with the state).
CREATE TABLE workspace_lifecycle_events (
  workspace_id TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
  seq          INTEGER NOT NULL CHECK (seq >= 1),
  from_state   TEXT NOT NULL,
  to_state     TEXT NOT NULL,
  generation   INTEGER NOT NULL,
  reason       TEXT NOT NULL DEFAULT '' CHECK (length(reason) <= 512),
  actor        TEXT NOT NULL,
  audit_seq    INTEGER,
  at           TEXT NOT NULL,
  PRIMARY KEY (workspace_id, seq)
) STRICT;
CREATE TRIGGER workspace_lifecycle_events_immutable BEFORE UPDATE ON workspace_lifecycle_events
BEGIN SELECT RAISE(ABORT, 'workspace lifecycle events are append-only'); END;

-- Existing Workspaces: active/inactive map to active/disabled, archived
-- and template modes keep their meaning; importing Workspaces stay
-- disabled until an apply activates them.
INSERT INTO workspace_lifecycle (workspace_id, state, generation, updated_at, updated_by)
SELECT id,
  CASE
    WHEN mode = 'template' THEN 'template'
    WHEN mode = 'archived' THEN 'archived'
    WHEN status = 'active' THEN 'active'
    ELSE 'disabled'
  END,
  1, created_at, 'migration-0016'
FROM workspaces;

-- Per-principal UI preferences (C11): the language a user chose. Not a
-- device-local setting; the big screen language belongs to the Workspace
-- big screen configuration, never to an operator.
CREATE TABLE principal_preferences (
  principal_id TEXT NOT NULL PRIMARY KEY REFERENCES principals (id) ON DELETE CASCADE,
  language     TEXT CHECK (language IS NULL OR language IN ('zh-CN', 'en-US')),
  -- The Workspace the user last selected (re-authorised on every use).
  current_workspace TEXT CHECK (current_workspace IS NULL OR length(current_workspace) BETWEEN 1 AND 64),
  updated_at   TEXT NOT NULL
) STRICT;

-- Every Workspace has a lifecycle row from the moment it exists, whatever
-- path inserted it.
CREATE TRIGGER workspaces_lifecycle_init AFTER INSERT ON workspaces
BEGIN
  INSERT INTO workspace_lifecycle (workspace_id, state, generation, updated_at, updated_by)
  VALUES (NEW.id,
    CASE
      WHEN NEW.mode = 'template' THEN 'template'
      WHEN NEW.mode = 'archived' THEN 'archived'
      WHEN NEW.status = 'active' THEN 'active'
      ELSE 'disabled'
    END,
    1, NEW.created_at, 'insert')
  ON CONFLICT (workspace_id) DO NOTHING;
END;

-- The runtime gate (workspaces.status = 'active') can only be active while
-- the lifecycle state is active.
CREATE TRIGGER workspaces_status_follows_lifecycle BEFORE UPDATE OF status ON workspaces
WHEN NEW.status = 'active' AND EXISTS (
  SELECT 1 FROM workspace_lifecycle WHERE workspace_id = NEW.id AND state <> 'active')
BEGIN SELECT RAISE(ABORT, 'workspace lifecycle is not active'); END;
