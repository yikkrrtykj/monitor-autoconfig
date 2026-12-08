import { createServer } from "node:net";
import { expect, test, type Page } from "@playwright/test";
import { PASSWORD } from "./server";

async function signInAdminConfig(page: Page) {
  await page.goto("/#/admin?tab=config");
  await page.locator('input[name="username"]').fill("oper");
  await page.locator('input[name="password"]').fill(PASSWORD);
  const prefs = page.waitForResponse((r) => r.url().endsWith("/api/v2/me/preferences") && r.request().method() === "GET");
  await page.getByTestId("login-submit").click();
  await prefs;
  await expect(page.getByTestId("signed-in")).toBeVisible();
  await expect(page.getByTestId("config-page")).toBeVisible();
}

async function setLanguage(page: Page, lang: "zh-CN" | "en-US") {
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
}

async function selectDhcpKind(page: Page, kind: "disabled" | "cisco_ssh" | "cisco_telnet" | "kea") {
  await page.getByTestId("dhcp-kind").click();
  await page.getByTestId(`dhcp-kind-${kind}`).click();
}

async function unusedLoopbackPort(): Promise<number> {
  return await new Promise((resolve, reject) => {
    const srv = createServer();
    srv.on("error", reject);
    srv.listen(0, "127.0.0.1", () => {
      const addr = srv.address();
      const port = typeof addr === "object" && addr ? addr.port : 0;
      srv.close(() => resolve(port));
    });
  });
}

test("Config DHCP SSH conditional form, write-only secrets, preflight/apply, and Diagnostics SSH view in zh-CN and en-US", async ({ browser }) => {
  const port = await unusedLoopbackPort();
  const hostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl";
  const secretPw = "E2E-WRITEONLY-SSH-PW";

  const ctx = await browser.newContext({ locale: "en-US", viewport: { width: 1440, height: 900 } });
  const page = await ctx.newPage();
  try {
    await signInAdminConfig(page);
    await setLanguage(page, "en-US");
    await page.getByTestId("new-draft").click();
    await expect(page.getByTestId("config-dhcp-section")).toBeVisible();

    // Conditional field transitions across Kea, Telnet, and Cisco SSH.
    await selectDhcpKind(page, "kea");
    await expect(page.getByTestId("dhcp-url")).toBeVisible();
    await expect(page.getByTestId("dhcp-ssh-host-key")).toHaveCount(0);

    await selectDhcpKind(page, "cisco_telnet");
    await expect(page.getByTestId("dhcp-address")).toBeVisible();
    await expect(page.getByTestId("dhcp-port")).toHaveAttribute("placeholder", "23");
    await expect(page.getByTestId("dhcp-ssh-host-key")).toHaveCount(0);

    await selectDhcpKind(page, "cisco_ssh");
    await expect(page.getByTestId("dhcp-port")).toHaveAttribute("placeholder", "22");
    await expect(page.getByTestId("dhcp-ssh-host-key")).toBeVisible();
    await expect(page.getByTestId("dhcp-config-probe-hostkey")).toBeVisible();
    await expect(page.getByTestId("dhcp-ssh-legacy")).toBeVisible();
    await expect(page.getByTestId("dhcp-ssh-legacy")).not.toBeChecked();

    await page.getByTestId("dhcp-address").fill("127.0.0.1");
    await page.getByTestId("dhcp-port").fill(String(port));
    await page.getByTestId("dhcp-username").fill("netops");
    await page.getByTestId("dhcp-password").fill(secretPw);
    await page.getByTestId("dhcp-ssh-host-key").fill(hostKey);

    // Plaintext secret is write-only and must never enter the JSON draft editor or redacted diff.
    const bodyTextBeforeSave = await page.getByTestId("draft-body").inputValue();
    expect(bodyTextBeforeSave).not.toContain(secretPw);

    await page.getByTestId("save-draft").click();
    await expect(page.getByTestId("draft-dirty")).toHaveCount(0);
    await expect(page.getByTestId("dhcp-password")).toHaveValue("");
    const bodyTextAfterSave = await page.getByTestId("draft-body").inputValue();
    expect(bodyTextAfterSave).not.toContain(secretPw);
    expect(bodyTextAfterSave).toContain('"kind": "cisco_ssh"');
    const diffText = await page.getByTestId("diff-table").innerText();
    expect(diffText).not.toContain(secretPw);

    await page.getByTestId("run-preflight").click();
    await expect(page.getByTestId("preflight-result")).toHaveAttribute("data-ok", "true");
    await page.getByTestId("apply").click();
    await expect(page.getByTestId("tracked-operation")).toHaveAttribute("data-state", "applied");

    // Verify Diagnostics panel renders Cisco SSH + trusted Host Key badge in en-US and zh-CN.
    await page.goto("/#/diag");
    await expect(page.getByTestId("dhcp-kind")).toContainText("Cisco IOS (SSH)");
    await expect(page.getByTestId("dhcp-ssh-hostkey-status")).toHaveAttribute("data-status", "trusted");

    await setLanguage(page, "zh-CN");
    await expect(page.getByTestId("dhcp-kind")).toContainText("Cisco IOS（SSH）");
    await expect(page.getByTestId("dhcp-ssh-hostkey-status")).toHaveAttribute("data-status", "trusted");
    await expect(page.getByTestId("dhcp-ssh-hostkey-status")).toContainText("主机公钥已信任");
  } finally {
    // Restore demo workspace DHCP back to unconfigured so other E2E specs see clean fixture defaults.
    await page.goto("/#/admin?tab=config");
    if ((await page.getByTestId("new-draft").count()) > 0) {
      await page.getByTestId("new-draft").click();
      await selectDhcpKind(page, "disabled");
      await page.getByTestId("save-draft").click();
      await expect(page.getByTestId("draft-dirty")).toHaveCount(0);
      await page.getByTestId("run-preflight").click();
      await expect(page.getByTestId("preflight-result")).toHaveAttribute("data-ok", "true");
      await page.getByTestId("apply").click();
      await expect(page.getByTestId("tracked-operation")).toHaveAttribute("data-state", "applied");
    }
    await ctx.close();
  }
});
