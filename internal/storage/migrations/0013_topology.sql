-- B3-6: backbone topology change log and checkpoints (DATA-MODEL: topology
-- is a change log plus periodic checkpoints; a replay takes the newest
-- checkpoint at or before the target time and applies the later changes of
-- the same sequence). Only structural facts are logged (nodes, edges and
-- their evidence validity); live status is an overlay of the current view.
CREATE TABLE topology_meta (
  workspace_id TEXT PRIMARY KEY REFERENCES workspaces (id) ON DELETE CASCADE,
  last_seq     INTEGER NOT NULL CHECK (last_seq >= 0)
) STRICT;

CREATE TABLE topology_changes (
  workspace_id TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
  seq          INTEGER NOT NULL CHECK (seq >= 1),
  at           TEXT NOT NULL,
  op           TEXT NOT NULL CHECK (op IN ('node_upsert', 'node_remove', 'edge_upsert', 'edge_remove')),
  object_id    TEXT NOT NULL CHECK (length(object_id) BETWEEN 1 AND 128),
  body         TEXT NOT NULL CHECK (length(body) <= 4096 AND json_valid(body)),
  PRIMARY KEY (workspace_id, seq)
) STRICT;
CREATE INDEX topology_changes_at ON topology_changes (workspace_id, at, seq);

CREATE TABLE topology_checkpoints (
  workspace_id TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
  seq          INTEGER NOT NULL CHECK (seq >= 0),
  at           TEXT NOT NULL,
  digest       TEXT NOT NULL CHECK (length(digest) = 64),
  body         TEXT NOT NULL CHECK (length(body) <= 8388608 AND json_valid(body)),
  PRIMARY KEY (workspace_id, seq)
) STRICT;
CREATE INDEX topology_checkpoints_at ON topology_checkpoints (workspace_id, at, seq);
