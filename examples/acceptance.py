#!/usr/bin/env python3
import argparse
import concurrent.futures
import datetime
import json
import os
from pathlib import Path
import socket
import subprocess
import time
import urllib.error
import urllib.request
import uuid

ROOT = Path(__file__).resolve().parent.parent
PROJECT = "tally-p4"


class Runner:
    def __init__(self, keep=False):
        self.keep = keep
        self.env = os.environ.copy()
        self.env.update({
            "TALLY_PORT": "18080",
            "TALLY_ADMIN_PORT": "18081",
            "TALLY_MOCK_PORT": "18082",
            "TALLY_API_KEY": "p4-business",
            "TALLY_MAINTENANCE_TOKEN": "p4-maintenance",
            "TALLY_METRICS_TOKEN": "p4-metrics",
            "TALLY_PROJECT_ID": "default",
        })
        self.base = "http://127.0.0.1:18080"
        self.admin = "http://127.0.0.1:18081"
        self.mock = "http://127.0.0.1:18082"

    def compose(self, *args, capture=False):
        command = ["docker", "compose", "--project-name", PROJECT, "--file", str(ROOT / "compose.yaml"), *args]
        result = subprocess.run(
            command, cwd=ROOT, env=self.env, check=True, text=True,
            stdout=subprocess.PIPE if capture else None,
            stderr=subprocess.PIPE if capture else None,
        )
        return result.stdout if capture else None

    def reset(self, budget, reconcile="60s", grace="1s", interval="500ms"):
        self.compose("down", "--volumes", "--remove-orphans")
        self.env.update({
            "TALLY_BUDGET_TOKENS": str(budget),
            "TALLY_RECONCILE_WINDOW": reconcile,
            "TALLY_FINALIZE_GRACE": grace,
            "TALLY_RECOVERY_INTERVAL": interval,
            "MOCK_SCENARIO": "normal",
            "MOCK_CHUNK_DELAY_MS": "0",
            "MOCK_CHUNK_BYTES": "0",
        })
        self.compose("up", "--detach", "--build", "postgres", "mock", "gateway")
        self.wait(lambda: self.health(), "gateway health", 90)

    def cleanup(self):
        if not self.keep:
            self.compose("down", "--volumes", "--remove-orphans")

    def health(self):
        try:
            status, body, _ = request("GET", self.base + "/healthz")
            return status == 200 and body.get("status") == "ok"
        except (OSError, ValueError):
            return False

    def configure_mock(self, scenario, delay=0):
        status, body, _ = request("POST", self.mock + "/__mock/config", {
            "scenario": scenario, "chunk_delay_ms": delay, "chunk_bytes": 0,
        })
        require(status == 200, f"mock configuration failed: {status} {body}")

    def mock_stats(self):
        status, body, _ = request("GET", self.mock + "/__mock/stats")
        require(status == 200, f"mock stats failed: {body}")
        return body

    def metrics(self):
        status, body, _ = request(
            "GET", self.admin + "/metrics", token="p4-metrics", raw=True,
        )
        require(status == 200, f"metrics failed: {body}")
        values = {}
        for line in body.splitlines():
            name, value = line.split(" ", 1)
            values[name] = float(value)
        return values

    def sql(self, query):
        return self.compose(
            "exec", "-T", "postgres", "psql", "-U", "tally", "-d", "tally",
            "-AtX", "-c", query, capture=True,
        ).strip()

    def ledger(self, request_id):
        status, body, _ = request(
            "GET", self.base + "/api/ledger/" + request_id, token="p4-business",
        )
        require(status == 200, f"ledger lookup failed: {status} {body}")
        return body

    def reconcile(self, request_id, evidence):
        status, body, _ = request(
            "POST", self.admin + f"/api/ledger/{request_id}/reconcile",
            evidence, token="p4-maintenance",
        )
        require(status == 200, f"evidence import failed: {status} {body}")
        return body

    def wait(self, predicate, description, timeout=20):
        deadline = time.monotonic() + timeout
        last = None
        while time.monotonic() < deadline:
            try:
                last = predicate()
                if last:
                    return last
            except (OSError, ValueError, subprocess.CalledProcessError) as error:
                last = error
            time.sleep(0.1)
        raise AssertionError(f"timed out waiting for {description}: {last}")

    def invariant(self):
        result = self.sql("""
WITH sums AS (
    SELECT COALESCE(sum(l.frozen_delta), 0)::bigint AS frozen,
           COALESCE(sum(l.charged_delta), 0)::bigint AS charged
    FROM quota_ledger l
    JOIN request_attempt a ON a.attempt_id = l.attempt_id
    JOIN llm_request r ON r.request_id = a.request_id
    WHERE r.project_id = 'default'
)
SELECT CASE WHEN q.frozen_tokens = sums.frozen
    AND q.charged_tokens = sums.charged
    AND q.budget_tokens + GREATEST(-(q.budget_tokens - q.frozen_tokens - q.charged_tokens), 0)
      = GREATEST(q.budget_tokens - q.frozen_tokens - q.charged_tokens, 0)
      + q.frozen_tokens + q.charged_tokens
    THEN 1 ELSE 0 END
FROM project_quota q, sums WHERE q.project_id = 'default';
""")
        require(result == "1", f"ledger invariant failed: {result}")
        return True


def request(method, url, body=None, token=None, raw=False, timeout=30):
    headers = {}
    data = None
    if body is not None:
        data = json.dumps(body, ensure_ascii=False).encode()
        headers["Content-Type"] = "application/json"
    if token:
        headers["Authorization"] = "Bearer " + token
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as response:
            payload = response.read()
            status = response.status
            response_headers = dict(response.headers.items())
    except urllib.error.HTTPError as error:
        payload = error.read()
        status = error.code
        response_headers = dict(error.headers.items())
    if raw:
        return status, payload.decode(), response_headers
    return status, json.loads(payload) if payload else None, response_headers


def open_chat(runner, output_tokens, key=None, model="mock-qwen", content="你好", thinking=False):
    body = {
        "model": model,
        "messages": [{"role": "user", "content": content}],
        "stream": True,
        "stream_options": {"include_usage": True},
        "max_completion_tokens": output_tokens,
    }
    if thinking:
        body["enable_thinking"] = True
    headers = {
        "Authorization": "Bearer p4-business",
        "Content-Type": "application/json",
        "Idempotency-Key": key or str(uuid.uuid4()),
    }
    req = urllib.request.Request(
        runner.base + "/v1/chat/completions", data=json.dumps(body, ensure_ascii=False).encode(),
        headers=headers, method="POST",
    )
    try:
        response = urllib.request.urlopen(req, timeout=45)
        return response.status, response, dict(response.headers.items()), None
    except urllib.error.HTTPError as error:
        payload = error.read()
        parsed = json.loads(payload) if payload else None
        return error.code, None, dict(error.headers.items()), parsed


def sse_events(response):
    lines = []
    while True:
        line = response.readline()
        if not line:
            if lines:
                yield "".join(lines)
            return
        decoded = line.decode().rstrip("\r\n")
        if decoded == "":
            if lines:
                yield "\n".join(lines)
                lines = []
            continue
        lines.append(decoded)


def event_data(event):
    return "\n".join(line[5:].lstrip() for line in event.splitlines() if line.startswith("data:"))


def complete_chat(runner, output_tokens, key=None):
    status, response, headers, error = open_chat(runner, output_tokens, key)
    require(status == 200, f"chat failed: {status} {error}")
    events = list(sse_events(response))
    response.close()
    return headers["X-Request-Id"], events


def reservation_output(runner, reserved, budget):
    status, response, headers, error = open_chat(runner, 32768)
    if response:
        response.close()
    require(status == 402, f"reservation probe did not fail cleanly: {status} {error}")
    estimate = int(headers["X-Input-Estimate"])
    margins = int(runner.env.get("TALLY_INPUT_MARGIN_TOKENS", "32")) + int(runner.env.get("TALLY_OUTPUT_MARGIN_TOKENS", "10"))
    output = reserved - estimate - margins
    require(0 < output < 32768, f"cannot construct reservation {reserved}: estimate={estimate}")
    require(reserved <= budget, "reservation exceeds scenario budget")
    return output


def evidence_for(view, input_tokens=93, output_tokens=75):
    require(view.get("provider_request_id"), "attempt has no provider request ID")
    return {
        "attempt_id": view["attempt_id"],
        "provider": view["provider"],
        "provider_account_scope": view["provider_account_scope"],
        "model": view["model"],
        "provider_request_id": view["provider_request_id"],
        "source": "provider_audit",
        "recorded_at": datetime.datetime.now(datetime.timezone.utc).isoformat(),
        "input_tokens": input_tokens,
        "output_tokens": output_tokens,
        "total_tokens": input_tokens + output_tokens,
    }


def concurrency(runner):
    runner.reset(10000)
    runner.configure_mock("hold")
    output = reservation_output(runner, 1000, 10000)

    def call(_):
        return open_chat(runner, output)

    with concurrent.futures.ThreadPoolExecutor(max_workers=100) as pool:
        results = list(pool.map(call, range(100)))
    open_responses = []
    statuses = []
    for status, response, _, error in results:
        statuses.append(status)
        if response:
            first = next(sse_events(response), None)
            require(first is not None, "admitted stream had no first event")
            open_responses.append(response)
        else:
            require(status == 402, f"unexpected concurrent response: {status} {error}")
    require(statuses.count(200) == 10 and statuses.count(402) == 90, f"unexpected status counts: {statuses}")
    stats = runner.mock_stats()
    metrics = runner.metrics()
    require(stats["requests"] == 10, f"upstream received {stats['requests']} requests")
    require(metrics["tally_frozen_tokens"] == 10000, f"wrong frozen total: {metrics}")
    for response in open_responses:
        response.close()
    runner.wait(lambda: runner.mock_stats()["active"] == 0, "upstream cancellation")
    runner.wait(lambda: runner.sql("SELECT count(*) FROM request_attempt WHERE status = 'UNCERTAIN';") == "10", "uncertain transitions")
    runner.invariant()
    return {
        "accepted": 10, "rejected": 90, "reservation_per_request": 1000,
        "upstream_requests": stats["requests"], "frozen_tokens": int(metrics["tally_frozen_tokens"]),
        "active_after_disconnect": runner.mock_stats()["active"], "uncertain_after_disconnect": 10,
        "ledger_invariant": True,
    }


def disconnect(runner, model, evidence_path, existing_request_id=None):
    if existing_request_id:
        require(evidence_path, "--request-id requires --evidence")
        before = runner.ledger(existing_request_id)
        evidence = json.loads(Path(evidence_path).read_text(encoding="utf-8"))
        reconciled = runner.reconcile(existing_request_id, evidence)
        after = runner.ledger(existing_request_id)
        runner.invariant()
        return {
            "real_provider": before["provider"] != "mock", "model": before["model"],
            "request_id": existing_request_id, "before": before,
            "reconcile": reconciled, "after": after, "ledger_invariant": True,
        }

    real = model != "mock-qwen"
    runner.reset(100000 if real else 2000, reconcile="24h" if real else "60s")
    runner.configure_mock("normal", delay=250)
    status, response, headers, error = open_chat(
        runner, 256, model=model, content="请解释为什么天空是蓝色的。", thinking=real,
    )
    require(status == 200, f"disconnect call failed: {status} {error}")
    saw_reasoning = False
    for event in sse_events(response):
        data = event_data(event)
        if data == "[DONE]":
            break
        try:
            chunk = json.loads(data)
            delta = chunk["choices"][0]["delta"]
        except (ValueError, KeyError, IndexError, TypeError):
            continue
        if delta.get("reasoning_content"):
            saw_reasoning = True
            break
    request_id = headers["X-Request-Id"]
    response.close()
    require(saw_reasoning, "stream ended before a reasoning chunk arrived")
    runner.wait(lambda: runner.ledger(request_id)["accounting_status"] in ("UNCERTAIN", "SETTLED"), "post-disconnect accounting")
    before = runner.ledger(request_id)
    require(before["accounting_status"] == "UNCERTAIN", f"disconnect unexpectedly obtained final usage: {before['accounting_status']}")
    require(before["usage"] is None, "uncertain attempt contains fabricated usage")
    result = {"real_provider": real, "model": model, "request_id": request_id, "before": before}
    if evidence_path:
        evidence = json.loads(Path(evidence_path).read_text(encoding="utf-8"))
        result["reconcile"] = runner.reconcile(request_id, evidence)
        result["after"] = runner.ledger(request_id)
    elif not real:
        evidence = evidence_for(before)
        result["reconcile"] = runner.reconcile(request_id, evidence)
        result["after"] = runner.ledger(request_id)
        require(result["after"]["usage"]["total_tokens"] == 168, "mock audit evidence was not applied")
    else:
        print(f"REAL_DISCONNECT_PENDING request_id={request_id}; keep this Compose project and import the verified audit with --request-id", flush=True)
        raise AssertionError("real disconnect is UNCERTAIN; supply --evidence with the verified provider audit JSON")
    runner.invariant()
    result["ledger_invariant"] = True
    return result


def recovery(runner):
    runner.reset(1000, reconcile="2s", grace="1s", interval="250ms")
    settled_id, _ = complete_chat(runner, 64)
    reserved_request = str(uuid.uuid4())
    reserved_attempt = str(uuid.uuid4())
    flight_request = str(uuid.uuid4())
    flight_attempt = str(uuid.uuid4())
    fixture = f"""
BEGIN;
INSERT INTO llm_request (request_id, project_id, request_digest) VALUES
('{reserved_request}', 'default', 'p4-reserved-crash'),
('{flight_request}', 'default', 'p4-flight-crash');
INSERT INTO request_attempt (
    attempt_id, request_id, boot_id, provider, provider_account_scope, model,
    request_deadline, metering_version, input_content_tokens, input_overhead_tokens,
    input_margin_tokens, output_limit_tokens, output_margin_tokens, reserved_tokens, status
) VALUES
('{reserved_attempt}', '{reserved_request}', 'p4-crashed-boot', 'mock', 'mock-local-default', 'mock-qwen',
 now() + interval '1 hour', 'p4-fixture', 0, 0, 0, 90, 10, 100, 'RESERVED'),
('{flight_attempt}', '{flight_request}', 'p4-crashed-boot', 'mock', 'mock-local-default', 'mock-qwen',
 now() + interval '1 hour', 'p4-fixture', 0, 0, 0, 90, 10, 100, 'IN_FLIGHT');
INSERT INTO quota_ledger (attempt_id, event_seq, event_type, frozen_delta, charged_delta, actor) VALUES
('{reserved_attempt}', 1, 'RESERVED', 100, 0, 'p4-fixture'),
('{flight_attempt}', 1, 'RESERVED', 100, 0, 'p4-fixture'),
('{flight_attempt}', 2, 'IN_FLIGHT', 0, 0, 'p4-fixture');
UPDATE project_quota SET frozen_tokens = frozen_tokens + 200 WHERE project_id = 'default';
COMMIT;
"""
    runner.sql(fixture)
    runner.compose("kill", "--signal", "KILL", "gateway")
    runner.compose("up", "--detach", "gateway")
    runner.wait(runner.health, "first recovery health", 45)
    runner.wait(lambda: runner.ledger(reserved_request)["accounting_status"] == "RELEASED", "reserved release")
    runner.wait(lambda: runner.ledger(flight_request)["accounting_status"] == "CONSERVATIVE_SETTLED", "in-flight conservative settlement")
    require(runner.ledger(settled_id)["accounting_status"] == "SETTLED", "settled attempt changed during recovery")
    first_metrics = runner.metrics()
    require(first_metrics["tally_frozen_tokens"] == 0, f"recovery left frozen tokens: {first_metrics}")
    require(first_metrics["tally_charged_tokens"] == 121, f"recovery charged total is wrong: {first_metrics}")
    require(runner.mock_stats()["requests"] == 1, "recovery replayed an upstream request")
    runner.invariant()

    runner.compose("kill", "--signal", "KILL", "gateway")
    runner.compose("up", "--detach", "gateway")
    runner.wait(runner.health, "second recovery health", 45)
    time.sleep(1)
    second_metrics = runner.metrics()
    require(second_metrics["tally_frozen_tokens"] == first_metrics["tally_frozen_tokens"], "repeat recovery changed frozen total")
    require(second_metrics["tally_charged_tokens"] == first_metrics["tally_charged_tokens"], "repeat recovery changed charged total")
    require(runner.mock_stats()["requests"] == 1, "repeat recovery replayed upstream work")
    runner.invariant()
    return {
        "reserved_after_restart": runner.ledger(reserved_request)["accounting_status"],
        "in_flight_after_restart": runner.ledger(flight_request)["accounting_status"],
        "settled_after_restart": runner.ledger(settled_id)["accounting_status"],
        "upstream_requests": runner.mock_stats()["requests"],
        "frozen_tokens": int(second_metrics["tally_frozen_tokens"]),
        "charged_tokens": int(second_metrics["tally_charged_tokens"]),
        "repeat_recovery_idempotent": True, "ledger_invariant": True,
    }


def late_evidence(runner):
    runner.reset(1000, reconcile="2s", grace="1s", interval="250ms")
    runner.configure_mock("no-usage")
    output = reservation_output(runner, 400, 1000)
    request_id, _ = complete_chat(runner, output)
    runner.wait(lambda: runner.ledger(request_id)["accounting_status"] == "CONSERVATIVE_SETTLED", "conservative settlement")
    conservative = runner.ledger(request_id)
    require(conservative["reservation"]["reserved_tokens"] == 400, "scenario reservation is not 400")
    require(conservative["usage"] is None and conservative["charged_tokens"] == 400, "conservative accounting is wrong")
    require(conservative["quota"]["available_tokens"] == 600, "wrong conservative available balance")
    evidence = evidence_for(conservative)
    adjusted = runner.reconcile(request_id, evidence)
    require(adjusted["adjustment_tokens"] == -232, f"wrong late adjustment: {adjusted}")
    settled = runner.ledger(request_id)
    require(settled["quota"]["available_tokens"] == 832, f"wrong adjusted balance: {settled['quota']}")
    duplicate = runner.reconcile(request_id, evidence)
    require(duplicate["duplicate"] and duplicate["adjustment_tokens"] == 0, f"duplicate evidence changed result: {duplicate}")
    require(runner.ledger(request_id)["quota"]["available_tokens"] == 832, "duplicate evidence changed balance")
    runner.invariant()

    race_id, _ = complete_chat(runner, output)
    runner.wait(lambda: runner.ledger(race_id)["accounting_status"] == "UNCERTAIN", "race attempt uncertain state")
    race_view = runner.ledger(race_id)
    race_evidence = evidence_for(race_view)
    deadline = datetime.datetime.fromisoformat(race_view["reconcile_deadline"].replace("Z", "+00:00"))
    delay = (deadline - datetime.datetime.now(datetime.timezone.utc)).total_seconds() - 0.05
    if delay > 0:
        time.sleep(delay)
    with concurrent.futures.ThreadPoolExecutor(max_workers=8) as pool:
        list(pool.map(lambda _: runner.reconcile(race_id, race_evidence), range(8)))
    runner.wait(lambda: runner.ledger(race_id)["accounting_status"] == "SETTLED", "race evidence settlement")
    final = runner.ledger(race_id)
    require(final["charged_tokens"] == 168, f"race charged wrong amount: {final}")
    require(final["quota"]["available_tokens"] == 664, f"race final balance is wrong: {final['quota']}")
    close_count = runner.sql(f"SELECT count(*) FROM quota_ledger WHERE attempt_id = '{race_view['attempt_id']}' AND event_type IN ('RELEASED', 'SETTLED_DIRECT', 'CONSERVATIVE_SETTLED');")
    require(close_count == "1", f"race closed freeze more than once: {close_count}")
    runner.invariant()
    return {
        "reserved_tokens": 400, "conservative_charge": 400, "late_usage": 168,
        "adjustment_tokens": adjusted["adjustment_tokens"], "available_after_adjustment": 832,
        "duplicate_adjustment": duplicate["adjustment_tokens"], "race_final_charge": final["charged_tokens"],
        "race_available_tokens": final["quota"]["available_tokens"], "race_close_events": int(close_count),
        "ledger_invariant": True,
    }


def idempotency(runner):
    runner.reset(10000)
    runner.configure_mock("hold")
    output = reservation_output(runner, 1000, 10000)
    key = str(uuid.uuid4())

    def call(_):
        return open_chat(runner, output, key=key)

    with concurrent.futures.ThreadPoolExecutor(max_workers=20) as pool:
        results = list(pool.map(call, range(20)))
    statuses = [item[0] for item in results]
    require(statuses.count(200) == 1 and statuses.count(409) == 19, f"idempotency statuses: {statuses}")
    for _, response, _, _ in results:
        if response:
            next(sse_events(response), None)
            response.close()
    require(runner.mock_stats()["requests"] == 1, "same-key calls reached upstream more than once")

    retry_key = str(uuid.uuid4())
    status, response, _, error = open_chat(runner, 32768, key=retry_key)
    require(status == 402 and response is None, f"insufficient-funds probe failed: {status} {error}")
    runner.sql("UPDATE project_quota SET budget_tokens = 100000 WHERE project_id = 'default';")
    status, response, _, error = open_chat(runner, 32768, key=retry_key)
    require(status == 200, f"original key was not reusable: {status} {error}")
    next(sse_events(response), None)
    response.close()
    status, response, _, error = open_chat(runner, 32768, key=retry_key, content="不同内容")
    require(status == 422 and response is None, f"conflicting key was accepted: {status} {error}")
    require(runner.mock_stats()["requests"] == 2, "conflict or duplicate caused an extra upstream call")
    runner.wait(lambda: runner.mock_stats()["active"] == 0, "idempotency stream cleanup")
    runner.invariant()
    return {
        "same_key_admitted": 1, "same_key_duplicates": 19,
        "key_reused_after_insufficient_funds": True, "different_content_status": 422,
        "upstream_requests": 2, "ledger_invariant": True,
    }


def blocked_trailer(runner):
    runner.reset(10000, reconcile="60s")
    runner.configure_mock("normal", delay=150)
    status, response, _, error = open_chat(runner, 64)
    require(status == 200, f"tail-block call failed: {status} {error}")
    first = next(sse_events(response), None)
    require(first is not None, "tail-block call had no first event")
    lock = subprocess.Popen(
        ["docker", "compose", "--project-name", PROJECT, "--file", str(ROOT / "compose.yaml"),
         "exec", "-T", "postgres", "psql", "-U", "tally", "-d", "tally", "-AtX", "-c",
         "BEGIN; SELECT * FROM project_quota WHERE project_id = 'default' FOR UPDATE; SELECT pg_sleep(3); COMMIT;"],
        cwd=ROOT, env=runner.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
    )
    received = []

    def read_rest():
        received.extend(sse_events(response))
        response.close()

    with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
        pending = pool.submit(read_rest)
        time.sleep(0.2)
        try:
            pending.result(timeout=1.2)
            raise AssertionError("final events arrived while settlement was blocked")
        except concurrent.futures.TimeoutError:
            pass
        early_data = [event_data(event) for event in received]
        require(not any(data == "[DONE]" or '"usage"' in data for data in early_data), "usage or DONE leaked before settlement")
        require(lock.poll() is None, "database lock was not held during the check")
        pending.result(timeout=15)
    require(lock.wait(timeout=10) == 0, "database lock command failed")
    final_data = [event_data(event) for event in received]
    require(any(data == "[DONE]" for data in final_data), "DONE was not delivered after settlement")
    require(any('"usage"' in data for data in final_data), "usage was not delivered after settlement")
    runner.invariant()
    return {"usage_and_done_blocked_before_commit": True, "delivered_after_commit": True, "ledger_invariant": True}


def require(condition, message):
    if not condition:
        raise AssertionError(message)


def main():
    parser = argparse.ArgumentParser(description="Run Tally P4 acceptance scenarios with isolated Docker Compose resources.")
    parser.add_argument("--scenario", choices=["all", "concurrency", "disconnect", "recovery", "late-evidence", "idempotency", "blocked-trailer"], default="all")
    parser.add_argument("--model", default="mock-qwen", choices=["mock-qwen", "qwen3.8-flash", "deepseek-flash"], help="disconnect scenario model; real models require provider credentials")
    parser.add_argument("--evidence", help="verified provider audit JSON for a real disconnect")
    parser.add_argument("--request-id", help="existing disconnect request to reconcile without starting a new upstream call")
    parser.add_argument("--keep", action="store_true", help="keep the final Compose project and volume for inspection")
    parser.add_argument("--output", type=Path, help="write the JSON report to this path")
    args = parser.parse_args()
    if (args.model != "mock-qwen" or args.request_id) and args.scenario != "disconnect":
        parser.error("--model and --request-id are only valid with --scenario disconnect")
    if args.request_id and not args.evidence:
        parser.error("--request-id requires --evidence")

    runner = Runner(keep=args.keep)
    scenarios = {
        "concurrency": lambda: concurrency(runner),
        "disconnect": lambda: disconnect(runner, args.model, args.evidence, args.request_id),
        "recovery": lambda: recovery(runner),
        "late-evidence": lambda: late_evidence(runner),
        "idempotency": lambda: idempotency(runner),
        "blocked-trailer": lambda: blocked_trailer(runner),
    }
    selected = list(scenarios) if args.scenario == "all" else [args.scenario]
    report = {"mode": "mock" if args.model == "mock-qwen" else "real-provider", "results": {}}
    try:
        for name in selected:
            print(f"RUN {name}", flush=True)
            report["results"][name] = scenarios[name]()
            print(f"PASS {name}", flush=True)
        report["passed"] = True
    except Exception as error:
        report["passed"] = False
        report["error"] = f"{type(error).__name__}: {error}"
        raise
    finally:
        if args.output:
            args.output.parent.mkdir(parents=True, exist_ok=True)
            args.output.write_text(json.dumps(report, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
        try:
            runner.cleanup()
        except subprocess.CalledProcessError as error:
            if report.get("passed"):
                raise
            print(f"cleanup failed: {error}", flush=True)
    print(json.dumps(report, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    try:
        main()
    except (AssertionError, subprocess.CalledProcessError, urllib.error.URLError, socket.error) as error:
        print(f"FAIL: {error}", flush=True)
        raise SystemExit(1)
