// Pre-match check (Owner, V2.0-D) on the published players view: one
// answer per seat along V1's discovery chain — seat port by ifAlias
// "team X-Y" → link → address by ARP + MAC table → Ping. Mapping rules:
// - no seat port and no entry (ARP/FDB discovery): no_port
// - an entry whose position evidence says the seat link is down: link_down
// - a seat port but no entry: no_address (the view has no link state, so
//   "unplugged" vs "no address" is not verifiable here)
// - offline: no_ping; duplicates / position conflict: conflict
// - stale / not discovered / unknown statuses: unknown (never ready)
// - online, loss, latency, discovered_unconfirmed: ready (on the LAN)

export type Readiness = "ready" | "no_port" | "link_down" | "no_address" | "no_ping" | "conflict" | "unknown";

export interface PlayerEntry {
  address?: string;
  mac?: string;
  status: string;
  position?: string;
  position_reasons?: string[];
  ping_key?: string;
}

export interface PlayerSeat {
  team: number;
  seat: number;
  status: string;
  seat_port?: { device: string; if_index: number; origin?: string };
  entries: PlayerEntry[];
}

export interface PlayersView {
  layout: { id: string; team_size: number };
  rows: number[][];
  teams: { team: number; seats: PlayerSeat[]; counts: Record<string, number> }[];
  discovery: string;
}

export interface SeatReadiness {
  team: number;
  seat: number;
  readiness: Readiness;
  port?: string; // "device ifIndex N" (identity values only)
  description: string; // the ifAlias discovery matched: team X-Y
  address?: string;
}

export function readinessOf(s: PlayerSeat | undefined, discovery: string): Readiness {
  if (!s) return "unknown";
  const arp = discovery.startsWith("arp_fdb");
  const entries = s.entries ?? [];
  if (entries.length === 0) {
    if (s.status === "not_configured") return arp ? "no_port" : "unknown";
    if (arp && !s.seat_port) return "no_port";
    return s.seat_port ? "no_address" : "unknown";
  }
  if (entries.some((e) => e.position_reasons?.includes("seat_port_link_down"))) return "link_down";
  switch (s.status) {
    case "online":
    case "loss":
    case "latency":
    case "discovered_unconfirmed":
      return "ready";
    case "offline":
      return "no_ping";
    case "duplicate_ip":
    case "duplicate_mac":
    case "position_conflict":
      return "conflict";
    default:
      return "unknown";
  }
}

export function seatReadiness(team: number, seat: number, s: PlayerSeat | undefined, discovery: string): SeatReadiness {
  const e = s?.entries?.find((x) => x.status === s.status && x.address) ?? s?.entries?.find((x) => x.address);
  return {
    team,
    seat,
    readiness: readinessOf(s, discovery),
    port: s?.seat_port ? `${s.seat_port.device} ifIndex ${s.seat_port.if_index}` : undefined,
    description: `team ${team}-${seat}`,
    address: e?.address,
  };
}
