# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Compare two independent replicas, with only B prewarmed for each query."""

import argparse
import json
from datetime import datetime, timezone
from pathlib import Path
from urllib.request import Request, urlopen
from uuid import uuid4

from . import CacheDirectory, Deployment, QueryRouter, StateCacheDirectory, TokenizerAdapter


def post(url, path, payload):
    request = Request(url.rstrip("/") + path, json.dumps(payload).encode(),
                      {"Content-Type": "application/json"})
    with urlopen(request, timeout=180) as response:
        return json.load(response)


def compare(urls, model, tag):
    rows = []
    for case in ("repeat", "branch"):
        stem = case + " " + tag + " " + "alpha beta gamma delta epsilon " * 32
        warm = stem + "red orange yellow " * 18 + "Reply OK."
        query = warm if case == "repeat" else stem + "blue green violet " * 18 + "Reply OK."

        def encode(device, text):
            result = post(urls[device], "/tokenize", dict(model=model, content=text, prompt=text))
            return result.get("tokens", result.get("token_ids"))

        def generate(device, text):
            return post(urls[device], "/v1/completions",
                        dict(model=model, prompt=text, temperature=0, max_tokens=8))

        warm_result = generate("B", warm)
        warm_ids = encode("B", warm)
        ids = {device: encode(device, query) for device in urls}
        if not warm_ids or not ids["A"] or ids["A"] != ids["B"]:
            raise ValueError("missing or incompatible token IDs")
        history = CacheDirectory(model, 64)
        history.record_completed("B", warm_ids)
        adapters = [TokenizerAdapter(Deployment(d, model, d), lambda _, v=ids[d]: v)
                    for d in urls]

        def selected(reader):
            return QueryRouter([(a, reader) for a in adapters]).route(query).device_id

        states = StateCacheDirectory(model, 64)
        snapshot_only = selected(states)
        states.record_completed("B", warm_ids)
        choices = dict(snapshot=snapshot_only, default_route=selected(states),
                       prefix_history=selected(history))
        repeats = {d: states.lookup([d], ids[d])[d].exact_repeat_at is not None
                   for d in urls}
        estimates = {d: history.lookup([d], ids[d])[d].estimated_tokens for d in urls}
        results = {d: generate(d, query) for d in urls}
        actual = {d: r["usage"]["prompt_tokens_details"]["cached_tokens"]
                  for d, r in results.items()}
        rows.append(dict(case=case, input_tokens=len(ids["A"]), warmup_query=warm,
                         warmup_B=warm_result, query=query, choices=choices,
                         history_estimate=estimates, exact_repeat_observed=repeats,
                         default_reason="exact_repeat" if any(repeats.values())
                         else "registration_order", results=results, actual=actual,
                         missed_vs_best={k: max(actual.values()) - actual[d]
                                         for k, d in choices.items()}))
    return rows


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for option in ("a", "b", "model"):
        parser.add_argument("--" + option, required=True)
    args = parser.parse_args()
    tag = uuid4().hex
    urls = {"A": args.a, "B": args.b}
    report = dict(timestamp=datetime.now(timezone.utc).isoformat(), model=args.model,
                  endpoints=urls, block_size=64, cases=compare(urls, args.model, tag))
    path = Path(__file__).resolve().parent / "data" / "runs" / f"dual-mac-{tag}.json"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(report, indent=2), encoding="utf8")
    print(path)
