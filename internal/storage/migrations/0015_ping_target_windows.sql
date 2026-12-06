-- B3-R2-3: persisted authorization windows of configured (non-custom) Ping
-- targets. History of a configured target is read only inside its windows;
-- player targets use player_seat_bindings (indexed by address below).
CREATE TABLE ping_target_windows (
  workspace_id TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
  target_key   TEXT NOT NULL CHECK (length(target_key) BETWEEN 3 AND 320),
  address      TEXT NOT NULL CHECK (length(address) BETWEEN 2 AND 253),
  valid_from   TEXT NOT NULL,
  valid_to     TEXT,
  PRIMARY KEY (workspace_id, target_key, valid_from),
  CHECK (valid_to IS NULL OR valid_to >= valid_from)
) STRICT;
CREATE INDEX ping_target_windows_open
  ON ping_target_windows (workspace_id, valid_to);
CREATE INDEX ping_target_windows_address
  ON ping_target_windows (address, valid_from);
CREATE INDEX player_seat_bindings_ip
  ON player_seat_bindings (ip, valid_from);
