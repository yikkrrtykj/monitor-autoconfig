import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";

// V2.0-E E5: read-only external links (Grafana, UniFi controller) from the
// applied Workspace configuration. URLs only; never credentials.
export interface ExternalLinks {
  grafana: string | null;
  unifi: string | null;
}

export function useExternalLinks(ws: string | undefined, enabled = true) {
  return useQuery({
    queryKey: ["external-links", ws],
    enabled: !!ws && enabled,
    staleTime: 60_000,
    queryFn: ({ signal }) =>
      api<ExternalLinks>("GET", `/api/v2/workspaces/${encodeURIComponent(ws ?? "")}/external-links`, undefined, signal),
  });
}
