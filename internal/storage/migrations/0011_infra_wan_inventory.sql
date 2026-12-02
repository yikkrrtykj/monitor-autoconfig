-- B2-1: the published ISP / WAN inventory of a Workspace. One row per
-- Workspace holds the inventory document (lines with their frozen identity
-- metric_target + metric_ifindex, stable Device/Port binding, generation,
-- valid_from and evidence, and the per-target discovery state with its
-- last complete success). It is rewritten only when the content changes,
-- so a restart keeps the last known good inventory and its true last
-- success time; it is never inferred from file times. Lines that ended
-- (port changed, device replaced, removed) are kept as historical entries
-- until history_limit is reached.
CREATE TABLE infra_wan_inventory (
    workspace_id TEXT PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
    generation   INTEGER NOT NULL CHECK (generation > 0),
    body         TEXT NOT NULL CHECK (json_valid(body)),
    updated_at   TEXT NOT NULL
);
