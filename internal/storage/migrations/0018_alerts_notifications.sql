-- V2.0-E E3: alert evaluation state, alert events and notification
-- deliveries. Each Workspace evaluates its own signals; categories stay
-- apart (player Ping never touches infrastructure health, AP ICMP never
-- stands for the controller and the controller never for AP ICMP).

-- Current evaluation state of one alert key (normal keys are not stored).
-- It survives restarts so a firing alert is never notified twice and an
-- unknown/stale period never counts towards recovery.
CREATE TABLE alert_states (
  workspace_id   TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
  key            TEXT NOT NULL CHECK (length(key) BETWEEN 1 AND 256),
  category       TEXT NOT NULL CHECK (category IN ('infra', 'player_ping', 'ap_icmp', 'ap_controller')),
  subject        TEXT NOT NULL CHECK (length(subject) <= 512),
  phase          TEXT NOT NULL CHECK (phase IN ('pending', 'firing', 'recovering')),
  problem_since  TEXT NOT NULL,
  ok_since       TEXT,
  unknown_since  TEXT,
  event_id       TEXT,
  updated_at     TEXT NOT NULL,
  PRIMARY KEY (workspace_id, key)
) STRICT;

-- One row per firing episode (deduplicated: a key has at most one open
-- event). resolution: recovered (sustained OK), withdrawn (the key left
-- the configuration or stayed unknown past the withdraw limit; never
-- reported as a recovery).
CREATE TABLE alert_events (
  workspace_id   TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
  id             TEXT NOT NULL CHECK (length(id) BETWEEN 8 AND 64),
  key            TEXT NOT NULL,
  category       TEXT NOT NULL CHECK (category IN ('infra', 'player_ping', 'ap_icmp', 'ap_controller')),
  subject        TEXT NOT NULL CHECK (length(subject) <= 512),
  detail         TEXT NOT NULL CHECK (json_valid(detail) AND length(detail) <= 4096),
  problem_since  TEXT NOT NULL,
  opened_at      TEXT NOT NULL,
  resolved_at    TEXT,
  resolution     TEXT CHECK (resolution IS NULL OR resolution IN ('recovered', 'withdrawn')),
  PRIMARY KEY (workspace_id, id)
) STRICT;
CREATE UNIQUE INDEX alert_events_open ON alert_events (workspace_id, key) WHERE resolved_at IS NULL;
CREATE INDEX alert_events_time ON alert_events (workspace_id, opened_at);

-- One notification per event transition (kind firing / resolved) or test
-- request. state: pending (due at next_attempt_at), sending (claimed by one
-- dispatcher lease), sent, failed (attempts or age exhausted), uncertain
-- (post-write ambiguity, lease expiry, or interrupted in-flight send; never
-- blindly auto-retried), suppressed_shadow (shadow mode: never sent),
-- suppressed_disabled (channel or instance notifications off),
-- suppressed_lifecycle (Workspace lifecycle state/generation changed before
-- send), suppressed_target_changed (webhook changed before send).
-- last_error holds only a classified code, never a URL or token.
CREATE TABLE notification_deliveries (
  workspace_id         TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
  id                   TEXT NOT NULL CHECK (length(id) BETWEEN 8 AND 64),
  event_id             TEXT,
  kind                 TEXT NOT NULL CHECK (kind IN ('firing', 'resolved', 'test')),
  channel              TEXT NOT NULL CHECK (channel IN ('feishu')),
  state                TEXT NOT NULL CHECK (state IN ('pending', 'sending', 'sent', 'failed', 'uncertain', 'suppressed_shadow', 'suppressed_disabled', 'suppressed_lifecycle', 'suppressed_target_changed')),
  attempts             INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  lifecycle_generation INTEGER NOT NULL DEFAULT 0 CHECK (lifecycle_generation >= 0),
  target_fingerprint   TEXT NOT NULL DEFAULT '' CHECK (length(target_fingerprint) <= 64),
  claimed_by           TEXT,
  claimed_at           TEXT,
  lease_until          TEXT,
  next_attempt_at      TEXT,
  last_error           TEXT CHECK (last_error IS NULL OR length(last_error) <= 128),
  payload              TEXT NOT NULL CHECK (json_valid(payload) AND length(payload) <= 16384),
  created_by           TEXT NOT NULL,
  created_at           TEXT NOT NULL,
  updated_at           TEXT NOT NULL,
  PRIMARY KEY (workspace_id, id)
) STRICT;
CREATE UNIQUE INDEX notification_deliveries_once ON notification_deliveries (workspace_id, event_id, kind) WHERE event_id IS NOT NULL;
CREATE INDEX notification_deliveries_due ON notification_deliveries (state, next_attempt_at);
CREATE INDEX notification_deliveries_sending ON notification_deliveries (state, lease_until);
CREATE INDEX notification_deliveries_time ON notification_deliveries (workspace_id, created_at);
