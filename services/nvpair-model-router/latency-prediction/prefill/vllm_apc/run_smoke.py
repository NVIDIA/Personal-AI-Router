# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Run two identical raw completions against a running Splash HTTP endpoint."""

import argparse
import json
import sys
from dataclasses import asdict
from datetime import datetime, timezone
from functools import lru_cache
from pathlib import Path
from urllib.request import Request, urlopen
from uuid import uuid4

MODULE = Path(__file__).resolve().parent
if not __package__:  # Allow python run_smoke.py from the standalone folder.
    sys.path.insert(0, str(MODULE.parent))

from vllm_apc import CacheDirectory, Deployment, QueryRouter, TokenizerAdapter


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", required=True, help="Engine base URL")
    parser.add_argument("--device", required=True)
    parser.add_argument("--instance", required=True)
    parser.add_argument("--model", required=True)
    parser.add_argument("--block-size", type=int, default=64)
    args = parser.parse_args()

    def post(path, body):
        request = Request(
            args.url.rstrip("/") + path,
            json.dumps(body).encode(),
            {"Content-Type": "application/json"},
        )
        with urlopen(request, timeout=150) as response:
            return json.load(response)

    @lru_cache(maxsize=1)
    def encode(query):
        body = {"model": args.model, "prompt": query, "content": query}
        response = post("/tokenize", body)
        ids = response.get("tokens", response.get("token_ids"))
        if not isinstance(ids, list) or not all(type(t) is int for t in ids):
            raise ValueError("expected integer token IDs from /tokenize")
        return tuple(ids)

    data = MODULE / "data"
    sample = json.loads((data / "routing_example.json").read_text(encoding="utf8"))
    query = (sample["query"] + " ") * 40 + "Reply with only OK."
    deployment = Deployment(args.device, args.model, args.instance)
    directory = CacheDirectory(args.model, args.block_size)
    router = QueryRouter([(TokenizerAdapter(deployment, encode), directory)])
    output = data / "runs"
    output.mkdir(exist_ok=True)
    stamp = datetime.now(timezone.utc)
    path = output / f"{stamp:%Y%m%dT%H%M%SZ}-{uuid4().hex}.json"
    rows = []
    report = dict(started_at=stamp.isoformat(), query=query,
                  block_size=args.block_size, runs=rows)
    try:
        for _ in range(2):
            selected = router.route(query)
            tokens = encode(query)
            hit = directory.lookup([selected.instance_id], tokens)[selected.instance_id]
            response = post("/v1/completions", dict(
                model=selected.model_id, prompt=query, temperature=0, max_tokens=16,
            ))
            rows.append(dict(selected=asdict(selected), input_tokens=len(tokens),
                             estimate=hit.estimated_tokens, usage=response.get("usage"),
                             output=response["choices"][0]["text"]))
            directory.record_completed(selected.instance_id, tokens)
    except Exception as error:
        report["error"] = str(error)
        raise
    finally:
        path.write_text(json.dumps(report, ensure_ascii=False, indent=2), encoding="utf8")
        print(path)


if __name__ == "__main__":
    main()
