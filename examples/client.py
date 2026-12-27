import json
import os
import urllib.request
import uuid

from openai import APIStatusError, OpenAI


base_url = os.getenv("TALLY_BASE_URL", "http://127.0.0.1:8080").rstrip("/")
client = OpenAI(
    base_url=base_url + "/v1",
    api_key=os.getenv("TALLY_API_KEY", "local"),
    max_retries=0,
)
idempotency_key = str(uuid.uuid4())
body = {
    "model": "mock-qwen",
    "messages": [{"role": "user", "content": "你好"}],
    "stream": True,
    "max_completion_tokens": 256,
}


def show_ledger(path):
    with urllib.request.urlopen(base_url + path) as response:
        print(json.load(response))


try:
    raw_response = client.chat.completions.with_raw_response.create(
        **body,
        extra_headers={"Idempotency-Key": idempotency_key},
    )
    request_id = raw_response.headers["x-request-id"]
    for event in raw_response.parse():
        print(event)
    show_ledger("/api/ledger/" + request_id)
except APIStatusError as error:
    if error.status_code == 409:
        show_ledger(error.response.json()["ledger_url"])
    raise
