import { expect, test, type Browser, type Page } from "@playwright/test";
import { mkdirSync } from "node:fs";
import { PASSWORD } from "./server";

// V2.0-D Prototype Gate acceptance on the real binary: top navigation,
// global time context, the six views on the redacted replay fixtures,
// V1 tournament layouts and the three fullscreen screens. With
// E2E_SCREENSHOTS=<dir> the bilingual multi-resolution screenshots are
// written there (never committed).

const SHOTS = process.env.E2E_SCREENSHOTS;
if (SHOTS) mkdirSync(SHOTS, { recursive: true });

const SIZES = {
  "1080p": { width: 1920, height: 1080 },
  "1440p": { width: 2560, height: 1440 },
  "4k": { width: 3840, height: 2160 },
  mobile: { width: 390, height: 844 },
} as const;
type Size = keyof typeof SIZES;

// V1 team order per layout (librenms+grafana/bigscreen/pages.js).
const V1_LAYOUTS: Record<string, number[][]> = {
  "match-5v5": [[1, 2]],
  // tournament-6: V1 id and order; 3 players per team (Owner, 2026-12).
  "tournament-6": [[1, 2, 3], [4, 5, 6]],
  "tournament-64-2layer": [[9, 10, 11, 12, 13, 14, 15, 16], [1, 2, 3, 4, 5, 6, 7, 8]],
  "tournament-64-233": [[11, 12, 13, 14, 15, 16], [5, 6, 7, 8, 9, 10], [1, 2, 3, 4]],
  "tournament-64-332": [[13, 14, 15, 16], [7, 8, 9, 10, 11, 12], [1, 2, 3, 4, 5, 6]],
};

async function open(browser: Browser, size: Size, lang: "zh-CN" | "en-US", user = "admin") {
  const ctx = await browser.newContext({ locale: lang, viewport: SIZES[size], deviceScaleFactor: 1 });
  const page = await ctx.newPage();
  await page.goto("/#/infra");
  await page.locator('input[name="username"]').fill(user);
  await page.locator('input[name="password"]').fill(PASSWORD);
  // Wait for the stored preference: it can switch the language after the
  // first render (an earlier test may have stored the other language).
  const prefs = page.waitForResponse((r) => r.url().endsWith("/api/v2/me/preferences") && r.request().method() === "GET");
  await page.getByTestId("login-submit").click();
  await prefs;
  await expect(page.getByTestId("language-select")).toBeVisible();
  // The stored preference may be another language and applies after the
  // first render: set this one until it sticks.
  const want = lang === "zh-CN" ? "中文" : "English";
  await expect(async () => {
    if (!((await page.getByTestId("language-select").textContent()) ?? "").includes(want)) {
      await page.getByTestId("language-select").click();
      await page.getByTestId(`language-select-${lang}`).click();
    }
    await expect(page.getByTestId("language-select")).toContainText(want, { timeout: 1000 });
    await page.waitForTimeout(300);
    await expect(page.getByTestId("language-select")).toContainText(want, { timeout: 100 });
  }).toPass({ timeout: 10_000 });
  return { ctx, page };
}

async function shot(page: Page, name: string, fullPage = false) {
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/${name}.png`, fullPage });
}

async function noOverflow(page: Page, vertical: boolean) {
  const m = await page.evaluate(() => ({
    sw: document.documentElement.scrollWidth,
    sh: document.documentElement.scrollHeight,
    w: window.innerWidth,
    h: window.innerHeight,
    // The outermost elements that stick out on the right, for diagnosis.
    wide: [...document.querySelectorAll("body *")]
      .filter((e) => e.getBoundingClientRect().right > window.innerWidth + 1 && !(e.parentElement && e.parentElement.getBoundingClientRect().right > window.innerWidth + 1))
      .slice(0, 5)
      .map((e) => `${e.tagName.toLowerCase()}[${e.getAttribute("data-testid") ?? e.className}] ${Math.round(e.getBoundingClientRect().right)}`),
  }));
  expect(m.sw, `horizontal scroll at ${page.url()}: ${m.wide.join("; ")}`).toBeLessThanOrEqual(m.w);
  if (vertical) expect(m.sh, "vertical overflow").toBeLessThanOrEqual(m.h);
}

// Text that does not fit is clipped (scrollWidth > clientWidth) in nav
// buttons and panel titles.
async function noTruncation(page: Page, selector: string) {
  const clipped = await page.$$eval(selector, (els) => els.filter((e) => e.scrollWidth > e.clientWidth + 1).map((e) => e.textContent));
  expect(clipped, "truncated text").toEqual([]);
}

test("top navigation replaces the left navigation; views, language and URL state are kept", async ({ browser }) => {
  const { ctx, page } = await open(browser, "1080p", "zh-CN");
  for (const v of ["event", "infra", "ping", "topology", "diag", "admin", "health"]) await expect(page.getByTestId(`top-${v}`)).toBeVisible();
  await expect(page.locator("aside nav, nav[aria-orientation=vertical]")).toHaveCount(0);
  // Ping selection and a history range survive a language switch.
  await page.getByTestId("top-ping").click();
  await page.getByTestId("ping-card-core:core-1").click();
  await page.getByTestId("ping-card-fw:fw-vip").click();
  await page.getByTestId("time-w3600").click();
  await page.getByTestId("time-history").click();
  await expect(page.getByTestId("time-picker")).toHaveAttribute("data-mode", "history");
  const url = page.url();
  await page.getByTestId("language-select").click();
  await page.getByTestId("language-select-en-US").click();
  await expect(page.getByTestId("top-ping")).toHaveText(/Ping/);
  await expect(page.getByTestId("top-infra")).toHaveText(/Infra/);
  expect(page.url()).toBe(url);
  await expect(page.getByTestId("time-picker")).toHaveAttribute("data-mode", "history");
  await expect(page.getByTestId("ping-stats").locator("tbody tr")).toHaveCount(2);
  await noTruncation(page, "header nav button");
  await page.getByTestId("time-back-live").click();
  await expect(page.getByTestId("time-picker")).toHaveAttribute("data-mode", "live");
  await ctx.close();
});

test("Infra: WAN RX/TX on one axis, zero traffic vs collection failure, device Ping and uptime tiles", async ({ browser }) => {
  const { ctx, page } = await open(browser, "1080p", "zh-CN");
  await page.goto("/#/infra");
  await expect(page.getByTestId("view-infra")).toBeVisible();
  for (const id of ["wan1", "wan2", "wan3"]) await expect(page.getByTestId(`wan-${id}-chart`).locator("canvas")).toHaveCount(1);
  // The V1 overview's device Ping and uptime stay (network devices and
  // servers), as tiles rather than dials.
  for (const id of ["core:core-1", "dist:dist-1", "stage:stage-l", "server:server-1"]) {
    await expect(page.getByTestId(`device-${id}-rtt`)).toContainText("ms");
    await expect(page.getByTestId(`device-${id}-uptime`)).toContainText(/运行 \d+天/);
  }
  await expect(page.getByTestId("device-dist:dist-4-uptime")).toContainText(/运行 \d+分/);
  await expect(page.locator("[data-testid^=device-fw]")).toHaveCount(0);
  await expect(page.getByTestId("fw-unit-fw1")).toBeVisible();
  await expect(page.getByTestId("fw-unit-fw2")).toBeVisible();
  await expect(page.getByTestId("infra-tunnels")).toBeVisible();
  // Box zoom on a WAN chart → HISTORY range; back to LIVE.
  const chart = page.getByTestId("wan-wan1-chart").locator(".u-over");
  const b = await chart.boundingBox();
  if (!b) throw new Error("no chart");
  await page.mouse.move(b.x + b.width * 0.3, b.y + b.height / 2);
  await page.mouse.down();
  await page.mouse.move(b.x + b.width * 0.6, b.y + b.height / 2, { steps: 5 });
  await page.mouse.up();
  await expect(page.getByTestId("time-picker")).toHaveAttribute("data-mode", "history");
  await expect(page.getByTestId("time-range-text")).toBeVisible();
  await page.getByTestId("time-back-live").click();
  await shot(page, "infra-1080p-zh-CN", true);

  await page.goto("/#/infra?scenario=zeroTraffic");
  await expect(page.getByTestId("wan-wan1-zero")).toBeVisible();
  await expect(page.getByTestId("wan-wan1-chart")).toHaveAttribute("data-failed", "false");
  await expect(page.getByTestId("wan-wan1-rx")).toContainText("0.00 bps");
  await page.goto("/#/infra?scenario=sourceDown");
  await expect(page.getByTestId("wan-wan1-chart")).toHaveAttribute("data-failed", "true");
  await expect(page.getByTestId("wan-wan1-zero")).toHaveCount(0);
  await expect(page.getByTestId("wan-wan1-rx")).toContainText("—");
  await expect(page.getByTestId("device-core:core-1-uptime")).toContainText("—");
  await expect(page.getByTestId("status-strip")).toBeVisible();
  await page.goto("/#/infra?scenario=singleIsp");
  await expect(page.getByTestId("wan-wan2")).toHaveCount(0);
  await page.goto("/#/infra?scenario=singleFw");
  await expect(page.getByTestId("fw-unit-fw2")).toHaveCount(0);
  await page.goto("/#/infra?scenario=remoteObOff");
  await expect(page.getByTestId("remote-ob-off")).toBeVisible();
  await ctx.close();
});

test("Ping: V1 groups and 5/4/1 columns, compare at most 4, Custom DNS generations, lost vs missing", async ({ browser }) => {
  for (const [size, cols] of [["1080p", 5], ["mobile", 1]] as const) {
    const { ctx, page } = await open(browser, size, "en-US");
    await page.goto("/#/ping");
    const tpl = await page.locator(".ping-wall").first().evaluate((e) => getComputedStyle(e).gridTemplateColumns.split(" ").length);
    expect(tpl).toBe(cols);
    await noOverflow(page, false);
    if (size === "1080p") {
      for (const g of ["Core", "FW", "FWUnit", "ISP", "Stage", "Dist", "Server", "AP", "Custom"]) await expect(page.getByTestId(`ping-section-${g}`)).toBeVisible();
      for (const id of ["core:core-1", "core:core-2", "fw:fw-vip", "fw-unit:fw-1"]) await page.getByTestId(`ping-card-${id}`).click();
      await expect(page.getByTestId("ping-stats").locator("tbody tr")).toHaveCount(4);
      // A fifth target cannot join the comparison (V1 maxCompared = 4).
      await expect(page.getByTestId("ping-card-isp:wan1-gw")).toBeDisabled();
      await expect(page.getByTestId("dns-generations").locator("tbody tr")).toHaveCount(2);
      await shot(page, "ping-1080p-en-US", true);
      await page.goto("/#/ping?scenario=ispFault");
      await expect(page.getByTestId("ping-card-isp:wan2-gw")).toHaveAttribute("data-reading", "lost");
      await page.goto("/#/ping?scenario=sourceDown");
      await expect(page.getByTestId("ping-card-core:core-1")).toHaveAttribute("data-reading", "unknown");
    }
    await ctx.close();
  }
  const { ctx, page } = await open(browser, "1440p", "en-US");
  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto("/#/ping");
  expect(await page.locator(".ping-wall").first().evaluate((e) => getComputedStyle(e).gridTemplateColumns.split(" ").length)).toBe(4);
  await ctx.close();
});

test("tournament screens: V1 layouts, team order, every seat trend, anomalies in place, one screen at 1080p/1440p/4K", async ({ browser }) => {
  for (const lang of ["zh-CN", "en-US"] as const) {
    for (const size of ["1080p", "1440p", "4k"] as const) {
      const { ctx, page } = await open(browser, size, lang);
      for (const [id, rows] of Object.entries(V1_LAYOUTS)) {
        await page.goto(`/#/screen/tournament?layout=${id}&scenario=playerLoss&lang=${lang}`);
        const screen = page.getByTestId("tournament-screen");
        await expect(screen).toHaveAttribute("data-layout", id);
        await expect(page.getByTestId("time-picker")).toHaveCount(0);
        for (const [ri, row] of rows.entries()) {
          const order = await page.getByTestId(`screen-row-${ri}`).locator("[data-testid^=team-]:not([data-testid$=-chart])").evaluateAll((els) => els.map((e) => Number(e.getAttribute("data-testid")?.slice(5))));
          expect(order).toEqual(row);
        }
        const size1 = id === "match-5v5" ? 5 : id === "tournament-6" ? 3 : 4;
        const teams = rows.flat().length;
        await expect(page.locator("li[data-testid^=seat-]")).toHaveCount(teams * size1);
        // Seat trends plus one WAN traffic chart per line (3 lines).
        await expect(screen.getByTestId("screen-traffic").locator("canvas")).toHaveCount(3);
        await expect(screen.locator("[data-testid^=team-] canvas")).toHaveCount(id === "match-5v5" ? 10 : teams);
        // Every seat shows its address; no switch Ping or uptime on this screen.
        await expect(screen.locator("[data-testid$=-ip]")).toHaveCount(teams * size1);
        await expect(screen.getByTestId("infra-device-ping")).toHaveCount(0);
        await expect(screen).not.toContainText(/运行|uptime|Up \d/i);
        await noOverflow(page, true);
        await noTruncation(page, "[data-testid=screen-title], [data-testid$=-ip]");
        await shot(page, `screen-tournament-${id}-${size}-${lang}`);
      }
      await ctx.close();
    }
  }
  // Anomalies keep their position: same order with and without loss.
  const { ctx, page } = await open(browser, "1080p", "zh-CN");
  await page.goto("/#/screen/tournament?layout=tournament-64-2layer");
  await expect(page.locator("li[data-testid^=seat-]")).toHaveCount(64);
  const normal = await page.locator("li[data-testid^=seat-]").evaluateAll((e) => e.map((x) => x.getAttribute("data-testid")));
  await page.goto("/#/screen/tournament?layout=tournament-64-2layer&scenario=playerLoss");
  await expect(page.locator("li[data-testid^=seat-]")).toHaveCount(64);
  await expect(page.locator("li[data-testid^=seat-][data-state=critical], li[data-testid^=seat-][data-state=degraded]").first()).toBeVisible();
  const lossy = await page.locator("li[data-testid^=seat-]").evaluateAll((e) => e.map((x) => x.getAttribute("data-testid")));
  expect(lossy).toEqual(normal);
  // V1: a seat opens the latency analysis for that team/seat (address shown).
  await expect(page.getByTestId("seat-1-1-ip")).toHaveText("192.0.2.101");
  await page.goto("/#/screen/tournament?layout=tournament-6&scenario=playerLoss");
  await expect(page.getByTestId("seat-5-2-ip")).toHaveText("192.0.2.114");
  await page.getByTestId("seat-5-2-link").click();
  await expect(page.getByTestId("view-diagnostics")).toBeVisible();
  await expect(page.getByTestId("diag-team")).toHaveValue("5");
  await expect(page.getByTestId("diag-seat")).toHaveValue("2");
  await expect(page.getByTestId("diag-address")).toContainText("192.0.2.114");
  await expect(page.getByTestId("diag-chart").locator("canvas")).toHaveCount(1);
  // The screen's own language: the operator stays zh-CN.
  await page.goto("/#/screen/tournament?layout=match-5v5&lang=en-US");
  await expect(page.getByTestId("screen-title")).toHaveText("5v5 match");
  await page.goto("/#/event");
  await expect(page.getByTestId("top-event")).toHaveText(/赛事监控/);
  await ctx.close();
});

test("event view is read-only for referees: it shows the applied layout; fullscreen and Kiosk follow; no layout or order controls", async ({ browser }) => {
  const { ctx, page } = await open(browser, "1080p", "zh-CN");
  const detail = await (await page.request.get("/api/v2/workspaces/demo")).json();
  const configured: string = detail.data.stage_layout;
  expect(Object.keys(V1_LAYOUTS)).toContain(configured);
  await page.goto("/#/event");
  await expect(page.getByTestId("event-configured")).toBeVisible();
  await expect(page.getByTestId("tournament-screen")).toHaveAttribute("data-layout", configured);
  // No configuration on the referees' page, even for an administrator.
  for (const id of ["event-edit-order", "event-change-layout", "team-order-editor", "event-preview"]) await expect(page.getByTestId(id)).toHaveCount(0);
  await expect(page.locator("[data-testid^=layout-]")).toHaveCount(0);
  await expect(page.getByTestId("open-screen-tournament")).not.toHaveAttribute("href", /layout=/);
  // A fullscreen screen without an explicit layout follows the event layout.
  await page.goto("/#/screen/tournament?ws=demo");
  await expect(page.getByTestId("tournament-screen")).toHaveAttribute("data-layout", configured);
  await ctx.close();
  // A viewer sees the event layout and has no 本场布局 tab in 管理.
  const v = await open(browser, "1080p", "zh-CN", "view");
  await v.page.goto("/#/event");
  await expect(v.page.getByTestId("event-configured")).toBeVisible();
  await v.page.goto("/#/admin?tab=stage");
  await expect(v.page.getByTestId("nav-stage")).toHaveCount(0);
  await expect(v.page.getByTestId("stage-setup")).toHaveCount(0);
  await v.ctx.close();
});

test("pre-match check: referees see whether every seat is on the LAN (port description → link → address → Ping), in stage order", async ({ browser }) => {
  const { ctx, page } = await open(browser, "1080p", "zh-CN");
  const layout = (await (await page.request.get("/api/v2/workspaces/demo")).json()).data.stage_layout as string;
  const total = V1_LAYOUTS[layout].flat().length * (layout === "match-5v5" ? 5 : layout === "tournament-6" ? 3 : 4);
  await page.goto("/#/event");
  await page.getByTestId("event-mode-precheck").click();
  await expect(page).toHaveURL(/mode=precheck/);
  const board = page.getByTestId("precheck");
  await expect(board).toHaveAttribute("data-total", String(total));
  await expect(board).toHaveAttribute("data-ready", String(total));
  await expect(page.getByTestId("precheck-verdict")).toHaveText("全部座位已接入，可以开赛");
  await expect(page.getByTestId("precheck-problems")).toHaveCount(0);
  // Teams in the stage order of the event layout.
  const order = await page.getByTestId("precheck-row-0").locator("[data-testid^=precheck-team-]").evaluateAll((els) => els.map((e) => Number(e.getAttribute("data-testid")?.split("-")[2])));
  expect(order).toEqual(V1_LAYOUTS[layout][0]);
  await shot(page, "event-precheck-ready");

  // Not everyone plugged in yet: each seat says why, with its port.
  await page.goto("/#/event?mode=precheck&scenario=preMatch");
  await expect(page.getByTestId("precheck-verdict")).toContainText("个座位未就绪");
  const problems = page.locator("[data-testid^=precheck-problem-]");
  const n = await problems.count();
  expect(n).toBeGreaterThan(0);
  await expect(board).toHaveAttribute("data-ready", String(total - n));
  for (const r of ["link_down", "no_address", "no_port"]) {
    expect(await page.locator(`[data-testid^=precheck-seat-][data-readiness=${r}]`).count()).toBeGreaterThan(0);
  }
  const down = page.locator("[data-testid^=precheck-seat-][data-readiness=link_down]").first();
  const id = (await down.getAttribute("data-testid"))?.replace("precheck-seat-", "") ?? "";
  await expect(page.getByTestId(`precheck-problem-${id}`)).toContainText("网线未连接");
  await expect(page.getByTestId(`precheck-problem-${id}`)).toContainText(`team ${id}`);
  await noOverflow(page, false);
  await shot(page, "event-precheck-prematch");
  // Back to the live screen.
  await page.getByTestId("event-mode-live").click();
  await expect(page.getByTestId("tournament-screen")).toBeVisible();
  await ctx.close();
  // A viewer (referee account without configuration rights) has the check too.
  const v = await open(browser, "1080p", "en-US", "view");
  await v.page.goto("/#/event?mode=precheck&scenario=preMatch");
  await expect(v.page.getByTestId("precheck-summary")).toContainText("Connected");
  await v.ctx.close();
});

test("event layout and team positions are set in 管理 → 本场布局 (all layouts, 5v5 included): draft → pre-flight → apply; event view, fullscreen and Kiosk follow", async ({ browser }) => {
  const { ctx, page } = await open(browser, "1080p", "zh-CN");
  const original = (await (await page.request.get("/api/v2/workspaces/demo")).json()).data.stage_layout as string;
  const rowOrder = (p: Page, ri: number, scope = "") =>
    p.locator(`${scope} [data-testid=screen-row-${ri}]`).locator("[data-testid^=team-]:not([data-testid$=-chart])").evaluateAll((els) => els.map((e) => Number(e.getAttribute("data-testid")?.slice(5))));
  const applyDraft = async () => {
    await expect(page).toHaveURL(/#\/admin\?tab=config&draft=/);
    await expect(page.getByTestId("diff-table")).toContainText("/bigscreen/");
    await page.getByTestId("run-preflight").click();
    await expect(page.getByTestId("preflight-result")).toHaveAttribute("data-ok", "true");
    await page.getByTestId("apply").click();
    await expect(page.getByTestId("tracked-operation")).toHaveAttribute("data-state", "applied", { timeout: 30_000 });
  };
  const setStage = async (layoutId: string, edit: (ed: ReturnType<Page["getByTestId"]>) => Promise<void>) => {
    await page.goto("/#/admin?tab=stage");
    await expect(page.getByTestId("stage-setup")).toBeVisible();
    await page.getByTestId(`stage-layout-${layoutId}`).click();
    const ed = page.getByTestId("team-order-editor");
    await expect(ed).toHaveAttribute("data-layout", layoutId);
    await edit(ed);
    await shot(page, `admin-stage-${layoutId}`);
    await ed.getByTestId("order-save").click();
    await applyDraft();
  };

  // 5v5 can be the event layout, with the two sides swapped; the preview
  // in 管理 shows the order before it is saved.
  await setStage("match-5v5", async (ed) => {
    await ed.getByTestId("order-slot-0-0").selectOption("2");
    await expect(ed.getByTestId("order-slot-0-1")).toHaveValue("1"); // swapped, still a permutation
    await expect.poll(() => rowOrder(page, 0, "[data-testid=stage-preview]")).toEqual([2, 1]);
  });
  let detail = (await (await page.request.get("/api/v2/workspaces/demo")).json()).data;
  expect(detail.stage_layout).toBe("match-5v5");
  expect(detail.stage_groups).toEqual([[2, 1]]);
  await page.goto("/#/event");
  await expect(page.getByTestId("tournament-screen")).toHaveAttribute("data-layout", "match-5v5");
  await expect.poll(() => rowOrder(page, 0)).toEqual([2, 1]);

  // A 64-team arrangement decided on site: rows keep their physical sizes;
  // the order inside them follows the draft, and reset restores V1 order.
  await setStage("tournament-64-233", async (ed) => {
    await ed.getByTestId("order-slot-2-0").selectOption("4");
    await ed.getByTestId("order-reset").click();
    await expect(ed.getByTestId("order-slot-2-0")).toHaveValue("1");
    await ed.getByTestId("order-slot-2-0").selectOption("4");
    await ed.getByTestId("order-slot-0-0").selectOption("16");
  });
  detail = (await (await page.request.get("/api/v2/workspaces/demo")).json()).data;
  const want = [[16, 12, 13, 14, 15, 11], [5, 6, 7, 8, 9, 10], [4, 2, 3, 1]];
  expect(detail.stage_layout).toBe("tournament-64-233");
  expect(detail.stage_groups).toEqual(want);
  for (const url of ["/#/event", "/#/screen/tournament?ws=demo"]) {
    await page.goto(url);
    await expect(page.getByTestId("tournament-screen")).toHaveAttribute("data-layout", "tournament-64-233");
    for (const [ri, row] of want.entries()) await expect.poll(() => rowOrder(page, ri)).toEqual(row);
  }
  await shot(page, "event-referee-233-custom");
  // Reopening 管理 → 本场布局 starts from the applied order; another layout
  // starts from its physical order; discarding returns to the applied one.
  await page.goto("/#/admin?tab=stage");
  await expect(page.getByTestId("order-slot-0-0")).toHaveValue("16");
  await expect(page.getByTestId("order-save")).toBeDisabled();
  await page.getByTestId("stage-layout-tournament-64-332").click();
  await expect(page.getByTestId("order-slot-0-0")).toHaveValue("13");
  await page.getByTestId("order-discard").click();
  await expect(page.getByTestId("team-order-editor")).toHaveAttribute("data-layout", "tournament-64-233");
  await expect(page.getByTestId("order-slot-0-0")).toHaveValue("16");
  // Unsaved positions: leaving the tab asks first.
  await page.getByTestId("order-slot-1-0").selectOption("6");
  page.once("dialog", (d) => void d.dismiss());
  await page.getByTestId("nav-config").click();
  await expect(page.getByTestId("stage-setup")).toBeVisible();
  await page.getByTestId("order-discard").click();
  await expect(page.getByTestId("order-slot-1-0")).toHaveValue("5");
  await page.getByTestId("nav-config").click();
  await expect(page.getByTestId("config-page")).toBeVisible();

  const csrf = await page.evaluate(() => sessionStorage.getItem("monitor.csrf"));
  const issued = await page.request.post("/api/v2/workspaces/demo/kiosk-credentials", { data: { ttl_seconds: 3600 }, headers: { "X-CSRF-Token": csrf ?? "" } });
  const token = (await issued.json()).data.token as string;
  const kctx = await browser.newContext({ locale: "zh-CN" });
  const kiosk = await kctx.newPage();
  await kiosk.goto(`/#kiosk=${token}`);
  await expect(kiosk.getByTestId("tournament-screen")).toHaveAttribute("data-layout", "tournament-64-233");
  for (const [ri, row] of want.entries()) await expect.poll(() => rowOrder(kiosk, ri)).toEqual(row);
  await kctx.close();

  // Restore the layout the other tests expect, in its physical order.
  await setStage(original, async (ed) => {
    await ed.getByTestId("order-reset").click();
  });
  await ctx.close();
});

test("infra and Ping fullscreen screens: no navigation, LIVE locked, no overflow; no layout jump on live updates", async ({ browser }) => {
  for (const lang of ["zh-CN", "en-US"] as const) {
    for (const size of ["1080p", "1440p", "4k"] as const) {
      const { ctx, page } = await open(browser, size, lang);
      for (const kind of ["infra", "ping"]) {
        await page.goto(`/#/screen/${kind}?lang=${lang}`);
        await expect(page.getByTestId(`screen-${kind}`)).toBeVisible();
        await expect(page.getByTestId("top-infra")).toHaveCount(0);
        await noOverflow(page, false);
        await shot(page, `screen-${kind}-${size}-${lang}`);
      }
      await ctx.close();
    }
  }
  const { ctx, page } = await open(browser, "1080p", "zh-CN");
  await page.goto("/#/screen/infra");
  await expect(page.getByTestId("infra-firewall")).toBeVisible();
  await expect(page.locator("[data-testid^=wan-wan][data-testid$=-chart] canvas").first()).toBeVisible();
  const boxes = async () => page.locator("[data-testid^=wan-wan][data-testid$=-chart], [data-testid=infra-firewall]").evaluateAll((els) => els.map((e) => e.getBoundingClientRect().toJSON()));
  const before = await boxes();
  expect(before.length).toBeGreaterThan(1);
  await page.waitForTimeout(4500); // two replay ticks
  expect(await boxes()).toEqual(before);
  await ctx.close();
});

test("topology: URL-selected Inspector, port attribution evidence, resize, mobile fullscreen detail", async ({ browser }) => {
  const { ctx, page } = await open(browser, "1080p", "en-US");
  await page.goto("/#/topology?node=core1");
  await expect(page.getByTestId("inspector-switch")).toBeVisible();
  await expect(page.getByTestId("inspector-title")).toHaveText("CORE-1");
  await page.goto("/#/topology?edge=e-dist1");
  await expect(page.getByTestId("inspector-port")).toBeVisible();
  await expect(page.getByTestId("inspector-port-fingerprint")).not.toBeEmpty();
  await expect(page.getByTestId("inspector-port")).toContainText("Device ID");
  const w0 = (await page.getByTestId("inspector").boundingBox())?.width ?? 0;
  const h = await page.getByTestId("inspector-resize").boundingBox();
  if (!h) throw new Error("no handle");
  await page.mouse.move(h.x + h.width / 2, h.y + 40);
  await page.mouse.down();
  await page.mouse.move(h.x - 120, h.y + 40, { steps: 4 });
  await page.mouse.up();
  expect((await page.getByTestId("inspector").boundingBox())?.width ?? 0).toBeGreaterThan(w0 + 60);
  await page.getByTestId("topo-locate").fill("Stage-R");
  await page.getByTestId("topo-locate").press("Enter");
  await expect(page).toHaveURL(/node=stage1/);
  await shot(page, "topology-1080p-en-US");
  await page.getByTestId("inspector-close").click();
  await expect(page.getByTestId("inspector")).toHaveCount(0);
  await ctx.close();

  const m = await open(browser, "mobile", "zh-CN");
  await m.page.goto("/#/topology?node=fw");
  const box = await m.page.getByTestId("inspector").boundingBox();
  expect(box?.width).toBe(390);
  await shot(m.page, "topology-mobile-zh-CN");
  await m.ctx.close();
});

test("health shows N/A for what is not implemented; control keeps the configuration UI; restricted hides control", async ({ browser }) => {
  const { ctx, page } = await open(browser, "1080p", "zh-CN");
  await page.goto("/#/health");
  await expect(page.getByTestId("health-apPing")).toContainText("N/A");
  await expect(page.getByTestId("health-syslog")).toContainText("N/A");
  await page.goto("/#/health?scenario=sourceDown");
  await expect(page.getByTestId("health-sampleAge")).toHaveAttribute("data-state", "critical");
  await expect(page.getByTestId("health-reasons")).toContainText("SNMP");
  await page.goto("/#/admin");
  await expect(page.getByTestId("nav-config")).toBeVisible();
  await expect(page.getByTestId("active-revision")).toBeVisible();
  await page.getByTestId("nav-import").click();
  await expect(page.getByTestId("control-import")).toBeVisible();
  await page.goto("/#/infra?scenario=restricted");
  await expect(page.getByTestId("top-admin")).toHaveCount(0);
  await ctx.close();
  // A viewer has no configuration entries (server-enforced roles).
  const v = await open(browser, "1080p", "zh-CN", "view");
  await v.page.goto("/#/admin");
  await expect(v.page.getByTestId("nav-config")).toHaveCount(0);
  await expect(v.page.getByTestId("nav-import")).toHaveCount(0);
  await v.ctx.close();
});

test("bilingual screenshots of every view at 1080p, 1440p, 4K and mobile", async ({ browser }) => {
  test.skip(!SHOTS, "screenshots only with E2E_SCREENSHOTS");
  test.setTimeout(600_000);
  for (const lang of ["zh-CN", "en-US"] as const) {
    for (const size of ["1080p", "1440p", "4k", "mobile"] as const) {
      const { ctx, page } = await open(browser, size, lang);
      for (const [name, path] of [
        ["event", "/#/event"],
        ["event-precheck", "/#/event?mode=precheck&scenario=preMatch"],
        ["admin-stage", "/#/admin?tab=stage"],
        ["infra", "/#/infra"],
        ["ping", "/#/ping?sel=core:core-1,isp:wan1-gw"],
        ["topology", "/#/topology?edge=e-dist1"],
        ["diag", "/#/diag"],
        ["admin", "/#/admin"],
        ["health", "/#/health?scenario=stale"],
      ] as const) {
        await page.goto(path);
        await page.waitForTimeout(400);
        await noOverflow(page, false);
        await shot(page, `${name}-${size}-${lang}`, size === "mobile");
      }
      await ctx.close();
    }
  }
});
