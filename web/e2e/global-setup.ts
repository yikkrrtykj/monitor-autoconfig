import { writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { BASE, startServer } from "./server";

export const STATE = join(tmpdir(), "monitor-e2e-state.json");

export default async function globalSetup() {
  if (process.env.E2E_BASE_URL) return; // an already running server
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
}
