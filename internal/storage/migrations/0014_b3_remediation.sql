-- B3-R01 / B3-R04: historical custom endpoint windows (including deleted
-- targets and IPv4 A->B->A revision segments) and persistent player seat
-- bindings bound to stable device/port IDs.
CREATE TABLE custom_ping_endpoint_windows (
  workspace_id      TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
  target_id         TEXT NOT NULL CHECK (length(target_id) = 36),
  endpoint_revision INTEGER NOT NULL CHECK (endpoint_revision >= 1),
  window_seq        INTEGER NOT NULL CHECK (window_seq >= 1),
  kind              TEXT NOT NULL CHECK (kind IN ('ipv4', 'dns')),
  name              TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 96),
  grp               TEXT NOT NULL CHECK (grp IN ('Remote', 'Server', 'Other')),
  address           TEXT NOT NULL CHECK (length(address) BETWEEN 7 AND 253),
  started_at        REAL NOT NULL,
  ended_at          REAL,
  sample_not_before REAL,
  PRIMARY KEY (workspace_id, target_id, endpoint_revision, window_seq),
  CHECK (ended_at IS NULL OR ended_at >= started_at)
) STRICT;
CREATE INDEX custom_ping_endpoint_windows_range
  ON custom_ping_endpoint_windows (workspace_id, target_id, started_at, ended_at);

INSERT INTO custom_ping_endpoint_windows (
  workspace_id, target_id, endpoint_revision, window_seq, kind, name, grp, address, started_at, ended_at, sample_not_before
)
SELECT
  workspace_id,
  id,
  endpoint_revision,
  1,
  kind,
  name,
  grp,
  address,
  CASE
    WHEN endpoint_revision > 1 THEN max(coalesce(unixepoch(created_at, 'subsec'), 0.0), coalesce(unixepoch(updated_at, 'subsec'), 0.0))
    ELSE coalesce(unixepoch(created_at, 'subsec'), 0.0)
  END,
  CASE
    WHEN enabled = 0 THEN max(coalesce(unixepoch(created_at, 'subsec'), 0.0), coalesce(unixepoch(updated_at, 'subsec'), 0.0))
    ELSE NULL
  END,
  CASE
    WHEN endpoint_revision > 1 THEN max(coalesce(unixepoch(created_at, 'subsec'), 0.0), coalesce(unixepoch(updated_at, 'subsec'), 0.0))
    ELSE coalesce(unixepoch(created_at, 'subsec'), 0.0)
  END
FROM custom_ping_targets;

CREATE TABLE player_seat_bindings (
  workspace_id   TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
  team           INTEGER NOT NULL CHECK (team >= 1),
  seat           INTEGER NOT NULL CHECK (seat >= 1),
  network        TEXT NOT NULL CHECK (network IN ('wired', 'wireless')),
  device_id      TEXT NOT NULL DEFAULT '',
  port_id        TEXT NOT NULL DEFAULT '',
  port_name      TEXT NOT NULL DEFAULT '',
  mac            TEXT NOT NULL DEFAULT '',
  ip             TEXT NOT NULL,
  source         TEXT NOT NULL CHECK (source IN ('static', 'arp_fdb', 'wireless_scan')),
  evidence_level TEXT NOT NULL CHECK (evidence_level IN ('confirmed', 'suspected', 'unknown', 'declared', 'historical')),
  boot_epoch     TEXT NOT NULL DEFAULT '',
  bound_at       TEXT NOT NULL,
  valid_from     TEXT NOT NULL,
  valid_to       TEXT,
  PRIMARY KEY (workspace_id, team, seat, network, valid_from),
  CHECK (valid_to IS NULL OR valid_to >= valid_from)
) STRICT;
CREATE INDEX player_seat_bindings_active
  ON player_seat_bindings (workspace_id, valid_to, team, seat);
CREATE INDEX player_seat_bindings_port
  ON player_seat_bindings (workspace_id, device_id, port_id, valid_to);
