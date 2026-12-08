import { BASE, PASSWORD } from "./server";

// V2.0-D E2E: configures the demo Workspace monitoring (device Ping, infra,
// topology and static player discovery) through
// the real configuration transaction (draft → pre-flight → Apply), the
// same path an operator uses. Seats 1-1..2-3 exist in every V1 layout, so
// later stage changes (match-5v5, tournament-6, 64-team layouts) keep the
// players configuration valid. Addresses map to the fake Prometheus
// profiles (fakeprom.ts PROFILES).
export const STATIC_SEATS: Record<string, string> = {
  "1-1": "10.99.1.1",
  "1-2": "10.99.1.2",
  "1-3": "10.99.1.3",
  "2-1": "10.99.2.1",
  "2-2": "10.99.2.2",
  "2-3": "10.99.2.3",
};

export const DEVICE_TARGETS = [
  { job: "infra-core-ping", address: "192.0.2.1", name: "core-1" },
  { job: "infra-fw-ping", address: "192.0.2.2", name: "fw-1" },
  { job: "infra-dist-ping", address: "192.0.2.45", name: "stage-a" },
  { job: "infra-dist-ping", address: "192.0.2.46", name: "stage-b" },
  { job: "infra-isp-ping", address: "203.0.113.1", name: "ISP-A" },
  { job: "infra-srv-ping", address: "192.0.2.60", name: "log-server" },
];

// A minimal infra plan (no SNMP agent behind it): two configured ISP lines,
// an HA firewall pair and key gateways. Traffic and resources have no
// source in the E2E chain, so the Infra view must show them as unknown,
// never as zero.
export const INFRA = {
  isp: { lines: [{ name: "ISP-A", gateway: "203.0.113.1", role: "active" }, { name: "ISP-B", role: "standby" }] },
  firewall: { name: "fw", vip: "192.0.2.2", ha_mode: "active_standby", units: [{ name: "fw-a", address: "192.0.2.3" }, { name: "fw-b", address: "192.0.2.4" }] },
  tunnels: [],
  business_vlans: [],
  gateways: [
    { name: "core-gw", kind: "core", address: "192.0.2.1" },
    { name: "isp-a-gw", kind: "isp_gateway", address: "203.0.113.1" },
  ],
  resources: [],
};

type Json = Record<string, unknown>;

export interface Session {
  cookie: string;
  csrf: string;
}

export async function call(method: string, path: string, sess: Session, body?: unknown): Promise<Json> {
  const r = await fetch(`${BASE}${path}`, {
    method,
    headers: { "Content-Type": "application/json", Accept: "application/json", Cookie: sess.cookie, "X-CSRF-Token": sess.csrf },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const j = (await r.json().catch(() => ({}))) as Json;
  if (!r.ok) throw new Error(`${method} ${path}: ${r.status} ${JSON.stringify(j)}`);
  return (j.data ?? {}) as Json;
}

export async function signInAdmin(): Promise<Session> {
  const login = await fetch(`${BASE}/api/v2/auth/login`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ username: "admin", password: PASSWORD }) });
  if (!login.ok) throw new Error(`login: ${login.status}`);
  const cookie = (login.headers.get("set-cookie") ?? "").split(";")[0] ?? "";
  const csrf = ((await login.json()) as { data: { csrf_token: string } }).data.csrf_token;
  return { cookie, csrf };
}

export type Config = Json & { bigscreen?: { layout?: string; stage_groups?: number[][] }; monitor?: Json & { players?: Json } };

const BASE_PATH = "/api/v2/workspaces/demo/config";

// draft creates a draft of the demo configuration changed by edit and runs
// its pre-flight; it returns the draft, the pre-flight and the revision.
export async function draft(sess: Session, edit: (c: Config) => void): Promise<{ draftId: string; preflight: Json; revision: number }> {
  const active = await call("GET", BASE_PATH, sess);
  const config = structuredClone(active.config) as Config;
  edit(config);
  const revision = (active.revision as { revision: number }).revision;
  const d = await call("POST", `${BASE_PATH}/drafts`, sess, { expected_version: 0, base_revision: revision, body: config });
  const preflight = await call("POST", `${BASE_PATH}/drafts/${d.id as string}/preflight`, sess);
  return { draftId: d.id as string, preflight, revision };
}

// applyConfig applies an edit of the demo configuration through the real
// transaction (draft → pre-flight → Apply → operation applied).
export async function applyConfig(sess: Session, edit: (c: Config) => void): Promise<void> {
  const { draftId, preflight, revision } = await draft(sess, edit);
  if (!preflight.ok) throw new Error(`pre-flight failed: ${JSON.stringify(preflight)}`);
  const applied = await call("POST", `${BASE_PATH}/apply`, sess, { draft_id: draftId, preflight_id: preflight.id, expected_revision: revision, request_key: `e2e-${Date.now()}-${Math.random()}` });
  const opId = (applied.operation as { id: string }).id;
  const deadline = Date.now() + 30_000;
  for (;;) {
    const op = await call("GET", `${BASE_PATH}/operations/${opId}`, sess);
    if (op.state === "applied") return;
    if (op.state === "failed" || op.state === "recovered" || Date.now() > deadline) throw new Error(`apply: ${JSON.stringify(op)}`);
    await new Promise((r) => setTimeout(r, 300));
  }
}

// setStage applies an event layout and its team order the way 管理 →
// 本场布局 does: the big screen and the seat runtime in one draft (D-R03).
export async function setStage(sess: Session, layout: string, groups: number[][]): Promise<void> {
  await applyConfig(sess, (c) => {
    c.bigscreen = { ...(c.bigscreen ?? {}), layout, stage_groups: groups };
    const players = (c.monitor?.players ?? {}) as Json;
    c.monitor = { ...(c.monitor ?? {}), players: { ...players, layout, team_order: groups.flat() } };
  });
}

export async function enableMonitor(): Promise<void> {
  const sess = await signInAdmin();
  await applyConfig(sess, (config) => {
    const layout = config.bigscreen?.layout ?? "tournament-64-233";
    const groups = config.bigscreen?.stage_groups ?? [];
    config.infra = INFRA;
    config.monitor = {
      ...(config.monitor ?? {}),
      // Infra device Ping targets of the demo inventory (V1 jobs), and the
      // backbone topology.
      targets: DEVICE_TARGETS,
      topology: { enabled: true },
      players: {
        enabled: true,
        layout,
        ...(groups.length ? { team_order: groups.flat() } : {}),
        static: Object.entries(STATIC_SEATS).map(([seat, ip]) => `${seat}=${ip}`),
      },
    };
  });
}
