"""真实 Chromium 双语切换与顶栏/总览几何回归（复用生产 DOM/CSS/i18n.js）。"""
import html
import http.server
import json
import mimetypes
import os
import re
import shutil
import socketserver
import subprocess
import threading
import time
import urllib.parse
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]


def _browser():
    for name in ("google-chrome", "chromium", "chromium-browser", "msedge"):
        executable = shutil.which(name)
        if executable:
            return executable
    edge = Path(r"C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe")
    if edge.is_file():
        return str(edge)
    raise RuntimeError("Browser regression requires Chromium or Edge")


@pytest.mark.parametrize("width,height", [(1920, 1080), (1366, 768), (390, 844)])
def test_bilingual_topbar_and_overview_real_browser_geometry(tmp_path, width, height):
    index = (ROOT / "bigscreen/index.html").read_text(encoding="utf-8")
    topbar = re.search(r'<header class="topbar">[\s\S]*?</header>', index).group()
    overview = re.search(r'<section class="infra-overview"[\s\S]*?</section>\s*(?=<section class="panel-grid")', index).group()
    overview = overview.replace(" hidden>", ">", 1)

    css_links = "".join(
        f'<link rel="stylesheet" href="{(ROOT / "bigscreen" / name).as_uri()}">'
        for name in ("style.css", "platform.css", "infra/overview.css", "ping/ping.css")
    )
    i18n_script = f'<script src="{(ROOT / "bigscreen/i18n.js").as_uri()}"></script>'
    page = tmp_path / "bilingual-browser.html"
    page.write_text(
        f'''<!doctype html>
<html lang="zh-CN">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">{css_links}</head>
<body>
<main class="screen infra-mode">{topbar}{overview}</main>
{i18n_script}
<script>
try {{
  const pages = [
    {{ id: "infra", path: "/infra" }},
    {{ id: "ping", path: "/ping" }},
    {{ id: "match-5v5", path: "/match-5v5" }},
    {{ id: "tournament-64-2layer", path: "/tournament-64-2layer" }},
    {{ id: "tournament-64-233", path: "/tournament-64-233" }},
    {{ id: "tournament-64-332", path: "/tournament-64-332" }},
    {{ id: "topology", path: "/topology" }},
    {{ id: "wireless", path: "/wireless" }},
    {{ id: "latency", path: "/latency" }},
    {{ id: "dhcp", path: "/dhcp" }}
  ];
  const nav = document.getElementById("screenNav");
  function renderNav() {{
    nav.innerHTML = pages.map((p, idx) => {{
      const meta = BSI18n.pageMeta(p);
      return `<a class="screen-nav-link${{idx === 0 ? " is-active" : ""}}" href="${{p.path}}">${{meta.label}}</a>`;
    }}).join("");
    document.getElementById("screenTitle").textContent = BSI18n.t("page.infra.title");
    document.getElementById("dateText").textContent = "2026-12-01";
    document.getElementById("timeText").textContent = "12:34:56";
  }}
  BSI18n.init({{ document, location: {{ search: "" }}, storage: null }});
  BSI18n.onChange(renderNav);
  renderNav();

  function measure(label) {{
    const sw = document.getElementById("langSwitch").getBoundingClientRect();
    const clock = document.querySelector(".clock").getBoundingClientRect();
    const zhBtn = document.querySelector('#langSwitch [data-lang="zh-CN"]').getBoundingClientRect();
    const enBtn = document.querySelector('#langSwitch [data-lang="en"]').getBoundingClientRect();
    const overlap = !(sw.right <= clock.left + 1 || clock.right <= sw.left + 1 || sw.bottom <= clock.top + 1 || clock.bottom <= sw.top + 1);
    const overflowX = document.documentElement.scrollWidth - document.documentElement.clientWidth;
    if (overflowX > 1) throw new Error(`${{label}}: horizontal overflow ${{overflowX}}px`);
    if (overlap) throw new Error(`${{label}}: langSwitch overlaps clock`);
    if (sw.right > window.innerWidth + 1 || clock.right > window.innerWidth + 1) {{
      throw new Error(`${{label}}: topbar-right clipped outside viewport`);
    }}
    if (zhBtn.width < 24 || enBtn.width < 24 || zhBtn.height < 20 || enBtn.height < 20) {{
      throw new Error(`${{label}}: langSwitch button too small`);
    }}
    return {{
      lang: document.documentElement.lang,
      overviewTitle: document.getElementById("overviewTitle").textContent.trim(),
      gatewayTitle: document.getElementById("overviewGatewayTitle").textContent.trim(),
      vlanTitle: document.getElementById("overviewVlanTitle").textContent.trim(),
      obTitle: document.getElementById("overviewObTitle").textContent.trim(),
      overflowX
    }};
  }}

  const zhState = measure("zh-initial");
  if (zhState.lang !== "zh-CN" || zhState.overviewTitle !== "网络总览") {{
    throw new Error("initial state must be zh-CN: " + JSON.stringify(zhState));
  }}

  document.querySelector('#langSwitch [data-lang="en"]').click();
  const enState = measure("en-switched");
  if (enState.lang !== "en" || enState.overviewTitle !== "Network Overview" || enState.gatewayTitle !== "Gateway Status") {{
    throw new Error("English switch failed: " + JSON.stringify(enState));
  }}
  if (!enState.vlanTitle.includes("Business VLAN") || !enState.obTitle.includes("Remote OB Tunnel")) {{
    throw new Error("Missing mandatory terms in overview: " + JSON.stringify(enState));
  }}

  document.querySelector('#langSwitch [data-lang="zh-CN"]').click();
  const zhRestored = measure("zh-restored");
  if (zhRestored.lang !== "zh-CN" || zhRestored.overviewTitle !== "网络总览") {{
    throw new Error("Chinese restore failed: " + JSON.stringify(zhRestored));
  }}

  const out = document.createElement("pre");
  out.id = "browserResult";
  out.textContent = JSON.stringify({{ pass: true, zhState, enState, zhRestored }});
  document.body.append(out);
}} catch (error) {{
  const out = document.createElement("pre");
  out.id = "browserResult";
  out.textContent = JSON.stringify({{ pass: false, error: error && error.message ? error.message : String(error) }});
  document.body.append(out);
}}
</script>
</body>
</html>''',
        encoding="utf-8",
    )

    if os.name == "nt":
        if not os.environ.get("PLAYWRIGHT_MODULE_PATH"):
            pytest.skip("Windows browser driver requires an existing workspace Playwright runtime")
        command = [shutil.which("node"), str(ROOT / "tests/browser-fixture-runner.js"), _browser(), page.as_uri(), str(width), str(height)]
    else:
        command = [
            _browser(), "--headless", "--no-sandbox", "--disable-gpu", "--allow-file-access-from-files",
            "--disable-background-networking", "--no-first-run", "--no-default-browser-check",
            f"--user-data-dir={tmp_path / 'profile'}", f"--window-size={width},{height}",
            "--virtual-time-budget=5000", "--dump-dom", page.as_uri(),
        ]
    completed = subprocess.run(
        command,
        capture_output=True,
        text=True,
        encoding="utf-8",
        timeout=30,
        creationflags=subprocess.CREATE_NO_WINDOW if os.name == "nt" else 0,
    )
    assert completed.returncode == 0, f"headless browser failed: {completed.stderr}"
    match = re.search(r'<pre id="browserResult"[^>]*>(.*?)</pre>', completed.stdout, re.S)
    assert match and match.group(1), "bilingual browser regression did not complete"
    result = json.loads(html.unescape(match.group(1)))
    assert result.get("pass"), result


def _run_full_app_chrome(tmp_path, route_with_query, harness_js, *, head_inject_js="", dhcp_mode="empty_502"):
    """Serve real bigscreen/ assets over loopback HTTP and run headless Chromium."""
    bigscreen_dir = (ROOT / "bigscreen").resolve()
    now = int(time.time())
    spa_routes = {"/", "/infra", "/ping", "/topology", "/dhcp", "/wireless", "/latency", "/match-5v5"}

    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, fmt, *args):
            return

        def _send(self, status, ctype, body):
            self.send_response(status)
            self.send_header("Content-Type", ctype)
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Cache-Control", "no-store")
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self):
            parsed = urllib.parse.urlparse(self.path)
            pathname = parsed.path
            qs = urllib.parse.parse_qs(parsed.query)
            if pathname == "/config.js":
                cfg = {"eventName": "CI Event", "ispNames": "ISP-1", "ispAutoDiscovery": "false"}
                self._send(200, "application/javascript; charset=utf-8", f"window.BIGSCREEN_CONFIG = {json.dumps(cfg)};".encode())
                return
            if pathname == "/platform-api/auth/status":
                self._send(200, "application/json", json.dumps({"ok": True, "enabled": True, "authenticated": True}).encode())
                return
            if pathname == "/platform-api/network/dhcp":
                if dhcp_mode == "backend_error":
                    # Raw backend diagnostic string that matches a local i18n phrase; must NOT be translated.
                    self._send(500, "application/json", json.dumps({"ok": False, "error": "拓扑数据暂不可用"}).encode())
                else:
                    # Empty 502 body exercises api.js structured makeI18nError("api.serviceFailed", { status: 502 })
                    self._send(502, "text/plain", b"")
                return
            if pathname == "/platform-api/network/dhcp/settings":
                self._send(200, "application/json", json.dumps({"ok": True, "host": "192.0.2.1"}).encode())
                return
            if pathname == "/platform-api/network/devices":
                self._send(200, "application/json", json.dumps({
                    "ok": True, "stale": False, "degraded": False, "updated_at": now,
                    "devices": [
                        {"ip": "192.0.2.1", "name": "防火墙成员1", "status": "up"},
                        {"ip": "192.0.2.2", "name": "CORE-SW-01", "status": "up"},
                        {"ip": "192.0.2.3", "name": "192.0.2.3", "status": "up"},
                        {"ip": "192.0.2.4", "name": "防火墙成员1", "status": "up"},
                    ],
                }).encode())
                return
            if pathname == "/platform-api/network/nodes/192.0.2.3/inspector":
                # Synthetic firewall unit with empty backend name -> detail header falls back to synthetic node.name
                self._send(200, "application/json", json.dumps({
                    "ok": True, "ip": "192.0.2.3", "kind": "hillstone",
                    "name": "", "hostname": "", "model": "SG-6000", "online": "up",
                    "ports": {"up": 2, "down": 0, "unknown": 0},
                    "connections": {"peers": 1, "aggregates": 0},
                    "ha": {"source": "Hillstone sysHAStatus", "units": []},
                    "warnings": [],
                }).encode())
                return
            if pathname == "/platform-api/network/nodes/192.0.2.4/inspector":
                # Real firewall unit genuinely named "防火墙成员1" -> must NEVER be translated
                self._send(200, "application/json", json.dumps({
                    "ok": True, "ip": "192.0.2.4", "kind": "hillstone",
                    "name": "防火墙成员1", "hostname": "fw-real-1", "model": "SG-6000", "online": "up",
                    "ports": {"up": 2, "down": 0, "unknown": 0},
                    "connections": {"peers": 1, "aggregates": 0},
                    "ha": {"source": "Hillstone sysHAStatus", "units": []},
                    "warnings": [],
                }).encode())
                return
            if pathname == "/platform-api/network/topology":
                self._send(200, "application/json", json.dumps({
                    "ok": True, "stale": False, "degraded": False, "updated_at": now,
                    "edges": [
                        {"from_ip": "192.0.2.3", "to_ip": "192.0.2.1", "from_port": "eth0/1", "to_port": "Te1/0/1"},
                        {"from_ip": "192.0.2.4", "to_ip": "192.0.2.2", "from_port": "eth0/2", "to_port": "Te1/0/2"},
                    ],
                }).encode())
                return
            if pathname == "/platform-api/network/isp":
                self._send(200, "application/json", json.dumps({"ok": True, "stale": False, "degraded": False, "updated_at": now, "isps": []}).encode())
                return
            if pathname.startswith("/prometheus/api/v1/query"):
                q = (qs.get("query") or [""])[0]
                res = []
                if "infra-fw-unit-snmp" in q and "sysName" not in q:
                    # 192.0.2.3 has IP-only identity -> synthetic 防火墙成员1 (index 0)
                    # 192.0.2.4 has real configured display_name "防火墙成员1" -> MUST NOT be translated
                    res = [
                        {"metric": {"job": "infra-fw-unit-snmp", "instance": "192.0.2.3", "target_ip": "192.0.2.3", "display_name": "192.0.2.3"}, "value": [now, "1"]},
                        {"metric": {"job": "infra-fw-unit-snmp", "instance": "192.0.2.4", "target_ip": "192.0.2.4", "display_name": "防火墙成员1"}, "value": [now, "1"]},
                    ]
                elif "sysName" in q:
                    res = [
                        {"metric": {"job": "infra-switch-snmp", "instance": "192.0.2.1", "target_ip": "192.0.2.1", "sysName": "防火墙成员1"}, "value": [now, "1"]},
                        {"metric": {"job": "infra-switch-snmp", "instance": "192.0.2.2", "target_ip": "192.0.2.2", "sysName": "CORE-SW-01"}, "value": [now, "1"]},
                        {"metric": {"job": "infra-fw-unit-snmp", "instance": "192.0.2.4", "target_ip": "192.0.2.4", "display_name": "防火墙成员1", "sysName": "防火墙成员1"}, "value": [now, "1"]},
                    ]
                elif "probe_success" in q:
                    res = [
                        {"metric": {"job": "infra-core-ping", "instance": "192.0.2.1", "target_ip": "192.0.2.1", "display_name": "防火墙成员1"}, "value": [now, "1"]},
                        {"metric": {"job": "infra-core-ping", "instance": "CORE-SW-01", "target_ip": "192.0.2.2", "display_name": "CORE-SW-01"}, "value": [now, "1"]},
                    ]
                elif "probe_icmp_duration_seconds" in q:
                    res = [
                        {"metric": {"job": "infra-core-ping", "instance": "192.0.2.1", "target_ip": "192.0.2.1"}, "value": [now, "0.0012"]},
                        {"metric": {"job": "infra-core-ping", "instance": "CORE-SW-01", "target_ip": "192.0.2.2"}, "value": [now, "0.0015"]},
                    ]
                self._send(200, "application/json", json.dumps({"status": "success", "data": {"resultType": "vector", "result": res}}).encode())
                return
            rel = "index.html" if pathname in spa_routes else pathname.lstrip("/")
            target = (bigscreen_dir / rel).resolve()
            if not str(target).startswith(str(bigscreen_dir)) or not target.is_file():
                self._send(404, "text/plain", b"Not Found")
                return
            if rel == "index.html":
                spy = f"""<script>
window.__ciFetches = 0;
window.__ciIntervals = 0;
window.__ciPageErrors = [];
window.addEventListener("error", (e) => window.__ciPageErrors.push(e.message || String(e.error || e)));
window.addEventListener("unhandledrejection", (e) => window.__ciPageErrors.push(String(e.reason || e)));
const _origFetch = window.fetch.bind(window);
window.fetch = function(...args) {{ window.__ciFetches += 1; return _origFetch(...args); }};
const _origSetInterval = window.setInterval.bind(window);
window.setInterval = function(...args) {{ window.__ciIntervals += 1; return _origSetInterval(...args); }};
{head_inject_js}
</script>"""
                doc = target.read_text(encoding="utf-8")
                doc = doc.replace("<head>", "<head>" + spy, 1)
                doc = doc.replace("</body>", f"<script>{harness_js}</script></body>", 1)
                self._send(200, "text/html; charset=utf-8", doc.encode("utf-8"))
                return
            ctype, _ = mimetypes.guess_type(str(target))
            if target.suffix == ".js":
                ctype = "application/javascript; charset=utf-8"
            elif target.suffix == ".css":
                ctype = "text/css; charset=utf-8"
            self._send(200, ctype or "application/octet-stream", target.read_bytes())

    server = socketserver.ThreadingTCPServer(("127.0.0.1", 0), Handler)
    server.daemon_threads = True
    port = server.server_address[1]
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        url = f"http://127.0.0.1:{port}{route_with_query}"
        profile_dir = tmp_path / f"profile_{int(time.time() * 1000000)}"
        if os.name == "nt":
            if not os.environ.get("PLAYWRIGHT_MODULE_PATH"):
                pytest.skip("Windows browser driver requires an existing workspace Playwright runtime")
            command = [shutil.which("node"), str(ROOT / "tests/browser-fixture-runner.js"), _browser(), url, "1280", "900"]
        else:
            command = [
                _browser(), "--headless", "--no-sandbox", "--disable-gpu",
                "--disable-background-networking", "--no-first-run", "--no-default-browser-check",
                f"--user-data-dir={profile_dir}", "--window-size=1280,900",
                "--virtual-time-budget=6000", "--dump-dom", url,
            ]
        completed = subprocess.run(
            command,
            capture_output=True,
            text=True,
            encoding="utf-8",
            timeout=30,
            creationflags=subprocess.CREATE_NO_WINDOW if os.name == "nt" else 0,
        )
        assert completed.returncode == 0, f"headless browser failed: {completed.stderr}"
        match = re.search(r'<pre id="browserResult"[^>]*>(.*?)</pre>', completed.stdout, re.S)
        assert match and match.group(1), "full-app bilingual browser regression did not complete"
        return json.loads(html.unescape(match.group(1)))
    finally:
        server.shutdown()
        server.server_close()


def test_bilingual_full_app_cached_error_and_deeplink_zero_fetch_ci(tmp_path):
    """CI E2E: ?lang=en deep link + cached HTTP 502 error re-translates EN -> ZH -> EN with 0 extra fetches/timers."""
    harness = r"""
(async () => {
  const out = (obj) => {
    const pre = document.createElement('pre');
    pre.id = 'browserResult';
    pre.textContent = JSON.stringify(obj);
    document.body.append(pre);
  };
  try {
    const deadline = Date.now() + 4500;
    while (Date.now() < deadline) {
      const txt = (document.getElementById('dhcpStatus')?.textContent || '').trim();
      if (txt.includes('502')) break;
      await new Promise((r) => setTimeout(r, 40));
    }
    const enInitial = (document.getElementById('dhcpStatus')?.textContent || '').trim();
    if (document.documentElement.lang !== 'en') throw new Error('expected ?lang=en initial lang=en');
    if (!enInitial.includes('Read failed') || !enInitial.includes('HTTP 502')) {
      throw new Error('expected English cached HTTP 502 banner, got: ' + enInitial);
    }
    const fetchesBefore = window.__ciFetches;
    const intervalsBefore = window.__ciIntervals;

    // Switch manually back to zh-CN: removes ?lang=en from URL and re-translates cached HTTP 502 with 0 fetches
    document.querySelector('#langSwitch [data-lang="zh-CN"]').click();
    const zhSwitched = (document.getElementById('dhcpStatus')?.textContent || '').trim();
    const searchAfterZh = window.location.search;
    if (document.documentElement.lang !== 'zh-CN') throw new Error('expected zh-CN after click');
    if (searchAfterZh !== '') throw new Error('expected ?lang=en removed on zh-CN switch, got: ' + searchAfterZh);
    if (!zhSwitched.includes('读取失败：服务请求失败（HTTP 502）')) {
      throw new Error('expected Chinese cached HTTP 502 banner, got: ' + zhSwitched);
    }

    // Switch back to EN: re-translates cached HTTP 502 with 0 fetches and 0 timers
    document.querySelector('#langSwitch [data-lang="en"]').click();
    const enRestored = (document.getElementById('dhcpStatus')?.textContent || '').trim();
    if (!enRestored.includes('Read failed: Service request failed (HTTP 502)')) {
      throw new Error('expected English cached HTTP 502 after restore, got: ' + enRestored);
    }
    const extraFetches = window.__ciFetches - fetchesBefore;
    const extraIntervals = window.__ciIntervals - intervalsBefore;
    if (extraFetches !== 0) throw new Error('language toggle triggered extra fetches: ' + extraFetches);
    if (extraIntervals !== 0) throw new Error('language toggle created extra intervals: ' + extraIntervals);
    if (window.__ciPageErrors.length) throw new Error('page errors: ' + JSON.stringify(window.__ciPageErrors));
    out({ pass: true, enInitial, zhSwitched, enRestored, extraFetches, extraIntervals });
  } catch (err) {
    out({ pass: false, error: err && err.message ? err.message : String(err) });
  }
})();
"""
    result = _run_full_app_chrome(tmp_path, "/dhcp?lang=en", harness)
    assert result.get("pass"), result


def test_bilingual_full_app_backend_error_evidence_preserved_ci(tmp_path):
    """CI E2E (F02): raw backend diagnostic payload.error is NEVER mistaken for a local synthetic error."""
    harness = r"""
(async () => {
  const out = (obj) => {
    const pre = document.createElement('pre');
    pre.id = 'browserResult';
    pre.textContent = JSON.stringify(obj);
    document.body.append(pre);
  };
  try {
    const deadline = Date.now() + 4500;
    while (Date.now() < deadline) {
      const txt = (document.getElementById('dhcpStatus')?.textContent || '').trim();
      if (txt.includes('拓扑数据暂不可用')) break;
      await new Promise((r) => setTimeout(r, 40));
    }
    const enBanner = (document.getElementById('dhcpStatus')?.textContent || '').trim();
    if (enBanner !== 'Read failed: 拓扑数据暂不可用') {
      throw new Error('raw backend error must stay untranslated in EN, got: ' + enBanner);
    }
    const fetchesBefore = window.__ciFetches;
    const intervalsBefore = window.__ciIntervals;

    document.querySelector('#langSwitch [data-lang="zh-CN"]').click();
    const zhBanner = (document.getElementById('dhcpStatus')?.textContent || '').trim();
    if (zhBanner !== '读取失败：拓扑数据暂不可用') {
      throw new Error('unexpected ZH backend error banner: ' + zhBanner);
    }

    document.querySelector('#langSwitch [data-lang="en"]').click();
    const enBannerAgain = (document.getElementById('dhcpStatus')?.textContent || '').trim();
    if (enBannerAgain !== 'Read failed: 拓扑数据暂不可用') {
      throw new Error('raw backend error altered after EN toggle: ' + enBannerAgain);
    }
    const extraFetches = window.__ciFetches - fetchesBefore;
    const extraIntervals = window.__ciIntervals - intervalsBefore;
    if (extraFetches !== 0 || extraIntervals !== 0) {
      throw new Error(`unexpected side effects: fetches=${extraFetches}, intervals=${extraIntervals}`);
    }
    if (window.__ciPageErrors.length) throw new Error('page errors: ' + JSON.stringify(window.__ciPageErrors));
    out({ pass: true, enBanner, zhBanner, enBannerAgain });
  } catch (err) {
    out({ pass: false, error: err && err.message ? err.message : String(err) });
  }
})();
"""
    result = _run_full_app_chrome(tmp_path, "/dhcp?lang=en", harness, dhcp_mode="backend_error")
    assert result.get("pass"), result


def test_bilingual_full_app_cached_fw_member_zero_fetch_ci(tmp_path):
    """CI E2E (F02): simultaneous real '防火墙成员1' & synthetic '防火墙成员1' isolate strictly in SVG nodes and detail panel."""
    harness = r"""
(async () => {
  const out = (obj) => {
    const pre = document.createElement('pre');
    pre.id = 'browserResult';
    pre.textContent = JSON.stringify(obj);
    document.body.append(pre);
  };
  const nodeNameByIp = (ip) => {
    const el = document.querySelector(`.topology-node[data-ip="${ip}"] .topology-node-name`);
    return el ? el.textContent.trim() : null;
  };
  const dataNameByIp = (ip) => {
    const el = document.querySelector(`.topology-node[data-ip="${ip}"]`);
    return el ? el.getAttribute('data-name') : null;
  };
  try {
    const deadline = Date.now() + 4500;
    while (Date.now() < deadline) {
      if (nodeNameByIp('192.0.2.3') && nodeNameByIp('192.0.2.4') && nodeNameByIp('192.0.2.1') && nodeNameByIp('192.0.2.2')) break;
      await new Promise((r) => setTimeout(r, 40));
    }
    if (document.documentElement.lang !== 'zh-CN') throw new Error('default locale must be zh-CN');
    if (nodeNameByIp('192.0.2.3') !== '防火墙成员1' || nodeNameByIp('192.0.2.4') !== '防火墙成员1' ||
        nodeNameByIp('192.0.2.1') !== '防火墙成员1' || nodeNameByIp('192.0.2.2') !== 'CORE-SW-01') {
      throw new Error('unexpected initial ZH node labels: ' + JSON.stringify({
        synFw: nodeNameByIp('192.0.2.3'), realFw: nodeNameByIp('192.0.2.4'),
        realCore: nodeNameByIp('192.0.2.1'), core2: nodeNameByIp('192.0.2.2')
      }));
    }

    const fetchesBefore = window.__ciFetches;
    const intervalsBefore = window.__ciIntervals;

    // Switch to EN with 0 fetches: ONLY synthetic 192.0.2.3 translates; real devices named 防火墙成员1 stay untouched!
    document.querySelector('#langSwitch [data-lang="en"]').click();
    const enLabels = {
      synFw: nodeNameByIp('192.0.2.3'),
      realFw: nodeNameByIp('192.0.2.4'),
      realCore: nodeNameByIp('192.0.2.1'),
      core2: nodeNameByIp('192.0.2.2'),
    };
    if (enLabels.synFw !== 'Firewall Member 1') throw new Error('synthetic fw node must translate in EN: ' + JSON.stringify(enLabels));
    if (enLabels.realFw !== '防火墙成员1') throw new Error('real fw named 防火墙成员1 was mistranslated: ' + JSON.stringify(enLabels));
    if (enLabels.realCore !== '防火墙成员1') throw new Error('real core named 防火墙成员1 was mistranslated: ' + JSON.stringify(enLabels));
    if (enLabels.core2 !== 'CORE-SW-01') throw new Error('CORE-SW-01 was altered: ' + JSON.stringify(enLabels));
    if (dataNameByIp('192.0.2.3') !== '防火墙成员1' || dataNameByIp('192.0.2.4') !== '防火墙成员1') {
      throw new Error('canonical topology data-name identity must remain unchanged');
    }
    if (window.__ciFetches !== fetchesBefore || window.__ciIntervals !== intervalsBefore) {
      throw new Error('SVG language toggle triggered extra fetches or intervals');
    }

    // Open synthetic node 192.0.2.3 detail panel (inspector omits name -> falls back to synthetic node.name)
    document.querySelector('.topology-node[data-ip="192.0.2.3"]').dispatchEvent(new MouseEvent('click', { bubbles: true }));
    const synDeadline = Date.now() + 2000;
    while (Date.now() < synDeadline) {
      const htmlText = document.getElementById('topologyDetail')?.textContent || '';
      if (htmlText.includes('SG-6000')) break;
      await new Promise((r) => setTimeout(r, 30));
    }
    const synDetailEn = document.querySelector('#topologyDetail header strong')?.textContent?.trim();
    if (synDetailEn !== 'Firewall Member 1') throw new Error('synthetic detail header in EN mismatch: ' + synDetailEn);

    const detailFetchesBefore = window.__ciFetches;
    document.querySelector('#langSwitch [data-lang="zh-CN"]').click();
    const synDetailZh = document.querySelector('#topologyDetail header strong')?.textContent?.trim();
    if (synDetailZh !== '防火墙成员1') throw new Error('synthetic detail header in ZH mismatch: ' + synDetailZh);
    document.querySelector('#langSwitch [data-lang="en"]').click();
    const synDetailEn2 = document.querySelector('#topologyDetail header strong')?.textContent?.trim();
    if (synDetailEn2 !== 'Firewall Member 1') throw new Error('synthetic detail header EN restore mismatch: ' + synDetailEn2);
    if (window.__ciFetches !== detailFetchesBefore) throw new Error('detail panel toggle triggered extra fetch');

    // Open real firewall node 192.0.2.4 (real backend name '防火墙成员1') -> must stay '防火墙成员1' in EN & ZH
    document.querySelector('.topology-node[data-ip="192.0.2.4"]').dispatchEvent(new MouseEvent('click', { bubbles: true }));
    const realDeadline = Date.now() + 2000;
    while (Date.now() < realDeadline) {
      const htmlText = document.getElementById('topologyDetail')?.textContent || '';
      if (htmlText.includes('fw-real-1')) break;
      await new Promise((r) => setTimeout(r, 30));
    }
    const realDetailEn = document.querySelector('#topologyDetail header strong')?.textContent?.trim();
    if (realDetailEn !== '防火墙成员1') throw new Error('real detail header was mistranslated in EN: ' + realDetailEn);
    const realDetailFetchesBefore = window.__ciFetches;
    document.querySelector('#langSwitch [data-lang="zh-CN"]').click();
    const realDetailZh = document.querySelector('#topologyDetail header strong')?.textContent?.trim();
    if (realDetailZh !== '防火墙成员1') throw new Error('real detail header in ZH mismatch: ' + realDetailZh);
    if (window.__ciFetches !== realDetailFetchesBefore) throw new Error('real detail toggle triggered extra fetch');

    if (window.__ciPageErrors.length) throw new Error('page errors: ' + JSON.stringify(window.__ciPageErrors));
    out({ pass: true, enLabels, synDetailEn, synDetailZh, realDetailEn, realDetailZh });
  } catch (err) {
    out({ pass: false, error: err && err.message ? err.message : String(err) });
  }
})();
"""
    result = _run_full_app_chrome(tmp_path, "/topology", harness)
    assert result.get("pass"), result


def test_bilingual_localstorage_getter_security_error_ci(tmp_path):
    """CI E2E (F01): window.localStorage getter throwing SecurityError never breaks default zh-CN, ?lang=en, or ZH->EN->ZH."""
    security_error_inject = """
Object.defineProperty(window, "localStorage", {
  configurable: true,
  get() {
    throw new DOMException("Access is denied for this document.", "SecurityError");
  }
});
"""
    home_harness = r"""
(async () => {
  const out = (obj) => {
    const pre = document.createElement('pre');
    pre.id = 'browserResult';
    pre.textContent = JSON.stringify(obj);
    document.body.append(pre);
  };
  try {
    await new Promise((r) => setTimeout(r, 150));
    if (document.documentElement.lang !== 'zh-CN') throw new Error('expected default zh-CN when localStorage getter throws');
    const fetchesBefore = window.__ciFetches;
    const intervalsBefore = window.__ciIntervals;

    document.querySelector('#langSwitch [data-lang="en"]').click();
    const enTitle = document.getElementById('screenTitle')?.textContent?.trim();
    if (document.documentElement.lang !== 'en') throw new Error('expected in-memory switch to en');

    document.querySelector('#langSwitch [data-lang="zh-CN"]').click();
    const zhTitle = document.getElementById('screenTitle')?.textContent?.trim();
    if (document.documentElement.lang !== 'zh-CN') throw new Error('expected in-memory switch back to zh-CN');

    if (window.__ciFetches !== fetchesBefore) throw new Error('extra fetches during toggle');
    if (window.__ciIntervals !== intervalsBefore) throw new Error('extra intervals during toggle');
    if (window.__ciPageErrors.length) throw new Error('uncaught errors with throwing localStorage getter: ' + JSON.stringify(window.__ciPageErrors));
    out({ pass: true, enTitle, zhTitle });
  } catch (err) {
    out({ pass: false, error: err && err.message ? err.message : String(err) });
  }
})();
"""
    home_res = _run_full_app_chrome(tmp_path, "/", home_harness, head_inject_js=security_error_inject)
    assert home_res.get("pass"), home_res

    deeplink_harness = r"""
(async () => {
  const out = (obj) => {
    const pre = document.createElement('pre');
    pre.id = 'browserResult';
    pre.textContent = JSON.stringify(obj);
    document.body.append(pre);
  };
  try {
    const deadline = Date.now() + 4500;
    while (Date.now() < deadline) {
      const txt = (document.getElementById('dhcpStatus')?.textContent || '').trim();
      if (txt.includes('502')) break;
      await new Promise((r) => setTimeout(r, 40));
    }
    if (document.documentElement.lang !== 'en') throw new Error('expected ?lang=en init with throwing localStorage getter');
    const fetchesBefore = window.__ciFetches;
    const intervalsBefore = window.__ciIntervals;

    document.querySelector('#langSwitch [data-lang="zh-CN"]').click();
    if (document.documentElement.lang !== 'zh-CN') throw new Error('expected zh-CN toggle');
    document.querySelector('#langSwitch [data-lang="en"]').click();
    if (document.documentElement.lang !== 'en') throw new Error('expected en toggle');

    if (window.__ciFetches !== fetchesBefore) throw new Error('extra fetches during toggle');
    if (window.__ciIntervals !== intervalsBefore) throw new Error('extra intervals during toggle');
    if (window.__ciPageErrors.length) throw new Error('uncaught errors with throwing localStorage getter: ' + JSON.stringify(window.__ciPageErrors));
    out({ pass: true });
  } catch (err) {
    out({ pass: false, error: err && err.message ? err.message : String(err) });
  }
})();
"""
    deeplink_res = _run_full_app_chrome(tmp_path, "/dhcp?lang=en", deeplink_harness, head_inject_js=security_error_inject)
    assert deeplink_res.get("pass"), deeplink_res
