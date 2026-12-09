-- V2.0-E E6: V1 incident history imported read-only from the V1 incident
-- store. Kept apart from V2 alert events (never merged into alert_events or
-- their statistics). A row is one version of one V1 incident: a re-import
-- of an unchanged incident is a no-op, a changed incident adds a version
-- and never overwrites the earlier one.
CREATE TABLE v1_incidents (
  workspace_id  TEXT NOT NULL REFERENCES workspaces (id),
  v1_id         INTEGER NOT NULL CHECK (v1_id >= 0),
  item_sha256   TEXT NOT NULL CHECK (length(item_sha256) = 64),
  title         TEXT NOT NULL CHECK (length(title) <= 1024),
  severity      TEXT NOT NULL CHECK (length(severity) <= 64),
  status        TEXT NOT NULL CHECK (length(status) <= 64),
  started_at    TEXT,
  recovered_at  TEXT,
  body          TEXT NOT NULL CHECK (json_valid(body) AND length(body) <= 65536),
  events        INTEGER NOT NULL CHECK (events >= 0),
  source_sha256 TEXT NOT NULL CHECK (length(source_sha256) = 64),
  imported_at   TEXT NOT NULL,
  imported_by   TEXT NOT NULL,
  PRIMARY KEY (workspace_id, v1_id, item_sha256)
) STRICT;
CREATE INDEX v1_incidents_started ON v1_incidents (workspace_id, started_at);

CREATE TRIGGER v1_incidents_immutable BEFORE UPDATE ON v1_incidents
BEGIN
  SELECT RAISE(ABORT, 'v1 incidents are immutable');
END;
