-- V1 read-only import bookkeeping and DNS probe generation history.

CREATE TABLE import_runs (
  workspace_id TEXT NOT NULL REFERENCES workspaces (id),
  id           TEXT NOT NULL,
  source       TEXT NOT NULL CHECK (source IN ('v1')),
  inputs       TEXT NOT NULL CHECK (json_valid(inputs)),  -- input name -> sha256 and size
  report       TEXT NOT NULL CHECK (json_valid(report)),
  created_at   TEXT NOT NULL,
  PRIMARY KEY (workspace_id, id)
) STRICT;

-- A custom DNS probe target keeps one stable id; each resolved address is a
-- generation with its own window so history never crosses generations.
CREATE TABLE dns_targets (
  workspace_id       TEXT NOT NULL REFERENCES workspaces (id),
  id                 TEXT NOT NULL,
  address            TEXT NOT NULL,
  current_generation INTEGER,
  PRIMARY KEY (workspace_id, id)
) STRICT;

CREATE TABLE dns_generations (
  workspace_id      TEXT NOT NULL,
  target_id         TEXT NOT NULL,
  generation        INTEGER NOT NULL CHECK (generation >= 1),
  ip                TEXT NOT NULL,
  started_at        REAL NOT NULL,
  ended_at          REAL,
  sample_not_before REAL,
  PRIMARY KEY (workspace_id, target_id, generation),
  FOREIGN KEY (workspace_id, target_id) REFERENCES dns_targets (workspace_id, id),
  CHECK (ended_at IS NULL OR ended_at >= started_at)
) STRICT;
CREATE UNIQUE INDEX dns_generation_unique ON dns_generations (workspace_id, generation);
