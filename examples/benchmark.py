#!/usr/bin/env python3
import argparse
import concurrent.futures
import json
import math
import os
import platform
import statistics
import time
import urllib.error
import urllib.request
import uuid


def configure_mock(url, delay):
    request("POST", url + "/__mock/config", {
        "scenario": "normal", "chunk_delay_ms": delay, "chunk_bytes": 0,
    })


def request(method, url, body=None, token=None, raw=False, timeout=60):
    data = json.dumps(body, ensure_ascii=False).encode() if body is not None else None
    headers = {"Content-Type": "application/json"} if body is not None else {}
    if token:
        headers["Authorization"] = "Bearer " + token
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    with urllib.request.urlopen(req, timeout=timeout) as response:
        payload = response.read()
        return json.loads(payload) if not raw and payload else payload.decode() if raw else None


def metrics(url, token):
    text = request("GET", url + "/metrics", token=token, raw=True)
    return {line.split(" ", 1)[0]: float(line.split(" ", 1)[1]) for line in text.splitlines() if line}


def mock_stats(url):
    return request("GET", url + "/__mock/stats")


def stream_once(url, token, idempotency_key=None):
    body = {
        "model": "mock-qwen",
        "messages": [{"role": "user", "content": "性能测试：你好"}],
        "stream": True,
        "stream_options": {"include_usage": True},
        "max_completion_tokens": 64,
    }
    headers = {"Authorization": "Bearer " + token, "Content-Type": "application/json"}
    if idempotency_key:
        headers["Idempotency-Key"] = idempotency_key
    req = urllib.request.Request(
        url + "/v1/chat/completions", data=json.dumps(body, ensure_ascii=False).encode(),
        headers=headers, method="POST",
    )
    started = time.perf_counter()
    first_content = None
    done = False
    usage = False
    lines = []
    try:
        with urllib.request.urlopen(req, timeout=90) as response:
            if response.status != 200:
                return {"ok": False, "error": f"HTTP {response.status}"}
            while True:
                line = response.readline()
                if not line:
                    break
                decoded = line.decode().rstrip("\r\n")
                if decoded:
                    lines.append(decoded)
                    continue
                if not lines:
                    continue
                data = "\n".join(item[5:].lstrip() for item in lines if item.startswith("data:"))
                lines = []
                if data == "[DONE]":
                    done = True
                    continue
                try:
                    event = json.loads(data)
                except ValueError:
                    continue
                if event.get("usage"):
                    usage = True
                choices = event.get("choices") or []
                if choices and choices[0].get("delta", {}).get("content") and first_content is None:
                    first_content = time.perf_counter() - started
        ended = time.perf_counter()
        return {
            "ok": done and usage and first_content is not None,
            "duration_seconds": ended - started,
            "first_content_seconds": first_content,
            "done": done, "usage": usage,
        }
    except (OSError, urllib.error.URLError) as error:
        return {"ok": False, "error": str(error), "duration_seconds": time.perf_counter() - started}


def percentile(values, quantile):
    ordered = sorted(values)
    position = (len(ordered) - 1) * quantile
    lower = math.floor(position)
    upper = math.ceil(position)
    if lower == upper:
        return ordered[lower]
    return ordered[lower] * (upper - position) + ordered[upper] * (position - lower)


def latency_report(values):
    milliseconds = [value * 1000 for value in values]
    return {
        "mean_ms": statistics.fmean(milliseconds),
        "p50_ms": percentile(milliseconds, 0.50),
        "p95_ms": percentile(milliseconds, 0.95),
        "p99_ms": percentile(milliseconds, 0.99),
        "max_ms": max(milliseconds),
    }


def run_batch(url, token, count, concurrency, gateway):
    started = time.perf_counter()
    with concurrent.futures.ThreadPoolExecutor(max_workers=concurrency) as pool:
        futures = [
            pool.submit(stream_once, url, token, str(uuid.uuid4()) if gateway else None)
            for _ in range(count)
        ]
        samples = [future.result() for future in futures]
    elapsed = time.perf_counter() - started
    successful = [sample for sample in samples if sample["ok"]]
    report = {
        "samples": count,
        "concurrency": concurrency,
        "successful": len(successful),
        "failed": count - len(successful),
        "failure_rate": (count - len(successful)) / count,
        "wall_seconds": elapsed,
        "throughput_requests_per_second": count / elapsed,
    }
    if successful:
        report["end_to_end_latency"] = latency_report([sample["duration_seconds"] for sample in successful])
        report["first_content_latency"] = latency_report([sample["first_content_seconds"] for sample in successful])
    failures = [sample.get("error", "missing content, usage, or DONE") for sample in samples if not sample["ok"]]
    if failures:
        report["failure_examples"] = failures[:5]
    return report


def metric_delta(before, after, prefix):
    count = int(after[prefix + "_count"] - before[prefix + "_count"])
    seconds = after[prefix + "_sum"] - before[prefix + "_sum"]
    return {
        "count": count,
        "total_seconds": seconds,
        "mean_ms": seconds * 1000 / count if count else None,
    }


def cancel_batch(url, token, count, concurrency, gateway):
    def cancel_one(_):
        body = {
            "model": "mock-qwen", "messages": [{"role": "user", "content": "取消测试"}],
            "stream": True, "stream_options": {"include_usage": True}, "max_completion_tokens": 64,
        }
        headers = {"Authorization": "Bearer " + token, "Content-Type": "application/json"}
        if gateway:
            headers["Idempotency-Key"] = str(uuid.uuid4())
        req = urllib.request.Request(
            url + "/v1/chat/completions", data=json.dumps(body).encode(), headers=headers, method="POST",
        )
        try:
            response = urllib.request.urlopen(req, timeout=60)
            while True:
                line = response.readline()
                if not line:
                    response.close()
                    return False
                if b'"delta":{"content":"' in line:
                    response.close()
                    return True
        except OSError:
            return False

    with concurrent.futures.ThreadPoolExecutor(max_workers=concurrency) as pool:
        return sum(pool.map(cancel_one, range(count)))


def wait_for_idle(mock_url, timeout=15):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        stats = mock_stats(mock_url)
        if stats["active"] == 0:
            return stats
        time.sleep(0.1)
    raise AssertionError(f"mock upstream still has active requests: {stats}")


def main():
    parser = argparse.ArgumentParser(description="Compare a direct mock upstream with the Tally gateway on the same machine.")
    parser.add_argument("--base-url", default=os.getenv("TALLY_BASE_URL", "http://127.0.0.1:8080"))
    parser.add_argument("--admin-url", default=os.getenv("TALLY_ADMIN_URL", "http://127.0.0.1:8081"))
    parser.add_argument("--mock-url", default=os.getenv("TALLY_MOCK_URL", "http://127.0.0.1:18081"))
    parser.add_argument("--api-key", default=os.getenv("TALLY_API_KEY", "local"))
    parser.add_argument("--metrics-token", default=os.getenv("TALLY_METRICS_TOKEN", "metrics"))
    parser.add_argument("--mock-key", default=os.getenv("MOCK_API_KEY", "mock-key"))
    parser.add_argument("--requests", type=int, default=200, help="measured requests per route")
    parser.add_argument("--warmup", type=int, default=20, help="warm-up requests per route")
    parser.add_argument("--concurrency", type=int, default=20)
    parser.add_argument("--chunk-delay-ms", type=int, default=20)
    parser.add_argument("--cancel-requests", type=int, default=20)
    parser.add_argument("--output", help="write the JSON report to this path")
    args = parser.parse_args()
    if min(args.requests, args.warmup + 1, args.concurrency, args.cancel_requests) <= 0 or args.chunk_delay_ms < 0:
        parser.error("sample counts and concurrency must be positive; chunk delay cannot be negative")

    configure_mock(args.mock_url, args.chunk_delay_ms)
    request("POST", args.mock_url + "/__mock/reset", {})
    direct_url = args.mock_url.rstrip("/")
    gateway_url = args.base_url.rstrip("/")
    if args.warmup:
        direct_warmup = run_batch(direct_url, args.mock_key, args.warmup, args.concurrency, False)
        gateway_warmup = run_batch(gateway_url, args.api_key, args.warmup, args.concurrency, True)
        if direct_warmup["failed"] or gateway_warmup["failed"]:
            raise SystemExit(f"warm-up failed: direct={direct_warmup}, gateway={gateway_warmup}")
    request("POST", args.mock_url + "/__mock/reset", {})

    print(f"RUN direct: {args.requests} requests, concurrency {args.concurrency}", flush=True)
    direct = run_batch(direct_url, args.mock_key, args.requests, args.concurrency, False)
    direct_idle = wait_for_idle(args.mock_url)
    print(f"RUN gateway: {args.requests} requests, concurrency {args.concurrency}", flush=True)
    before = metrics(args.admin_url, args.metrics_token)
    gateway = run_batch(gateway_url, args.api_key, args.requests, args.concurrency, True)
    after = metrics(args.admin_url, args.metrics_token)
    gateway_idle = wait_for_idle(args.mock_url)
    accounting = {
        "reservation": metric_delta(before, after, "tally_reservation_duration_seconds"),
        "settlement": metric_delta(before, after, "tally_settlement_duration_seconds"),
        "project_row_lock_wait": metric_delta(before, after, "tally_project_lock_wait_seconds"),
    }

    print("RUN cancellation resource recovery", flush=True)
    configure_mock(args.mock_url, max(args.chunk_delay_ms, 50))
    cancellation = {}
    for name, url, token, is_gateway in [
        ("direct", direct_url, args.mock_key, False),
        ("gateway", gateway_url, args.api_key, True),
    ]:
        before_cancel = mock_stats(args.mock_url)
        closed = cancel_batch(url, token, args.cancel_requests, args.concurrency, is_gateway)
        idle = wait_for_idle(args.mock_url)
        cancellation[name] = {
            "clients_closed_after_first_content": closed,
            "upstream_cancellations_observed": idle["cancellations"] - before_cancel["cancellations"],
            "active_after_recovery": idle["active"],
        }

    report = {
        "workload": "mock-only; not real model throughput",
        "machine": {"platform": platform.platform(), "python": platform.python_version()},
        "configuration": {
            "requests_per_route": args.requests, "warmup_per_route": args.warmup,
            "concurrency": args.concurrency, "chunk_delay_ms": args.chunk_delay_ms,
            "output_limit_tokens": 64, "stream": True,
        },
        "direct": direct,
        "gateway": gateway,
        "gateway_accounting": accounting,
        "upstream_idle_after_measurement": {
            "direct": direct_idle["active"], "gateway": gateway_idle["active"],
        },
        "cancellation": cancellation,
    }
    output = json.dumps(report, ensure_ascii=False, indent=2)
    if args.output:
        with open(args.output, "w", encoding="utf-8") as handle:
            handle.write(output + "\n")
    print(output)
    if direct["failed"] or gateway["failed"]:
        raise SystemExit("benchmark had failed measured requests")
    if accounting["reservation"]["count"] != args.requests or accounting["settlement"]["count"] != args.requests:
        raise SystemExit("accounting metric counts do not match the measured gateway sample")


if __name__ == "__main__":
    main()
