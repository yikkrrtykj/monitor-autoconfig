-- R-03 / F-09: independent observation detail and a provisional live view.
--
-- Observations keep the interface detail the A-stage Observation model
-- carries (name, ifIndex, type, LAG parent, complete-walk flag, boot epoch).
-- Rows written before this migration only kept a count and are marked
-- legacy_count_only (nothing is reconstructed or deleted).
ALTER TABLE device_observations ADD COLUMN boot_epoch TEXT NOT NULL DEFAULT '';
ALTER TABLE device_observations ADD COLUMN complete_interfaces INTEGER NOT NULL DEFAULT 0 CHECK (complete_interfaces IN (0, 1));
ALTER TABLE device_observations ADD COLUMN interfaces TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(interfaces) AND json_type(interfaces) = 'array');
ALTER TABLE device_observations ADD COLUMN detail_state TEXT NOT NULL DEFAULT 'complete' CHECK (detail_state IN ('complete', 'legacy_count_only'));
UPDATE device_observations SET detail_state = 'legacy_count_only';

-- The latest accepted observation per device: the live view of a device
-- (provisional devices in particular). It is separate from stable identity,
-- stable ports and their history: weak evidence updates only this table.
CREATE TABLE device_live_view (
  workspace_id        TEXT NOT NULL,
  device_id           TEXT NOT NULL,
  observation_seq     INTEGER NOT NULL,
  observed_at         TEXT NOT NULL,
  received_at         TEXT NOT NULL,
  source              TEXT NOT NULL,
  boot_epoch          TEXT NOT NULL,
  continuity          TEXT NOT NULL CHECK (continuity IN ('strong', 'weak_consistent', 'none')),
  complete_interfaces INTEGER NOT NULL CHECK (complete_interfaces IN (0, 1)),
  interfaces          TEXT NOT NULL CHECK (json_valid(interfaces) AND json_type(interfaces) = 'array'),
  PRIMARY KEY (workspace_id, device_id),
  FOREIGN KEY (workspace_id, device_id) REFERENCES devices (workspace_id, id)
) STRICT;
