import { defineConfig, devices } from "@playwright/test";

// C12: real Go binary (cmd/monitor) over HTTP with SQLite in a temporary
// directory, serving the embedded web/dist/app build (see e2e/server.ts).
export default defineConfig({
  testDir: "e2e",
  timeout: 60_000,
  fullyParallel: false,
  workers: 1,
  reporter: [["list"]],
  globalSetup: "./e2e/global-setup.ts",
  globalTeardown: "./e2e/global-teardown.ts",
  use: { baseURL: process.env.E2E_BASE_URL ?? "http://127.0.0.1:18191", trace: "off", ...devices["Desktop Chrome"], viewport: { width: 1440, height: 900 } },
  projects: [{ name: "chromium" }],
});
