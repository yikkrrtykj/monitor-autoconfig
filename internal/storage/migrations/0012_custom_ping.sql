-- B3-2: custom Ping targets (V1 platform_api/custom_ping_store.py) and the
-- runtime state of their DNS resolution. Resolution history (one window per
-- generation, never crossing generations) stays in dns_targets /
-- dns_generations (0002), which are not cascaded from the target: deleting
-- or disabling a target withdraws it from the current view but keeps its
-- history (current revocation and history retention are separate).
CREATE TABLE custom_ping_targets (
  workspace_id      TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
  id                TEXT NOT NULL CHECK (length(id) = 36),
  name              TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 96),
  grp               TEXT NOT NULL CHECK (grp IN ('Remote', 'Server', 'Other')),
  kind              TEXT NOT NULL CHECK (kind IN ('ipv4', 'dns')),
  address           TEXT NOT NULL CHECK (length(address) BETWEEN 7 AND 253),
  private_cidrs     TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(private_cidrs) AND json_type(private_cidrs) = 'array'),
  enabled           INTEGER NOT NULL CHECK (enabled IN (0, 1)),
  revision          INTEGER NOT NULL CHECK (revision >= 1),
  endpoint_revision INTEGER NOT NULL CHECK (endpoint_revision >= 1 AND endpoint_revision <= revision),
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL,
  PRIMARY KEY (workspace_id, id)
) STRICT;
CREATE UNIQUE INDEX custom_ping_identity ON custom_ping_targets (workspace_id, kind, address);

-- Monotonic per-Workspace manifest revision (V1 manifest revision) and the
-- highest resolution generation ever issued: pruning history never lets a
-- generation number be issued twice (no ABA across retention).
CREATE TABLE custom_ping_meta (
  workspace_id    TEXT PRIMARY KEY REFERENCES workspaces (id) ON DELETE CASCADE,
  revision        INTEGER NOT NULL CHECK (revision >= 0),
  last_generation INTEGER NOT NULL DEFAULT 0 CHECK (last_generation >= 0)
) STRICT;

-- The last committed resolution of a DNS target (V1 custom-ping-dns.json
-- rows). A row is valid only for the endpoint (address, endpoint_revision)
-- it was resolved for; DNS_OK is current only while this process holds the
-- matching lease (a restart never revives an answer it did not verify).
CREATE TABLE custom_ping_dns_state (
  workspace_id      TEXT NOT NULL,
  target_id         TEXT NOT NULL,
  address           TEXT NOT NULL,
  endpoint_revision INTEGER NOT NULL CHECK (endpoint_revision >= 1),
  status            TEXT NOT NULL CHECK (status IN ('DNS_OK', 'DNS_ERROR', 'DNS_POLICY_BLOCKED', 'DNS_STALE')),
  error             TEXT NOT NULL,
  ips               TEXT NOT NULL CHECK (json_valid(ips) AND json_type(ips) = 'array' AND json_array_length(ips) <= 64),
  ip                TEXT,
  expires_at        TEXT NOT NULL,
  resolved_at       TEXT,
  next_refresh_at   TEXT NOT NULL,
  failures          INTEGER NOT NULL CHECK (failures BETWEEN 0 AND 4),
  generation        INTEGER NOT NULL CHECK (generation >= 0),
  activated_at      TEXT,
  PRIMARY KEY (workspace_id, target_id),
  FOREIGN KEY (workspace_id, target_id) REFERENCES custom_ping_targets (workspace_id, id) ON DELETE CASCADE
) STRICT;

CREATE INDEX dns_generations_target ON dns_generations (workspace_id, target_id, generation);
