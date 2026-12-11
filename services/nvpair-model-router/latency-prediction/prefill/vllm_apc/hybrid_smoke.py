# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Measure pre-generation evidence and post-generation hits on one Splash instance."""

import argparse
import json
from datetime import datetime, timezone
from pathlib import Path
from urllib.error import HTTPError
from urllib.request import Request, urlopen
from uuid import uuid4

from . import CacheDirectory, Deployment, QueryRouter, StateCacheDirectory, TokenizerAdapter


def run(base, model, device, block_size):
    def call(path, body=None):
        data = None if body is None else json.dumps(body).encode()
        request = Request(base.rstrip("/") + path, data, {"Content-Type": "application/json"})
        try:
            with urlopen(request, timeout=150) as response:
                raw = response.read()
                status = response.status
        except HTTPError as exc:
            status, raw = exc.code, exc.read()
        try:
            return status, json.loads(raw)
        except ValueError:
            return status, {"non_json": True}

    def required(path, body):
        status, answer = call(path, body)
        if status != 200:
            raise RuntimeError(f"{path} returned {status}: {answer}")
        return answer

    def encode(query):
        result = required("/tokenize", {"model": model, "prompt": query, "content": query})
        ids = result.get("tokens", result.get("token_ids"))
        if not isinstance(ids, list) or not all(type(i) is int for i in ids):
            raise ValueError("invalid tokenizer response")
        return ids

    checks = {}
    for path in ("/openapi.json", "/v1/worker/status", "/v1/cache/snapshot", "/slots"):
        status, info = call(path)
        checks[path] = {"status": status, "response": info}
    history = CacheDirectory(model, block_size)
    states = StateCacheDirectory(model, block_size)
    deployment = Deployment(device, model, device + "-splash")
    adapter = TokenizerAdapter(deployment, encode)
    router = QueryRouter([(adapter, states)])
    stem = "Cache test. " + "alpha beta gamma delta epsilon " * 32
    original = stem + "red orange yellow " * 18 + "Reply OK."
    variant = stem + "blue green violet " * 18 + "Reply OK."
    rows = []
    previous = []
    for label, query in (("warmup", original), ("repeat", original), ("branch", variant)):
        ids = encode(query)
        common = next((i for i, (a, b) in enumerate(zip(previous, ids)) if a != b),
                      min(len(previous), len(ids)))
        selected = router.route(query)
        key = selected.instance_id
        body = {"model": model, "prompt": query}
        status, probe = call("/v1/cache/probe", body)
        row = dict(case=label, query=query, prompt_tokens=len(ids),
                   shared_tokens_with_previous=common, device=selected.device_id,
                   history_estimate=history.lookup([key], ids)[key].estimated_tokens,
                   snapshot_confirmed=states.lookup([key], ids)[key].confirmed_tokens,
                   metadata_source="no snapshot supplied", probe_status=status,
                   probe_response=probe)
        result = required("/v1/completions", dict(body, temperature=0, max_tokens=8))
        row.update(usage=result["usage"], output=result["choices"][0]["text"])
        rows.append(row)
        history.record_completed(key, ids)
        previous = ids
    return dict(timestamp=datetime.now(timezone.utc).isoformat(), model=model,
                directory_block_size=block_size, endpoint_checks=checks, runs=rows)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", required=True)
    parser.add_argument("--model", required=True)
    parser.add_argument("--device", required=True)
    parser.add_argument("--block-size", type=int, default=64)
    args = parser.parse_args()
    report = run(args.url, args.model, args.device, args.block_size)
    folder = Path(__file__).resolve().parent / "data" / "runs"
    folder.mkdir(parents=True, exist_ok=True)
    path = folder / f"hybrid-{uuid4().hex}.json"
    path.write_text(json.dumps(report, indent=2, ensure_ascii=False), encoding="utf8")
    print(path)
