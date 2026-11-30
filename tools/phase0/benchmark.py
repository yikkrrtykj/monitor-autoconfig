"""Bounded, read-only measurements of a local V1 or fixture endpoint."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import http.client
import json
import math
from pathlib import Path
import platform
import re
import socket
import statistics
from threading import Timer
import time
from urllib.parse import urlencode

REQUESTS = {
    "platform_health": ("/platform-api/health", None),
    "traffic_snapshot": ("/platform-api/network/traffic-bc", None),
    "prometheus_instant": ("/prometheus/api/v1/query", "up"),
    "collection_seconds": ("/prometheus/api/v1/query", "scrape_duration_seconds"),
    "freshness_seconds": ("/prometheus/api/v1/query", "time() - timestamp(up)"),
}
MAX_BODY = 2 * 1024 * 1024
# Nearest-rank tail quantiles below these sizes only restate the maximum.
MIN_SAMPLES = {"p50": 1, "p95": 20, "p99": 100}


def quantiles(values):
    ordered = sorted(values)
    result = {"samples": len(ordered)}
    for label, quantile in (("p50", .50), ("p95", .95), ("p99", .99)):
        enough = len(ordered) >= MIN_SAMPLES[label]
        result[label] = round(ordered[math.ceil(len(ordered) * quantile) - 1], 4) if enough else None
    return result


def is_phase0_fixture(port):
    """Return True only when the loopback port answers as the Phase 0 fixture."""
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
    try:
        conn.request("GET", "/platform-api/health", headers={"Connection": "close"})
        response = conn.getresponse()
        response.read(4096)
        return response.status == 200 and response.getheader("X-Monitor-Phase0-Fixture") == "v1"
    except (OSError, http.client.HTTPException):
        return False
    finally:
        conn.close()


def interrupt_socket(connection):
    try:
        connection.shutdown(socket.SHUT_RDWR)
    except OSError:
        pass


def request(port, path, query, deadline):
    started = time.perf_counter()
    if deadline <= started:
        return "budget", None, None
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=deadline - started)
    timer = None
    response = None
    try:
        conn.connect()
        remaining_seconds = deadline - time.perf_counter()
        if remaining_seconds <= 0:
            return "budget", None, None
        # Keep the raw socket even when HTTPConnection detaches it for a
        # close-delimited response. Interrupt headers and body at one deadline.
        timer = Timer(remaining_seconds, interrupt_socket, args=(conn.sock,))
        timer.daemon = True
        timer.start()
        conn.request("GET", path + ("?" + urlencode(query) if query else ""),
                     headers={"Connection": "close"})
        response = conn.getresponse()
        if time.perf_counter() >= deadline:
            return "budget", None, None
        if response.status != 200:
            return response.status, None, None
        remaining = MAX_BODY + 1
        chunks = []
        while remaining and time.perf_counter() < deadline:
            chunk = response.read1(min(32768, remaining))
            if not chunk:
                break
            chunks.append(chunk)
            remaining -= len(chunk)
        finished = time.perf_counter()
        if finished >= deadline:
            return "budget", None, None
        if not remaining:
            return "body-limit", None, None
        if response.length not in (0, None):
            return "incomplete-body", None, None
        payload = json.loads(b"".join(chunks))
        if not isinstance(payload, dict) or payload.get("status") == "error" or payload.get("ok") is False:
            return "api-error", None, None
        if query:
            expected_type = "matrix" if path.endswith("/query_range") else "vector"
            data = payload.get("data")
            if (payload.get("status") != "success" or not isinstance(data, dict)
                    or data.get("resultType") != expected_type or not isinstance(data.get("result"), list)):
                return "invalid-prometheus-response", None, None
        elif payload.get("ok") is not True:
            return "invalid-v1-response", None, None
        return None, (finished - started) * 1000, payload
    except TimeoutError:
        return "budget", None, None
    except (OSError, ValueError, RecursionError, http.client.HTTPException):
        error = "budget" if time.perf_counter() >= deadline else "request-failed"
        return error, None, None
    finally:
        if timer is not None:
            timer.cancel()
        if response is not None:
            response.close()
        conn.close()


def vector(payload):
    values = []
    for row in payload["data"]["result"]:
        try:
            point = row["value"]
            if not isinstance(point, list) or len(point) != 2 or not isinstance(point[1], str):
                return None
            value = float(point[1])
        except (KeyError, TypeError, ValueError, OverflowError):
            return None
        if not math.isfinite(value) or value < 0:
            return None
        values.append(value)
    return values


def group(port, name, count, concurrency):
    historical = name == "prometheus_history"
    if historical:
        end = int(time.time()) // 15 * 15
        route = "/prometheus/api/v1/query_range"
        query = {"query": "up", "start": end - 300, "end": end, "step": 15, "timeout": "2s"}
    else:
        route, expression = REQUESTS[name]
        query = {"query": expression, "timeout": "2s"} if expression is not None else {}
    sample_group = name in ("collection_seconds", "freshness_seconds")
    latencies, sample_values, failures = [], [], {}
    run_started = time.perf_counter()
    with ThreadPoolExecutor(max_workers=concurrency) as pool:
        def run(_):
            return request(port, route, query, time.perf_counter() + 3)
        for error, duration, payload in pool.map(run, range(count)):
            if error is None and sample_group:
                values = vector(payload)
                if values is None:
                    error = "invalid-prometheus-sample"
                else:
                    sample_values.extend(values)
            if error is not None:
                key = str(error)
                failures[key] = failures.get(key, 0) + 1
            else:
                latencies.append(duration)
    result = {"latency_ms": quantiles(latencies), "latency_samples_ms": [round(v, 4) for v in latencies],
              "failures": failures, "wall_ms": round((time.perf_counter() - run_started) * 1000, 4)}
    if sample_group:
        result["sample_status"] = "observed" if sample_values else "unknown" if failures else "empty"
        result["aggregated_vector_seconds"] = quantiles(sample_values)
        result["vector_mean_seconds"] = statistics.mean(sample_values) if sample_values else None
    return result


def proc_snapshot(pid):
    if not pid or platform.system() != "Linux":
        return None
    try:
        info = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()
        status = Path(f"/proc/{pid}/status").read_text()
        rss = re.search(r"^VmRSS:\s+(\d+)\s+kB$", status, re.M)
        return {"cpu_ticks": int(info[11]) + int(info[12]), "start_ticks": int(info[19]),
                "rss_kib": int(rss.group(1)) if rss else None}
    except (OSError, ValueError, IndexError):
        return None


def run(args):
    before = proc_snapshot(args.pid)
    started = time.monotonic()
    results = {
        "platform_health": group(args.port, "platform_health", args.samples, 1),
        "traffic_snapshot": group(args.port, "traffic_snapshot", args.samples, args.concurrency),
        "prometheus_instant": group(args.port, "prometheus_instant", min(10, args.samples), 1),
        "prometheus_history": group(args.port, "prometheus_history", min(10, args.samples), 1),
        "collection_seconds": group(args.port, "collection_seconds", 1, 1),
        "freshness_seconds": group(args.port, "freshness_seconds", 1, 1),
    }
    after = proc_snapshot(args.pid)
    process = None
    if before and after and before["start_ticks"] == after["start_ticks"]:
        import os
        delta = after["cpu_ticks"] - before["cpu_ticks"]
        elapsed = time.monotonic() - started
        process = {"cpu_seconds": delta / os.sysconf("SC_CLK_TCK"),
                   "elapsed_seconds": elapsed,
                   "rss_kib_before": before["rss_kib"], "rss_kib_after": after["rss_kib"]}
    return {"schema": 1, "scope": args.scope, "concurrency": args.concurrency,
            "platform": platform.system(), "process": process, "requests": results}


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--port", type=int, required=True)
    p.add_argument("--scope", choices=("isolated", "owner-site"), default="isolated")
    p.add_argument("--samples", type=int, default=12)
    p.add_argument("--concurrency", type=int, default=2)
    p.add_argument("--pid", type=int, help="optional Linux process for CPU ticks and instantaneous RSS")
    args = p.parse_args()
    if not (1 <= args.port <= 65535 and 1 <= args.samples <= 40 and 1 <= args.concurrency <= 4):
        p.error("expected valid port, samples 1..40 and concurrency 1..4")
    if args.pid is not None and args.pid <= 0:
        p.error("PID must be positive")
    if args.scope == "owner-site" and (args.samples > 12 or args.concurrency != 1):
        p.error("owner-site uses at most 12 samples and one concurrent request")
    if args.scope == "isolated" and not is_phase0_fixture(args.port):
        p.error("isolated scope requires the Phase 0 fixture server; use --scope owner-site only when approved")
    result = run(args)
    print(json.dumps(result, indent=2, allow_nan=False))
    return int(any(value["failures"] for value in result["requests"].values()))


if __name__ == "__main__":
    raise SystemExit(main())
