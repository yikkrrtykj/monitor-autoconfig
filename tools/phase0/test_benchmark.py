"""Exercise sampler budget and result contracts against a loopback fixture."""
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from threading import Event, Thread
import time
from urllib.parse import parse_qs, urlsplit

from benchmark import group, request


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
    assert results[-1]["aggregated_vector_seconds"]["p95"] == 0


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
