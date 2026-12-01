-- B0-R05: bounded binding history reads. The Prometheus query base reads
-- the address windows of a device and the ifIndex windows of a port in
-- valid_from order with a row limit; these indexes make that a range scan
-- that stops at the limit instead of sorting the whole history.
CREATE INDEX management_addresses_device_time ON management_addresses (workspace_id, device_id, valid_from);
CREATE INDEX port_index_map_port_time ON port_index_map (workspace_id, port_id, valid_from);
-- The exclusivity check looks for any other holder of one address in a
-- time range.
CREATE INDEX management_addresses_address_time ON management_addresses (address, valid_from);
