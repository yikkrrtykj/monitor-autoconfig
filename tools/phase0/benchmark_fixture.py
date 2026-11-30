"""Serve bounded synthetic responses alongside the frozen V1 browser files."""
import argparse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import mimetypes
from pathlib import Path
import sys
import time
from urllib.parse import parse_qs, urlsplit

V1 = Path(__file__).resolve().parents[2] / "librenms+grafana"
sys.path.insert(0, str(V1))
from platform_api import traffic_bc
from tests.test_platform_traffic_bc import fake, mapping

STATIC = (V1 / "bigscreen").resolve()
TRAFFIC = fake("remote_ob") + fake("business_vlan")
MAPPING = mapping()


class Server(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, payload, content_type="application/json", marker=False):
        if not isinstance(payload, bytes):
            payload = json.dumps(payload).encode()
        self.send_response(200)
        self.send_header("Content-Type", content_type)
        if marker:
            self.send_header("X-Monitor-Phase0-Fixture", "v1")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_GET(self):
        request = urlsplit(self.path)
        path = request.path
        if path == "/platform-api/health":
            return self.reply({"ok": True, "fixture": True}, marker=True)
        if path == "/platform-api/network/traffic-bc":
            return self.reply(traffic_bc.project(MAPPING, TRAFFIC, 120))
        if path.startswith("/prometheus/api/v1/query"):
            now = int(time.time())
            query = parse_qs(request.query)
            expression = query.get("query", [""])[0]
            count = 6
            points = 21
            range_query = path.endswith("_range")
            values = [{
                "metric": {"job": "synthetic-fixture", "instance": f"sample-{i}"},
                "values" if range_query else "value": (
                    [[now - 15 * (points - j - 1), "1"] for j in range(points)] if range_query else
                    [now, str(0.006 + i * 0.001 if expression == "scrape_duration_seconds"
                              else 2 + i if expression == "time() - timestamp(up)" else 1)]
                ),
            } for i in range(count)] if expression in ("up", "scrape_duration_seconds", "time() - timestamp(up)") else []
            return self.reply({"status": "success", "data": {"resultType": "matrix" if range_query else "vector",
                                                           "result": values}})
        if path == "/config.js":
            return self.reply(b"window.BIGSCREEN_CONFIG = {};\n", "text/javascript")
        relative = "index.html" if path in ("/", "/infra", "/ping") else path.lstrip("/")
        file = (STATIC / relative).resolve()
        if file.is_relative_to(STATIC) and file.is_file():
            return self.reply(file.read_bytes(), mimetypes.guess_type(file)[0] or "application/octet-stream")
        self.send_error(404)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--port", type=int, default=0)
    args = parser.parse_args()
    with ThreadingHTTPServer(("127.0.0.1", args.port), Server) as server:
        print(server.server_port, flush=True)
        server.serve_forever()


if __name__ == "__main__":
    main()
