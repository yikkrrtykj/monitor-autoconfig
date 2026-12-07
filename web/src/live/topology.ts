import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import type { DeviceResources, PingResult } from "./infra";

// V2.0-D D4: the topology domain (internal/topology Published) and the
// node Inspector (GET /topology/nodes/{id}). Edges join stable Device /
// Port identities; the UI never joins by IP or ifIndex.

export interface TopoNode {
  id: string;
  kind: string;
  role: string;
  name: string;
  identity_state: string;
  lifecycle: string;
  status: string; // worst Ping state of the device's targets, unknown when none
  degree: number;
}

export interface TopoEnd {
  device_id: string;
  port_id: string;
  port_name: string;
}

export interface TopoEdge {
  id: string;
  a: TopoEnd;
  b: TopoEnd;
  sources: string[] | null;
  validity: string;
}

export interface TopoPublished {
  version: number;
  computed_at: string;
  valid_until: string;
  nodes: TopoNode[] | null;
  edges: TopoEdge[] | null;
}

export interface PortLive {
  status: string;
  sampled_at: string | null;
  in_bps: number | null;
  out_bps: number | null;
  in_errors_per_s: number | null;
  out_errors_per_s: number | null;
  in_discards_per_s: number | null;
  out_discards_per_s: number | null;
  capacity_bps: number | null;
  in_utilization: number | null;
  out_utilization: number | null;
  validity: string;
}

export interface InspectorPort {
  id: string;
  name: string;
  kind: string;
  state: string;
  lag_port_id?: string;
  if_index: { if_index: number; boot_epoch: string; since: string } | null;
  component?: { class: string; slot: string };
  bindings?: { service_id: string; service: string; kind: string; role: string; source: string }[];
  operational: { status: string; sampled_at: string | null; speed_bps: string | null; errors: string | null; discards: string | null; source: string; reason?: string };
  live: PortLive | null;
}

export interface Inspector {
  node: TopoNode;
  edges: TopoEdge[] | null;
  neighbours: { id: string; name: string }[] | null;
  ping: PingResult[] | null;
  management_addresses?: string[];
  serial?: string;
  chassis_id?: string;
  sys_object_id?: string;
  ports?: InspectorPort[];
  components: { class: string; slot: string; model?: string; role?: string }[] | null;
  freshness: { source: string; observed_at: string; continuity: string; complete_interfaces: boolean } | null;
  infra: { available: boolean; resources: DeviceResources | null } | null;
  computed_at: string;
}

export function useInspector(ws: string | undefined, id: string | null | undefined) {
  return useQuery({
    queryKey: ["topology-inspector", ws, id],
    enabled: !!ws && !!id,
    refetchInterval: 10_000,
    retry: false,
    queryFn: ({ signal }) => api<Inspector>("GET", `/api/v2/workspaces/${encodeURIComponent(ws ?? "")}/topology/nodes/${encodeURIComponent(id ?? "")}`, undefined, signal),
  });
}
