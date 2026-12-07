import { writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { startFakeProm } from "./fakeprom";
import { enableMonitor } from "./monitor";
import { BASE, startServer } from "./server";

export const STATE = join(tmpdir(), "monitor-e2e-state.json");

export default async function globalSetup() {
  if (process.env.E2E_BASE_URL) return; // an already running server
  // The fake Prometheus lives in this (runner) process for the whole run.
  (globalThis as { fakeProm?: unknown }).fakeProm = await startFakeProm();
  const { proc, dir } = startServer();
  writeFileSync(STATE, JSON.stringify({ pid: proc.pid, dir }));
  const deadline = Date.now() + 30_000;
  for (;;) {
    try {
      const r = await fetch(`${BASE}/healthz`);
      if (r.ok) break;
    } catch {
      /* not listening yet */
    }
    if (Date.now() > deadline) throw new Error("server did not start");
    await new Promise((r) => setTimeout(r, 200));
  }
  await enableMonitor();
}
