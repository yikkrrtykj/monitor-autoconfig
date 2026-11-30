-- V2.0-A core schema. Every business entity is partitioned by workspace_id and
-- every cross-entity foreign key includes workspace_id (DATA-MODEL.md).
-- Times are RFC 3339 UTC text. Validity windows use valid_from / valid_to
-- (NULL = still valid).

CREATE TABLE workspaces (
  id              TEXT NOT NULL PRIMARY KEY CHECK (length(id) BETWEEN 1 AND 64),
  name            TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 128),
  mode            TEXT NOT NULL CHECK (mode IN ('live', 'archived', 'template')),
  status          TEXT NOT NULL CHECK (status IN ('active', 'inactive', 'importing')),
  config_revision INTEGER NOT NULL DEFAULT 0 CHECK (config_revision >= 0),
  created_at      TEXT NOT NULL
) STRICT;

CREATE TABLE workspace_config (
  workspace_id   TEXT NOT NULL REFERENCES workspaces (id),
  revision       INTEGER NOT NULL CHECK (revision >= 1),
  schema_version INTEGER NOT NULL CHECK (schema_version >= 1),
  body           TEXT NOT NULL CHECK (json_valid(body)),
  source         TEXT NOT NULL,
  actor          TEXT NOT NULL,
  created_at     TEXT NOT NULL,
  PRIMARY KEY (workspace_id, revision)
) STRICT;

CREATE TABLE devices (
  workspace_id   TEXT NOT NULL REFERENCES workspaces (id),
  id             TEXT NOT NULL,
  kind           TEXT NOT NULL CHECK (kind IN ('switch', 'router', 'firewall', 'server', 'ap', 'unknown')),
  role           TEXT NOT NULL CHECK (role IN ('core', 'firewall', 'stage', 'access', 'server', 'ap', 'other')),
  identity_state TEXT NOT NULL CHECK (identity_state IN ('verified', 'provisional', 'conflict')),
  lifecycle      TEXT NOT NULL CHECK (lifecycle IN ('active', 'unreachable', 'unknown', 'retired')),
  display_name   TEXT NOT NULL CHECK (length(display_name) BETWEEN 1 AND 255),
  created_at     TEXT NOT NULL,
  updated_at     TEXT NOT NULL,
  PRIMARY KEY (workspace_id, id)
) STRICT;

-- Identity evidence with provenance, confidence and validity window.
CREATE TABLE device_evidence (
  workspace_id TEXT NOT NULL,
  device_id    TEXT NOT NULL,
  kind         TEXT NOT NULL CHECK (kind IN ('serial', 'chassis_id', 'sys_object_id', 'hostname')),
  scope        TEXT NOT NULL DEFAULT '',
  value        TEXT NOT NULL CHECK (length(value) BETWEEN 1 AND 255),
  confidence   TEXT NOT NULL CHECK (confidence IN ('strong', 'weak')),
  source       TEXT NOT NULL,
  valid_from   TEXT NOT NULL,
  valid_to     TEXT,
  PRIMARY KEY (workspace_id, device_id, kind, scope, value, valid_from),
  FOREIGN KEY (workspace_id, device_id) REFERENCES devices (workspace_id, id),
  CHECK (valid_to IS NULL OR valid_to >= valid_from)
) STRICT;
-- One active owner per strong identity key: an active serial or chassis ID can
-- never silently belong to two devices.
CREATE UNIQUE INDEX device_evidence_strong_owner
  ON device_evidence (workspace_id, kind, scope, value)
  WHERE valid_to IS NULL AND confidence = 'strong';
CREATE INDEX device_evidence_lookup ON device_evidence (workspace_id, kind, value);

CREATE TABLE management_addresses (
  workspace_id TEXT NOT NULL,
  device_id    TEXT NOT NULL,
  address      TEXT NOT NULL,
  source       TEXT NOT NULL,
  valid_from   TEXT NOT NULL,
  valid_to     TEXT,
  PRIMARY KEY (workspace_id, device_id, address, valid_from),
  FOREIGN KEY (workspace_id, device_id) REFERENCES devices (workspace_id, id),
  CHECK (valid_to IS NULL OR valid_to >= valid_from)
) STRICT;
CREATE UNIQUE INDEX management_addresses_active
  ON management_addresses (workspace_id, address) WHERE valid_to IS NULL;

CREATE TABLE ports (
  workspace_id TEXT NOT NULL,
  device_id    TEXT NOT NULL,
  id           TEXT NOT NULL,
  name_key     TEXT NOT NULL,
  display_name TEXT NOT NULL,
  kind         TEXT NOT NULL CHECK (kind IN ('physical', 'lag', 'logical', 'unknown')),
  state        TEXT NOT NULL CHECK (state IN ('present', 'absent', 'conflict')),
  created_at   TEXT NOT NULL,
  updated_at   TEXT NOT NULL,
  PRIMARY KEY (workspace_id, id),
  UNIQUE (workspace_id, device_id, id),
  UNIQUE (workspace_id, device_id, name_key),
  FOREIGN KEY (workspace_id, device_id) REFERENCES devices (workspace_id, id)
) STRICT;

-- ifIndex is only a time- and boot-scoped pointer to a stable port.
CREATE TABLE port_index_map (
  workspace_id TEXT NOT NULL,
  device_id    TEXT NOT NULL,
  port_id      TEXT NOT NULL,
  if_index     INTEGER NOT NULL CHECK (if_index > 0),
  boot_epoch   TEXT NOT NULL,
  valid_from   TEXT NOT NULL,
  valid_to     TEXT,
  PRIMARY KEY (workspace_id, port_id, if_index, valid_from),
  FOREIGN KEY (workspace_id, device_id, port_id) REFERENCES ports (workspace_id, device_id, id),
  CHECK (valid_to IS NULL OR valid_to >= valid_from)
) STRICT;
CREATE UNIQUE INDEX port_index_active
  ON port_index_map (workspace_id, device_id, if_index) WHERE valid_to IS NULL;

CREATE TABLE port_names (
  workspace_id TEXT NOT NULL,
  port_id      TEXT NOT NULL,
  name         TEXT NOT NULL,
  valid_from   TEXT NOT NULL,
  valid_to     TEXT,
  PRIMARY KEY (workspace_id, port_id, valid_from),
  FOREIGN KEY (workspace_id, port_id) REFERENCES ports (workspace_id, id)
) STRICT;

CREATE TABLE lag_members (
  workspace_id   TEXT NOT NULL,
  device_id      TEXT NOT NULL,
  lag_port_id    TEXT NOT NULL,
  member_port_id TEXT NOT NULL,
  valid_from     TEXT NOT NULL,
  valid_to       TEXT,
  PRIMARY KEY (workspace_id, lag_port_id, member_port_id, valid_from),
  FOREIGN KEY (workspace_id, device_id, lag_port_id) REFERENCES ports (workspace_id, device_id, id),
  FOREIGN KEY (workspace_id, device_id, member_port_id) REFERENCES ports (workspace_id, device_id, id),
  CHECK (lag_port_id <> member_port_id)
) STRICT;

CREATE TABLE links (
  workspace_id TEXT NOT NULL,
  id           TEXT NOT NULL,
  a_device_id  TEXT NOT NULL,
  a_port_id    TEXT NOT NULL,
  b_device_id  TEXT NOT NULL,
  b_port_id    TEXT NOT NULL,
  state        TEXT NOT NULL CHECK (state IN ('active', 'expired')),
  first_seen   TEXT NOT NULL,
  last_seen    TEXT NOT NULL,
  expires_at   TEXT NOT NULL,
  PRIMARY KEY (workspace_id, id),
  FOREIGN KEY (workspace_id, a_device_id, a_port_id) REFERENCES ports (workspace_id, device_id, id),
  FOREIGN KEY (workspace_id, b_device_id, b_port_id) REFERENCES ports (workspace_id, device_id, id),
  CHECK (a_port_id < b_port_id)
) STRICT;
CREATE UNIQUE INDEX links_active_pair ON links (workspace_id, a_port_id, b_port_id) WHERE state = 'active';

CREATE TABLE link_evidence (
  workspace_id TEXT NOT NULL,
  link_id      TEXT NOT NULL,
  source       TEXT NOT NULL CHECK (source IN ('lldp', 'cdp', 'manual')),
  observed_at  TEXT NOT NULL,
  expires_at   TEXT NOT NULL,
  PRIMARY KEY (workspace_id, link_id, source, observed_at),
  FOREIGN KEY (workspace_id, link_id) REFERENCES links (workspace_id, id)
) STRICT;

CREATE TABLE business_services (
  workspace_id TEXT NOT NULL REFERENCES workspaces (id),
  id           TEXT NOT NULL,
  name         TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 128),
  kind         TEXT NOT NULL CHECK (kind IN ('player', 'production', 'media', 'remote_ob', 'srt', 'isp', 'business_vlan', 'other')),
  redundancy   TEXT NOT NULL CHECK (redundancy IN ('none', 'active_standby', 'active_active')),
  created_at   TEXT NOT NULL,
  PRIMARY KEY (workspace_id, id)
) STRICT;

CREATE TABLE port_bindings (
  workspace_id TEXT NOT NULL,
  service_id   TEXT NOT NULL,
  device_id    TEXT NOT NULL,
  port_id      TEXT NOT NULL,
  role         TEXT NOT NULL CHECK (role IN ('primary', 'standby', 'member')),
  source       TEXT NOT NULL,
  valid_from   TEXT NOT NULL,
  valid_to     TEXT,
  PRIMARY KEY (workspace_id, service_id, port_id, valid_from),
  FOREIGN KEY (workspace_id, service_id) REFERENCES business_services (workspace_id, id),
  FOREIGN KEY (workspace_id, device_id, port_id) REFERENCES ports (workspace_id, device_id, id)
) STRICT;

-- Fail-closed identity decisions that need confirmation.
CREATE TABLE identity_reviews (
  workspace_id TEXT NOT NULL REFERENCES workspaces (id),
  id           TEXT NOT NULL,
  subject      TEXT NOT NULL CHECK (subject IN ('device', 'port', 'link')),
  reason       TEXT NOT NULL,
  candidates   TEXT NOT NULL CHECK (json_valid(candidates)),
  observation  TEXT NOT NULL CHECK (json_valid(observation)),
  state        TEXT NOT NULL CHECK (state IN ('pending', 'resolved')),
  created_at   TEXT NOT NULL,
  PRIMARY KEY (workspace_id, id)
) STRICT;

-- Ordered change log for identity, lifecycle and topology history.
CREATE TABLE inventory_events (
  workspace_id TEXT NOT NULL REFERENCES workspaces (id),
  seq          INTEGER NOT NULL CHECK (seq >= 1),
  at           TEXT NOT NULL,
  kind         TEXT NOT NULL,
  subject_id   TEXT NOT NULL,
  detail       TEXT NOT NULL CHECK (json_valid(detail)),
  PRIMARY KEY (workspace_id, seq)
) STRICT;

CREATE TABLE source_watermarks (
  workspace_id TEXT NOT NULL REFERENCES workspaces (id),
  source       TEXT NOT NULL CHECK (source IN ('icmp', 'snmp', 'unpoller', 'player_ping')),
  collected_at TEXT,
  status       TEXT NOT NULL CHECK (status IN ('ok', 'error')),
  error        TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (workspace_id, source)
) STRICT;

CREATE TABLE target_status (
  workspace_id TEXT NOT NULL REFERENCES workspaces (id),
  category     TEXT NOT NULL CHECK (category IN ('infra', 'ap_icmp', 'ap_controller', 'player')),
  target_id    TEXT NOT NULL,
  source       TEXT NOT NULL,
  state        TEXT NOT NULL CHECK (state IN ('up', 'down')),
  sampled_at   TEXT NOT NULL,
  PRIMARY KEY (workspace_id, category, target_id, source)
) STRICT;

CREATE TABLE snapshots (
  workspace_id   TEXT NOT NULL REFERENCES workspaces (id),
  version        INTEGER NOT NULL CHECK (version >= 1),
  generated_at   TEXT NOT NULL,
  expires_at     TEXT NOT NULL,
  content_sha256 TEXT NOT NULL,
  body           TEXT NOT NULL CHECK (json_valid(body)),
  PRIMARY KEY (workspace_id, version)
) STRICT;

CREATE TABLE principals (
  id            TEXT NOT NULL PRIMARY KEY,
  kind          TEXT NOT NULL CHECK (kind IN ('user', 'kiosk')),
  username      TEXT UNIQUE,
  password_hash TEXT,
  disabled      INTEGER NOT NULL DEFAULT 0 CHECK (disabled IN (0, 1)),
  created_at    TEXT NOT NULL,
  CHECK ((kind = 'user') = (username IS NOT NULL AND password_hash IS NOT NULL))
) STRICT;

CREATE TABLE role_bindings (
  principal_id TEXT NOT NULL REFERENCES principals (id),
  role         TEXT NOT NULL CHECK (role IN ('admin', 'operator', 'viewer', 'kiosk')),
  workspace_id TEXT REFERENCES workspaces (id),
  created_at   TEXT NOT NULL,
  -- Admin is instance-wide; every other role is bound to one Workspace.
  CHECK ((role = 'admin') = (workspace_id IS NULL))
) STRICT;
CREATE UNIQUE INDEX role_bindings_unique ON role_bindings (principal_id, role, ifnull(workspace_id, ''));

CREATE TABLE kiosk_tokens (
  id           TEXT NOT NULL PRIMARY KEY,
  principal_id TEXT NOT NULL UNIQUE REFERENCES principals (id),
  token_hash   TEXT NOT NULL UNIQUE,
  workspace_id TEXT NOT NULL REFERENCES workspaces (id),
  projection   TEXT NOT NULL CHECK (projection IN ('bigscreen')),
  issued_by    TEXT NOT NULL,
  issued_at    TEXT NOT NULL,
  expires_at   TEXT NOT NULL,
  revoked_at   TEXT
) STRICT;

CREATE TABLE sessions (
  id_hash         TEXT NOT NULL PRIMARY KEY,
  principal_id    TEXT NOT NULL REFERENCES principals (id),
  csrf_hash       TEXT NOT NULL,
  created_at      TEXT NOT NULL,
  last_seen_at    TEXT NOT NULL,
  idle_expires_at TEXT NOT NULL,
  expires_at      TEXT NOT NULL,
  revoked_at      TEXT
) STRICT;
CREATE INDEX sessions_principal ON sessions (principal_id);

-- Append-only, hash-chained audit trail.
CREATE TABLE audit_log (
  seq          INTEGER PRIMARY KEY AUTOINCREMENT,
  at           TEXT NOT NULL,
  actor        TEXT NOT NULL,
  workspace_id TEXT,
  action       TEXT NOT NULL,
  object       TEXT NOT NULL,
  result       TEXT NOT NULL CHECK (result IN ('success', 'denied', 'failure')),
  detail       TEXT NOT NULL CHECK (json_valid(detail)),
  prev_hash    TEXT NOT NULL,
  entry_hash   TEXT NOT NULL UNIQUE
) STRICT;
CREATE TRIGGER audit_log_no_update BEFORE UPDATE ON audit_log
BEGIN SELECT RAISE(ABORT, 'audit_log is append-only'); END;
CREATE TRIGGER audit_log_no_delete BEFORE DELETE ON audit_log
BEGIN SELECT RAISE(ABORT, 'audit_log is append-only'); END;

CREATE TABLE backups (
  id             TEXT NOT NULL PRIMARY KEY,
  path           TEXT NOT NULL,
  created_at     TEXT NOT NULL,
  schema_version INTEGER NOT NULL,
  db_sha256      TEXT NOT NULL,
  key_id         TEXT NOT NULL,
  verified_at    TEXT NOT NULL
) STRICT;
