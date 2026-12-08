import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import { mkdirSync, mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { FAKE_PROM_PORT } from "./fakeprom";

export const PORT = 18191;
export const BASE = `http://127.0.0.1:${PORT}`;
export const PASSWORD = "e2e correct horse battery";
export const USERS = { admin: "admin", oper: "operator", view: "viewer" } as const;

const repo = resolve(fileURLToPath(new URL(".", import.meta.url)), "..", "..");

function run(bin: string, args: string[], cfg: string, input?: string) {
  return execFileSync(bin, [...args.slice(0, 1), "-config", cfg, ...args.slice(1)], { cwd: repo, input, encoding: "utf8", stdio: ["pipe", "pipe", "pipe"] });
}

// Builds the real binary (with the embedded frontend), creates a fresh
// SQLite database in a temporary directory, seeds the demo fixture, four
// roles and an identity review, then serves it.
export function startServer(): { proc: ChildProcess; dir: string } {
  const dir = mkdtempSync(join(tmpdir(), "monitor-e2e-"));
  const bin = join(dir, "monitor");
  execFileSync("go", ["build", "-o", bin, "./cmd/monitor"], { cwd: repo, stdio: "inherit" });
  const cfg = join(dir, "config.json");
  // V2.0-D: the monitor runtimes (Ping, players, topology, history) read a
  // deterministic fake Prometheus (fakeprom.ts); player and custom targets
  // are published to temporary directories.
  const targets = join(dir, "targets");
  mkdirSync(join(targets, "players"), { recursive: true });
  mkdirSync(join(targets, "custom"), { recursive: true });
  // Infra and monitor plans come from the Workspace configuration (Apply);
  // the static files are empty.
  writeFileSync(join(dir, "infra.json"), JSON.stringify({ workspaces: [] }));
  writeFileSync(join(dir, "monitor.json"), JSON.stringify({ workspaces: {} }));
  writeFileSync(
    cfg,
    JSON.stringify({
      data_dir: join(dir, "data"),
      listen: `127.0.0.1:${PORT}`,
      log_level: "warn",
      prometheus_url: `http://127.0.0.1:${FAKE_PROM_PORT}`,
      infra_enabled: true,
      infra_file: join(dir, "infra.json"),
      monitor_enabled: true,
      monitor_file: join(dir, "monitor.json"),
      monitor_player_target_dir: join(targets, "players"),
      monitor_custom_target_dir: join(targets, "custom"),
    }),
  );
  run(bin, ["migrate"], cfg);
  run(bin, ["load-fixture", "-file", "fixtures/v2/demo/workspace.json"], cfg);
  for (const [name, role] of Object.entries(USERS)) {
    run(bin, ["user-create", "-username", name], cfg, PASSWORD + "\n");
    run(bin, ["user-grant", "-username", name, "-role", role, ...(role === "admin" ? [] : ["-workspace", "demo"])], cfg);
  }
  // Two observations of one address with different hostnames: a pending
  // identity review (B0-1).
  const now = Date.now();
  for (const [i, host] of ["edge-e2e", "edge-e2e-b"].entries()) {
    const env = { workspace_id: "demo", collector: "e2e", quality: "complete",
      observation: { observed_at: new Date(now - (2 - i) * 60_000).toISOString(), source: "snmp", management_address: "192.0.2.199", hostname: host, boot_epoch: "b1", kind: "switch", role: "access" } };
    const f = join(dir, `obs-${i}.json`);
    writeFileSync(f, JSON.stringify(env));
    run(bin, ["observe", "-file", f], cfg);
  }
  const proc = spawn(bin, ["serve", "-config", cfg], { cwd: repo, stdio: ["ignore", "inherit", "inherit"] });
  return { proc, dir };
}
