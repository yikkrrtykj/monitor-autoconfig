-- V2.0-E E4: register of single-Workspace archives. A row records where an
-- archive was written, the lifecycle generation it captured and the result
-- of its verification and isolated restore drill. Rows are kept when a
-- Workspace is tombstoned (no cascade): they are the evidence that history
-- was archived before any cleanup decision.
CREATE TABLE workspace_archives (
  id                   TEXT PRIMARY KEY CHECK (length(id) BETWEEN 8 AND 64),
  workspace_id         TEXT NOT NULL,
  path                 TEXT NOT NULL CHECK (length(path) BETWEEN 1 AND 4096),
  lifecycle_generation INTEGER NOT NULL CHECK (lifecycle_generation >= 1),
  lifecycle_state      TEXT NOT NULL,
  completeness         TEXT NOT NULL DEFAULT 'partial' CHECK (completeness IN ('complete', 'partial')),
  metrics_included     INTEGER NOT NULL DEFAULT 0 CHECK (metrics_included IN (0, 1)),
  manifest_sha256      TEXT NOT NULL CHECK (length(manifest_sha256) = 64),
  rows                 INTEGER NOT NULL CHECK (rows >= 0),
  created_at           TEXT NOT NULL,
  created_by           TEXT NOT NULL,
  verified_at          TEXT,
  drill_at             TEXT,
  drill_outcome        TEXT CHECK (drill_outcome IS NULL OR drill_outcome IN ('passed', 'failed'))
) STRICT;
CREATE INDEX workspace_archives_ws ON workspace_archives (workspace_id, created_at);
