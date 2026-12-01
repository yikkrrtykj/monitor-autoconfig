-- R-09: late-observation watermarks read address and link history (closed
-- windows and expired links), not only current state. These indexes keep
-- those lookups bounded by the history of one address or two ports.
CREATE INDEX management_addresses_history ON management_addresses (workspace_id, address, valid_to);
CREATE INDEX links_a_port_history ON links (workspace_id, a_port_id, last_seen);
CREATE INDEX links_b_port_history ON links (workspace_id, b_port_id, last_seen);
