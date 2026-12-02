"""真实 Chromium 双语切换与顶栏/总览几何回归（复用生产 DOM/CSS/i18n.js）。"""
import html
import json
import os
import re
import shutil
import subprocess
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
