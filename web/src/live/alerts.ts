import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";

// V2.0-E E3: alert events and Feishu notification deliveries. Reading is a
// metrics read; a test notification is a configuration write (Admin /
// Operator) and in shadow mode is recorded but never sent.

export type AlertCategory =
  | "infra"
  | "player_ping"
  | "ap_icmp"
  | "ap_controller";

export interface AlertEvent {
  id: string;
  key: string;
  category: AlertCategory;
  subject: string;
  detail: Record<string, string> | null;
  problem_since: string;
  opened_at: string;
  resolved_at: string | null;
  resolution: "recovered" | "withdrawn" | null;
  phase?: "pending" | "firing" | "recovering" | "";
}

export interface NotificationDelivery {
  id: string;
  event_id: string | null;
  kind: "firing" | "resolved" | "test";
  channel: "feishu";
  state:
    | "pending"
    | "sending"
    | "sent"
    | "failed"
    | "uncertain"
    | "suppressed_shadow"
    | "suppressed_disabled"
    | "suppressed_lifecycle"
    | "suppressed_target_changed";
  attempts: number;
  next_attempt_at: string | null;
  last_error: string | null;
  created_by: string;
  created_at: string;
  updated_at: string;
}

export interface AlertsResponse {
  events: AlertEvent[];
  status: {
    shadow_mode: boolean;
    stats: {
      sent: number;
      failed: number;
      uncertain?: number;
      suppressed: number;
      persist_failures?: number;
      fired: number;
      resolved: number;
    };
  };
}

export function useAlerts(ws: string | undefined) {
  return useQuery({
    queryKey: ["alerts", ws],
    enabled: !!ws,
    refetchInterval: 5000,
    queryFn: ({ signal }) =>
      api<AlertsResponse>(
        "GET",
        `/api/v2/workspaces/${encodeURIComponent(ws ?? "")}/alerts?limit=50`,
        undefined,
        signal,
      ),
  });
}

export function useDeliveries(ws: string | undefined) {
  return useQuery({
    queryKey: ["deliveries", ws],
    enabled: !!ws,
    refetchInterval: 5000,
    queryFn: ({ signal }) =>
      api<{ deliveries: NotificationDelivery[]; shadow_mode: boolean }>(
        "GET",
        `/api/v2/workspaces/${encodeURIComponent(ws ?? "")}/notifications/deliveries?limit=20`,
        undefined,
        signal,
      ),
  });
}

export function useNotifyTest(ws: string | undefined) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: () =>
      api<NotificationDelivery>(
        "POST",
        `/api/v2/workspaces/${encodeURIComponent(ws ?? "")}/notifications/test`,
      ),
    onSuccess: () =>
      void qc.invalidateQueries({ queryKey: ["deliveries", ws] }),
  });
}
