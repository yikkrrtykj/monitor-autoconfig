import { expect, test } from "@playwright/test";
import { seatReadiness, stageOf, type PingFacts, type PlayerSeat } from "../src/live/readiness";

// D-F05 readiness chain on the pure mapping (no browser): every branch of
// the stage order and both flags.

const facts = (reasons: Record<string, string> = {}, jobFault = false): PingFacts => ({ reasons: new Map(Object.entries(reasons)), jobFault });
const seat = (over: Partial<PlayerSeat>): PlayerSeat => ({ team: 1, seat: 1, status: "online", entries: [], ...over });
const entry = { address: "10.9.1.11", status: "online", position: "confirmed", ping_key: "player-ping|10.9.1.11", probed: true, ping_state: "up", loss: 0 };

test("readiness stages follow the chain and stop at the first missing stage", () => {
  expect(stageOf(undefined, facts(), true).stage).toBe("discovered");
  expect(stageOf(seat({ status: "not_configured" }), facts(), true).stage).toBe("discovered");
  expect(stageOf(seat({ seat_port: { device: "sw", if_index: 3 }, status: "not_discovered" }), facts(), true).stage).toBe("bound_ip");
  expect(stageOf(seat({ entries: [{ ...entry, probed: false }] }), facts(), true).stage).toBe("published");
  expect(stageOf(seat({ entries: [{ ...entry, ping_key: undefined }] }), facts(), true).stage).toBe("published");
  for (const ps of ["unknown", "stale", "expired", undefined]) expect(stageOf(seat({ entries: [{ ...entry, ping_state: ps }] }), facts(), true).stage).toBe("valid_sample");
  expect(stageOf(seat({ entries: [{ ...entry, loss: null }] }), facts(), true).stage).toBe("real_loss");
  // A down target with measured loss is a real loss: the chain is complete.
  expect(stageOf(seat({ status: "offline", entries: [{ ...entry, status: "offline", ping_state: "down", loss: 1 }] }), facts(), true).stage).toBe("complete");
  expect(stageOf(seat({ entries: [entry] }), facts(), true)).toEqual({ stage: "complete", flags: { unverified_port: false, source_fault: false } });
});

test("flags: unverified port and source fault; a source fault never confirms a seat", () => {
  for (const position of ["declared", "suspected", "unknown", "conflict"]) expect(stageOf(seat({ entries: [{ ...entry, position }] }), facts(), true).flags.unverified_port).toBe(true);
  expect(stageOf(seat({ entries: [] }), facts(), true).flags.unverified_port).toBe(false);
  for (const reason of ["source_error", "scrape_failed", "duplicate_series"]) {
    const r = seatReadiness(1, 1, seat({ entries: [entry] }), "static_only", facts({ [entry.ping_key]: reason }));
    expect(r.flags.source_fault).toBe(true);
    expect(r.readiness).toBe("unknown");
  }
  expect(seatReadiness(1, 1, seat({ entries: [entry] }), "static_only", facts({}, true)).readiness).toBe("unknown");
  expect(seatReadiness(1, 1, seat({ entries: [entry] }), "static_only", facts(), false).flags.source_fault).toBe(true);
  // A target-level reason that is not a source fault (the player is
  // simply down) stays a seat problem, not a source fault.
  expect(seatReadiness(1, 1, seat({ entries: [entry] }), "static_only", facts({ [entry.ping_key]: "newest_probe_failed" })).flags.source_fault).toBe(false);
  expect(seatReadiness(1, 1, seat({ entries: [entry] }), "static_only", facts()).readiness).toBe("ready");
});
