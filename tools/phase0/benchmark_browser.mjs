import { spawn } from "node:child_process";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { once } from "node:events";
import { setTimeout as delay } from "node:timers/promises";

const [chrome, port] = process.argv.slice(2);
if (!chrome || !/^\d{1,5}$/.test(port ?? "") || +port < 1 || +port > 65535) {
  throw Error("Usage: node benchmark_browser.mjs <Chromium binary> <local port>");
}
const origin = "http://127.0.0.1:" + port;
const fixture = await fetch(origin + "/platform-api/health", {
  signal: AbortSignal.timeout(2000), redirect: "error"
});
await fixture.body?.cancel();
if (!fixture.ok || fixture.headers.get("X-Monitor-Phase0-Fixture") !== "v1") {
  throw Error("Browser timing requires the Phase 0 fixture server");
}
const profile = await mkdtemp(join(tmpdir(), "monitor-phase0-"));
const child = spawn(chrome, [
  "--headless", "--no-first-run", "--no-default-browser-check",
  "--disable-background-networking", "--disable-component-update",
  "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE localhost, EXCLUDE 127.0.0.1",
  "--no-proxy-server", "--remote-debugging-address=127.0.0.1",
  "--remote-debugging-port=0", "--user-data-dir=" + profile, "about:blank"
], {stdio: "ignore", windowsHide: true});
const childResult = once(child, "exit").catch(() => []);
let startupError;
child.on("error", error => { startupError = error.code; });
let socket;
const LIMIT = 10000;
const blocked = {requests: 0};
try {
  const startup = Date.now() + LIMIT;
  let debuggerPort;
  while (Date.now() < startup && !debuggerPort && !startupError && child.exitCode === null) {
    const active = await readFile(join(profile, "DevToolsActivePort"), "utf8").catch(() => "");
    debuggerPort = active.split("\n")[0].trim();
    if (!debuggerPort) await delay(50);
  }
  if (!/^\d+$/.test(debuggerPort ?? "")) throw Error("Browser debugging endpoint unavailable (" + (startupError ?? child.exitCode ?? "timeout") + ")");
  const reply = await fetch("http://127.0.0.1:" + debuggerPort + "/json/list",
                            {signal: AbortSignal.timeout(2000), redirect: "error"});
  const target = (await reply.json()).find(item => item.type === "page");
  if (!target) throw Error("No browser page");
  const debug = new URL(target.webSocketDebuggerUrl);
  if (debug.protocol !== "ws:" || debug.hostname !== "127.0.0.1" || debug.port !== debuggerPort) {
    throw Error("Unexpected browser debugging endpoint");
  }
  socket = new WebSocket(debug);
  // Close the socket on failure or completion. WebSocket setup errors and
  // lost commands have separate bounded timers.
  await new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(Error("Browser connection timeout")), 3000);
    socket.addEventListener("open", () => { clearTimeout(timer); resolve(); }, {once:true});
    socket.addEventListener("error", () => { clearTimeout(timer); reject(Error("Browser connection failed")); }, {once:true});
  });
  let id = 0;
  const pending = new Map();
  const command = (method, params = {}) => new Promise((resolve, reject) => {
    const key = ++id;
    const timer = setTimeout(() => { pending.delete(key); reject(Error("Timeout: " + method)); }, 3500);
    pending.set(key, message => {
      clearTimeout(timer);
      if (message.error) reject(Error("CDP: " + method));
      else resolve(message.result);
    });
    socket.send(JSON.stringify({id: key, method, params}));
  });
  let interceptionFailed = false;
  socket.addEventListener("message", event => {
    const msg = JSON.parse(event.data);
    if (pending.has(msg.id)) {
      const finished = pending.get(msg.id);
      pending.delete(msg.id);
      finished(msg);
    } else if (msg.method === "Fetch.requestPaused") {
      const {requestId, request} = msg.params;
      const allowed = new URL(request.url).origin === origin && request.method === "GET";
      if (!allowed) blocked.requests++;
      const operation = allowed ? "Fetch.continueRequest" : "Fetch.failRequest";
      command(operation, allowed ? {requestId} : {requestId, errorReason: "BlockedByClient"})
        .catch(() => { interceptionFailed = true; });
    }
  });
  await command("Page.enable");
  await command("Network.enable");
  await command("Network.setCacheDisabled", {cacheDisabled:true});
  await command("Network.setBypassServiceWorker", {bypass:true});
  await command("Fetch.enable", {patterns:[{urlPattern:"*"}]});
  const pages = [];
  for (const path of ["/", "/infra", "/ping"]) {
    const url = origin + path;
    const result = await command("Page.navigate", {url});
    if (result.errorText) throw Error("Navigation failed for " + path);
    const started = Date.now();
    let timing;
    while (!timing && Date.now() - started < LIMIT) {
      const expression = "(() => {const n=performance.getEntriesByType('navigation')[0];" +
        "return location.href===" + JSON.stringify(url) + " && n?.loadEventEnd ? " +
        "{status:n.responseStatus, dom_content_loaded_ms:n.domContentLoadedEventEnd, load_ms:n.loadEventEnd, ttfb_ms:n.responseStart, " +
        "resource_count:performance.getEntriesByType('resource').length} : null})()";
      const measured = await command("Runtime.evaluate", {expression, returnByValue:true});
      timing = measured.result.value;
      if (!timing) await delay(100);
    }
    if (!timing || interceptionFailed) throw Error("Browser measurement failed for " + path);
    if (timing.status !== 200) throw Error("Unexpected HTTP status for " + path + ": " + timing.status);
    pages.push({path, ...timing});
  }
  console.log(JSON.stringify({schema:1, pages, intercepted_nonlocal_or_write:blocked.requests}, null, 2));
} finally {
  socket?.close();
  if (child.exitCode === null && child.signalCode === null) child.kill();
  await Promise.race([childResult, delay(5000)]);
  await rm(profile, {recursive:true, force:true, maxRetries:3, retryDelay:100});
}
