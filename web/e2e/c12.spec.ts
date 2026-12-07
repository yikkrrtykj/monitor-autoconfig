import { expect, test, type Page, type Browser } from "@playwright/test";
import { mkdirSync } from "node:fs";
import { PASSWORD } from "./server";

const SHOTS = process.env.E2E_SCREENSHOTS;
if (SHOTS) mkdirSync(SHOTS, { recursive: true });
async function shot(page: Page, name: string) {
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/${name}.png`, fullPage: true });
}

async function signIn(page: Page, user: string) {
  // V2.0-D: monitoring views are the landing page; configuration lives in
  // the Admin view.
  await page.goto("/#/admin");
  await page.locator('input[name="username"]').fill(user);
  await page.locator('input[name="password"]').fill(PASSWORD);
  await page.getByTestId("login-submit").click();
  await expect(page.getByTestId("signed-in")).toBeVisible();
}

async function chooseLanguage(page: Page, lang: "zh-CN" | "en-US") {
  await page.getByTestId("language-select").click();
  await page.getByTestId(`language-select-${lang}`).click();
}

async function newContext(browser: Browser, locale: string) {
  return browser.newContext({ locale, viewport: { width: 1440, height: 900 }, deviceScaleFactor: SHOTS ? 2 : 1 });
}

test("first visit follows the browser language; zh* → zh-CN, en* → en-US, other → zh-CN", async ({ browser }) => {
  for (const [locale, label] of [["zh-TW", "登录"], ["en-GB", "Sign in"], ["fr-FR", "登录"]] as const) {
    const ctx = await newContext(browser, locale);
    const page = await ctx.newPage();
    await page.goto("/");
    await expect(page.getByTestId("login-submit")).toHaveText(label);
    if (locale === "zh-TW") await shot(page, "login-zh-CN");
    if (locale === "en-GB") await shot(page, "login-en-US");
    await ctx.close();
  }
});

test("the language preference is stored on the server; switching keeps Workspace, tab and draft text", async ({ browser }) => {
  const ctx = await newContext(browser, "zh-CN");
  const page = await ctx.newPage();
  await signIn(page, "oper");
  await expect(page.getByTestId("nav-config")).toHaveText(/配置管理/);
  await page.getByTestId("new-draft").click();
  const body = page.getByTestId("draft-body");
  await expect(body).toBeVisible();
  const edited = (await body.inputValue()).replace(/"event_name": "[^"]*"/, '"event_name": "Language Switch Cup"');
  await body.fill(edited);
  await chooseLanguage(page, "en-US");
  await expect(page.getByTestId("nav-config")).toHaveText(/Configuration/);
  // Unsaved draft text and the current page survive the switch.
  await expect(page.getByTestId("draft-body")).toHaveValue(edited);
  await expect(page.getByTestId("workspace-select")).toBeVisible();
  // Persisted server-side: a reload and a new sign-in keep English.
  await page.reload();
  await expect(page.getByTestId("nav-config")).toHaveText(/Configuration/);
  await page.getByTestId("logout").click();
  await signIn(page, "oper");
  await expect(page.getByTestId("nav-config")).toHaveText(/Configuration/);
  const prefs = await page.request.get("/api/v2/me/preferences");
  expect((await prefs.json()).data.language).toBe("en-US");
  await chooseLanguage(page, "zh-CN");
  await expect(page.getByTestId("nav-config")).toHaveText(/配置管理/);
  await ctx.close();
});

test("configuration transaction through the UI: draft, redacted diff, pre-flight, apply reaches Applied", async ({ browser }) => {
  for (const lang of ["zh-CN", "en-US"] as const) {
    const ctx = await newContext(browser, lang);
    const page = await ctx.newPage();
    await signIn(page, "oper");
    await chooseLanguage(page, lang);
    await page.getByTestId("new-draft").click();
    const body = page.getByTestId("draft-body");
    await expect(body).toBeVisible();
    await body.fill((await body.inputValue()).replace(/"event_name": "[^"]*"/, `"event_name": "E2E ${lang}"`));
    await page.getByTestId("save-draft").click();
    await expect(page.getByTestId("diff-table")).toContainText("/basics/event_name");
    await page.getByTestId("run-preflight").click();
    await expect(page.getByTestId("preflight-result")).toHaveAttribute("data-ok", "true");
    await shot(page, `config-preflight-${lang}`);
    const [applied] = await Promise.all([page.waitForResponse((r) => r.url().endsWith("/config/apply") && r.status() === 202), page.getByTestId("apply").click()]);
    const opId = (await applied.json()).data.operation.id as string;
    // This operation (not an earlier one) reaches Applied.
    await expect(page.locator(`[data-testid="operation"][data-op-id="${opId}"]`)).toHaveAttribute("data-state", "applied", { timeout: 30_000 });
    await shot(page, `config-applied-${lang}`);
    const ws = await (await page.request.get("/api/v2/workspaces/demo")).json();
    expect(ws.data.event_name).toBe(`E2E ${lang}`);
    await ctx.close();
  }
});

test("identity review decision through the UI", async ({ browser }) => {
  const ctx = await newContext(browser, "en-US");
  const page = await ctx.newPage();
  await signIn(page, "oper");
  await page.getByTestId("nav-identity").click();
  const rows = page.getByTestId("review-row");
  await expect(rows.first()).toBeVisible();
  const before = await rows.count();
  await shot(page, "identity-en-US");
  await chooseLanguage(page, "zh-CN");
  await expect(page.getByTestId("nav-identity")).toHaveText(/身份确认/);
  await shot(page, "identity-zh-CN");
  await page.getByTestId("review-decide").first().click();
  await page.getByTestId("decision-select").click();
  await page.getByTestId("decision-select-kept_separate").click();
  await page.getByTestId("decision-confirm").click();
  await expect(rows).toHaveCount(before - 1);
  await ctx.close();
});

test("RBAC: Admin and Operator configure; Viewer and Kiosk cannot; the big screen keeps its own language", async ({ browser }) => {
  const admin = await (await newContext(browser, "en-US")).newPage();
  await signIn(admin, "admin");
  await expect(admin.getByTestId("nav-config")).toBeVisible();
  expect((await admin.request.get("/api/v2/workspaces/demo/config")).status()).toBe(200);

  const viewer = await (await newContext(browser, "zh-CN")).newPage();
  await signIn(viewer, "view");
  await expect(viewer.getByTestId("nav-config")).toHaveCount(0);
  await expect(viewer.getByTestId("nav-identity")).toHaveCount(0);
  for (const path of ["/api/v2/workspaces/demo/config", "/api/v2/workspaces/demo/identity-reviews"]) {
    const r = await viewer.request.get(path);
    expect(r.status()).toBe(403);
    expect((await r.json()).error.code).toBe("forbidden");
  }
  await shot(viewer, "viewer-zh-CN");

  // The admin prefers English; the kiosk screen still follows its own
  // configuration (zh-CN by default).
  const csrf = await admin.evaluate(() => sessionStorage.getItem("monitor.csrf"));
  const issued = await admin.request.post("/api/v2/workspaces/demo/kiosk-credentials", { data: { ttl_seconds: 3600 }, headers: { "X-CSRF-Token": csrf ?? "" } });
  expect(issued.status()).toBe(201);
  const token = (await issued.json()).data.token as string;
  const kiosk = await (await newContext(browser, "en-US")).newPage();
  await kiosk.goto(`/#kiosk=${token}`);
  await expect(kiosk.getByTestId("kiosk-language")).toHaveText("中文");
  expect(kiosk.url()).not.toContain(token);
  expect((await kiosk.request.get("/api/v2/workspaces/demo/config")).status()).toBe(403);
  await shot(kiosk, "kiosk-zh-CN");
});

test("no external request; error codes are language neutral", async ({ browser }) => {
  const ctx = await newContext(browser, "en-US");
  const page = await ctx.newPage();
  const external: string[] = [];
  const csp: string[] = [];
  page.on("console", (m) => {
    if (/Content Security Policy|Refused to/.test(m.text())) csp.push(m.text());
  });
  page.on("request", (r) => {
    if (!r.url().startsWith("http://127.0.0.1:")) external.push(r.url());
  });
  await signIn(page, "oper");
  await page.getByTestId("nav-identity").click();
  await page.getByTestId("nav-settings").click();
  expect(external).toEqual([]);
  expect(csp).toEqual([]);
  const bad = await page.request.post("/api/v2/auth/login", { data: { username: "oper", password: "wrong" } });
  const body = await bad.json();
  expect(body.error.code).toMatch(/^[a-z_]+$/);
  await ctx.close();
});
