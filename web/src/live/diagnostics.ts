import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";

// V2.0-D F01 operator diagnostics: the V1 /dhcp pool view and iPerf3.
// GET dhcp is a metrics read (cached server-side, at most one device
// session per 30 s); leases, the login test, a forced refresh and every
// iPerf action need diagnostics.run (Admin / Operator).

export interface DHCPPool {
  name: string;
  subnet?: string;
  range: string;
  total: number;
  leased: number;
  excluded: number;
  declined?: number;
  available: number;
  utilization: number;
  level: "good" | "warn" | "bad";
  excluded_addresses: string[] | null;
  conflicts: string[] | null;
}

export interface DHCPDashboard {
  kind: string;
  pools: DHCPPool[] | null;
  conflicts: string[] | null;
  statistics: { automatic_bindings: number; manual_bindings: number; expired_bindings: number; malformed_messages: number } | null;
  summary: { pool_count: number; total: number; leased: number; excluded: number; available: number; utilization: number; conflict_count: number; attention: number };
  warnings: string[] | null;
}

export interface DHCPView {
  configured: boolean;
  kind?: string;
  state: "valid" | "stale" | "error" | "unknown" | "unconfigured";
  dashboard: DHCPDashboard | null;
  captured_at?: string;
  valid_until?: string;
  cache_age_seconds: number;
  collection_ms: number;
  cached: boolean;
  refreshing: boolean;
  rate_limited?: boolean;
  retry_after_seconds?: number;
  refresh_seconds: number;
  ssh_host_key_status?: "trusted" | "untrusted" | "mismatch";
  ssh_host_key_fingerprint?: string;
  error?: string;
  error_at?: string;
}

export interface DHCPBinding {
  ip: string;
  detail: string;
}

export interface DHCPLeases {
  bindings: DHCPBinding[] | null;
  arp: DHCPBinding[] | null;
  arp_warning?: string;
  captured_at: string;
  cached?: boolean;
  rate_limited?: boolean;
  retry_after_seconds?: number;
}

export interface DHCPTest {
  login: boolean;
  privileged: boolean;
  privilege_level: number | null;
  latency_ms: number;
  host_key_fingerprint?: string;
}

export interface DHCPHostKeyProbeRequest {
  address?: string;
  port?: number;
  ssh_legacy_algorithms?: boolean;
}

export interface DHCPHostKeyProbe {
  address: string;
  port: number;
  key_type: string;
  fingerprint_sha256: string;
  public_key: string;
  status: "untrusted" | "matched" | "mismatch";
  trusted_fingerprint?: string;
}

const base = (ws: string) => `/api/v2/workspaces/${encodeURIComponent(ws)}/diagnostics`;

export function useDHCP(ws: string | undefined) {
  return useQuery<DHCPView>({
    queryKey: ["dhcp", ws],
    enabled: !!ws,
    // The server caches per refresh budget; polling only re-reads its cache.
    refetchInterval: 30_000,
    retry: false,
    queryFn: ({ signal }) => api<DHCPView>("GET", `${base(ws ?? "")}/dhcp`, undefined, signal),
  });
}

export function useDHCPActions(ws: string | undefined) {
  const qc = useQueryClient();
  const refresh = useMutation({
    mutationFn: () => api<DHCPView>("POST", `${base(ws ?? "")}/dhcp/refresh`),
    onSuccess: (v) => qc.setQueryData(["dhcp", ws], v),
  });
  const leases = useMutation({ mutationFn: () => api<DHCPLeases>("POST", `${base(ws ?? "")}/dhcp/leases`) });
  const test = useMutation({ mutationFn: () => api<DHCPTest>("POST", `${base(ws ?? "")}/dhcp/test`) });
  const probeHostKey = useMutation({
    mutationFn: (req?: DHCPHostKeyProbeRequest) => api<DHCPHostKeyProbe>("POST", `${base(ws ?? "")}/dhcp/ssh-hostkey/probe`, req),
  });
  return { refresh, leases, test, probeHostKey };
}

export interface IPerfServer {
  label: string;
  server: string;
  ports: string;
}

export interface IPerfEndpoint {
  mbps: number;
  bytes: number;
  seconds: number;
  retransmits: number;
}

export interface IPerfResult {
  direction: string;
  port: number;
  mbps: number;
  seconds: number;
  retransmits: number;
  bytes: number;
  sender: IPerfEndpoint;
  receiver: IPerfEndpoint;
  intervals: { start: number; end: number; seconds: number; bytes: number; mbps: number; retransmits: number | null }[] | null;
}

export interface IPerfTask {
  task_id: string;
  state: "queued" | "running" | "complete" | "failed" | "cancelled";
  phase: string;
  direction?: string;
  direction_index: number;
  direction_total: number;
  current_port?: number;
  attempt: number;
  total_attempts: number;
  percent: number;
  message?: string;
  attempts?: string[] | null;
  server: string;
  label?: string;
  address?: string;
  requested_ports: string;
  duration: number;
  parallel: number;
  results: IPerfResult[] | null;
  started_at: string;
  finished_at?: string;
  elapsed_seconds: number;
  max_seconds: number;
}

export interface IPerfStatus {
  enabled: boolean;
  allow_custom: boolean;
  allow_internal: boolean;
  servers: IPerfServer[];
  busy: boolean;
  busy_elsewhere: boolean;
  current: IPerfTask | null;
  history: IPerfTask[] | null;
  limits: Record<string, number>;
}

export interface IPerfRequest {
  server: string;
  ports?: string;
  duration?: number;
  parallel?: number;
  direction?: "upload" | "download" | "both";
}

export const iperfActive = (t: IPerfTask | null | undefined) => !!t && (t.state === "queued" || t.state === "running");

export function useIPerf(ws: string | undefined) {
  return useQuery<IPerfStatus>({
    queryKey: ["iperf", ws],
    enabled: !!ws,
    retry: false,
    // Live progress while a test runs; otherwise only on demand.
    refetchInterval: (q) => (iperfActive(q.state.data?.current) || q.state.data?.busy ? 1_000 : false),
    queryFn: ({ signal }) => api<IPerfStatus>("GET", `${base(ws ?? "")}/iperf`, undefined, signal),
  });
}

export function useIPerfActions(ws: string | undefined) {
  const qc = useQueryClient();
  const done = () => void qc.invalidateQueries({ queryKey: ["iperf", ws] });
  const start = useMutation({ mutationFn: (r: IPerfRequest) => api<IPerfTask>("POST", `${base(ws ?? "")}/iperf`, r), onSettled: done });
  const stop = useMutation({ mutationFn: (id: string) => api<IPerfTask>("POST", `${base(ws ?? "")}/iperf/${encodeURIComponent(id)}/stop`), onSettled: done });
  return { start, stop };
}
