"""Exercise sampler budget and result contracts against a loopback fixture."""
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from threading import Event, Thread
import time
from urllib.parse import parse_qs, urlsplit

from benchmark import group, is_phase0_fixture, quantiles, request


@contextmanager
def serve(respond):
    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            respond(self)

        def log_message(self, *args):
            pass

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        thread = Thread(target=server.serve_forever, args=(0.05,), daemon=True)
        thread.start()
        try:
            yield server.server_port
        finally:
            server.shutdown()
            thread.join(timeout=1)


def test_request_deadline_includes_headers():
    release = Event()

    def stalled(handler):
        release.wait(timeout=2)

    with serve(stalled) as port:
        start = time.perf_counter()
        try:
            error, latency, payload = request(port, "/health", None, start + 0.2)
            elapsed = time.perf_counter() - start
        finally:
            release.set()
    assert (error, latency, payload) == ("budget", None, None)
    assert elapsed < 1.5


def test_prometheus_result_type_and_sample_coverage():
    queries = []
    bodies = iter([
        {"resultType": "scalar", "result": [123, "0"]},
        {"resultType": "vector", "result": None},
        {"resultType": "vector", "result": [{"value": [123, "bad"]}]},
        {"resultType": "vector", "result": []},
        {"resultType": "vector", "result": [{"value": [123, "0"]}]},
    ])

    def respond(handler):
        queries.append(parse_qs(urlsplit(handler.path).query))
        body = json.dumps({"status": "success", "data": next(bodies)}).encode()
        handler.send_response(200)
        handler.send_header("Content-Length", str(len(body)))
        handler.end_headers()
        handler.wfile.write(body)

    with serve(respond) as port:
        results = [group(port, "freshness_seconds", 1, 1) for _ in range(5)]
    assert all(query["timeout"] == ["2s"] for query in queries)
    assert results[0]["failures"] == results[1]["failures"] == {"invalid-prometheus-response": 1}
    assert results[2]["failures"] == {"invalid-prometheus-sample": 1}
    assert [r["sample_status"] for r in results] == ["unknown", "unknown", "unknown", "empty", "observed"]
    assert results[-1]["aggregated_vector_seconds"]["p50"] == 0
    assert results[-1]["aggregated_vector_seconds"]["p95"] is None


def test_tail_quantiles_require_minimum_samples():
    assert quantiles([]) == {"samples": 0, "p50": None, "p95": None, "p99": None}
    small = quantiles([float(v) for v in range(1, 20)])
    assert (small["p50"], small["p95"], small["p99"]) == (10.0, None, None)
    tail = quantiles([float(v) for v in range(1, 101)])
    assert (tail["p50"], tail["p95"], tail["p99"]) == (50.0, 95.0, 99.0)


def test_isolated_scope_refuses_non_fixture_port():
    def plain(handler):
        body = b'{"ok":true}'
        handler.send_response(200)
        handler.send_header("Content-Length", str(len(body)))
        handler.end_headers()
        handler.wfile.write(body)

    def marked(handler):
        body = b'{"ok":true}'
        handler.send_response(200)
        handler.send_header("X-Monitor-Phase0-Fixture", "v1")
        handler.send_header("Content-Length", str(len(body)))
        handler.end_headers()
        handler.wfile.write(body)

    with serve(plain) as port:
        assert is_phase0_fixture(port) is False
    with serve(marked) as port:
        assert is_phase0_fixture(port) is True


def test_v1_requires_explicit_success():
    bodies = iter([b"{}", b'{"ok":0}', b'{"ok":true}'])

    def respond(handler):
        body = next(bodies)
        handler.send_response(200)
        handler.send_header("Content-Length", str(len(body)))
        handler.end_headers()
        handler.wfile.write(body)

    with serve(respond) as port:
        results = [group(port, "platform_health", 1, 1) for _ in range(3)]
    assert results[0]["failures"] == results[1]["failures"] == {"invalid-v1-response": 1}
    assert results[2]["latency_ms"]["samples"] == 1


def test_deadline_and_truncation_after_successful_headers():
    release = Event()

    def respond(handler):
        handler.send_response(200)
        handler.send_header("Content-Length", "20")
        handler.end_headers()
        handler.wfile.write(b'{"ok":true}')
        if handler.path == "/stalled":
            release.wait(timeout=2)

    with serve(respond) as port:
        start = time.perf_counter()
        try:
            result = request(port, "/stalled", None, start + 0.2)
            elapsed = time.perf_counter() - start
        finally:
            release.set()
        assert result == ("budget", None, None)
        assert elapsed < 1.5
        assert request(port, "/truncated", None, time.perf_counter() + 1) == ("incomplete-body", None, None)


BENCHMARK = __import__("pathlib").Path(__file__).resolve().parent / "benchmark.py"


def run_cli(*args):
    import subprocess
    import sys
    return subprocess.run([sys.executable, str(BENCHMARK), *args], capture_output=True, text=True, timeout=60)


def test_owner_site_limits_are_enforced_before_any_request():
    hits = []

    def respond(handler):
        hits.append(handler.path)
        handler.send_response(200)
        handler.end_headers()

    with serve(respond) as port:
        for extra in (["--samples", "13"], ["--concurrency", "2"], ["--samples", "12", "--concurrency", "4"]):
            result = run_cli("--port", str(port), "--scope", "owner-site", *extra)
            assert result.returncode == 2 and "owner-site" in result.stderr, (extra, result.stderr)
        for bad in (["--samples", "41"], ["--concurrency", "5"], ["--samples", "0"], ["--port", "70000"]):
            args = ["--port", str(port), *bad] if bad[0] != "--port" else bad
            assert run_cli(*args).returncode == 2, bad
    assert hits == [], "argument validation must happen before any request"


def test_body_limit_and_failure_exit_code():
    import benchmark

    def respond(handler):
        if handler.path == "/platform-api/health":
            body = b'{"ok":true}'
            handler.send_response(200)
            handler.send_header("X-Monitor-Phase0-Fixture", "v1")
        elif handler.path == "/huge":
            body = b"[" + b"0," * (benchmark.MAX_BODY // 2 + 10) + b"0]"
            handler.send_response(200)
        else:
            body = b'{"status":"error"}'
            handler.send_response(500)
        handler.send_header("Content-Length", str(len(body)))
        handler.end_headers()
        handler.wfile.write(body)

    with serve(respond) as port:
        assert request(port, "/huge", None, time.perf_counter() + 5) == ("body-limit", None, None)
        result = run_cli("--port", str(port), "--samples", "1", "--concurrency", "1")
    assert result.returncode == 1, result.stderr
    report = json.loads(result.stdout)
    assert report["requests"]["traffic_snapshot"]["failures"] == {"500": 1}
    assert report["requests"]["traffic_snapshot"]["latency_ms"]["samples"] == 0


def test_every_request_respects_the_shared_deadline():
    release = Event()

    def stalled(handler):
        release.wait(timeout=5)

    with serve(stalled) as port:
        start = time.perf_counter()
        try:
            result = group(port, "traffic_snapshot", 4, 4)
        finally:
            release.set()
    assert result["failures"] == {"budget": 4}
    assert time.perf_counter() - start < 4.5
