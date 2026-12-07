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
  ping_state?: string;
  loss?: number | null;
  probed?: boolean;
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

// D-F05 readiness stages, in chain order. A seat reaches a stage only when
// every earlier one holds; "complete" when all do.
export const STAGES = ["expected", "discovered", "bound_ip", "published", "valid_sample", "real_loss"] as const;
export type Stage = (typeof STAGES)[number] | "complete";

// Flags beside the chain: the seat port is not confirmed by FDB evidence
// (configured or weak evidence only), or a source fault means the seat
// cannot be judged (never "not connected").
export interface StageFlags {
  unverified_port: boolean;
  source_fault: boolean;
}

// PingFacts: what the Ping domain says about the player targets.
export interface PingFacts {
  // reason of each player target by Ping key (source_error, scrape_failed…)
  reasons: Map<string, string | undefined>;
  // the player-ping job or the whole Ping view is not current
  jobFault: boolean;
}

const SOURCE_REASONS = new Set(["source_error", "scrape_failed", "duplicate_series"]);
const SAMPLE_STATES = new Set(["up", "degraded", "down"]);

// stageOf returns the first stage the seat has not reached ("complete"
// when it reached all) and its flags.
export function stageOf(s: PlayerSeat | undefined, ping: PingFacts, playersValid: boolean): { stage: Stage; flags: StageFlags } {
  const entries = s?.entries ?? [];
  const bound = entries.filter((e) => e.address);
  const published = bound.filter((e) => e.probed && e.ping_key);
  const sampled = published.filter((e) => e.ping_state && SAMPLE_STATES.has(e.ping_state));
  const measured = sampled.filter((e) => e.loss !== null && e.loss !== undefined);
  const flags: StageFlags = {
    unverified_port: bound.length > 0 && !bound.some((e) => e.position === "confirmed"),
    source_fault: !playersValid || (published.length > 0 && (ping.jobFault || published.some((e) => SOURCE_REASONS.has(ping.reasons.get(e.ping_key ?? "") ?? "")))),
  };
  const reached = [true, !!s?.seat_port || entries.length > 0, bound.length > 0, published.length > 0, sampled.length > 0, measured.length > 0];
  const miss = reached.indexOf(false);
  return { stage: miss < 0 ? "complete" : (STAGES[miss] ?? "complete"), flags };
}

export interface SeatReadiness {
  team: number;
  seat: number;
  readiness: Readiness;
  stage: Stage;
  flags: StageFlags;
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

export function seatReadiness(team: number, seat: number, s: PlayerSeat | undefined, discovery: string, ping: PingFacts = { reasons: new Map(), jobFault: false }, playersValid = true): SeatReadiness {
  const e = s?.entries?.find((x) => x.status === s.status && x.address) ?? s?.entries?.find((x) => x.address);
  const st = stageOf(s, ping, playersValid);
  const r = readinessOf(s, discovery);
  return {
    team,
    seat,
    // A seat whose source is at fault is never confirmed as connected.
    readiness: st.flags.source_fault && r === "ready" ? "unknown" : r,
    stage: st.stage,
    flags: st.flags,
    port: s?.seat_port ? `${s.seat_port.device} ifIndex ${s.seat_port.if_index}` : undefined,
    description: `team ${team}-${seat}`,
    address: e?.address,
  };
}
