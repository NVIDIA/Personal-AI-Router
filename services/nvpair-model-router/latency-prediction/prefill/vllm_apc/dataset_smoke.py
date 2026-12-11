# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Replay the two archived ten-conversation samples against a running chat engine."""

import argparse
import hashlib
import json
import time
from pathlib import Path
from urllib.request import Request, urlopen
from uuid import uuid4


DATA = Path(__file__).resolve().parent / "data"
SAMPLES = DATA / "samples"


def plan(sample):
    rows = []
    for index, conversation in enumerate(sample["conversations"][:10]):
        messages = conversation["messages"]
        for end, msg in enumerate(messages):
            if msg["role"] == "user":
                rows.append((index, end // 2, conversation["id"], messages[:end + 1]))
    if sample["order"] == "interleaved":
        rows.sort(key=lambda row: (row[1], row[0]))
    return rows


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", required=True, help="Base URL of the chat service")
    parser.add_argument("--model", required=True)
    args = parser.parse_args()
    run = DATA / "runs" / f"datasets-{uuid4().hex}"
    run.mkdir(parents=True)
    print(run, flush=True)
    for name in ("ultrachat", "multichallenge"):
        sample_path = SAMPLES / f"{name}_10.json"
        data = sample_path.read_bytes()
        sample = json.loads(data)
        requests = plan(sample)
        rows = []
        report = dict(dataset=sample["dataset"], source=str(sample_path.relative_to(DATA)),
                      sha256=hashlib.sha256(data).hexdigest(), model=args.model,
                      order=sample["order"], conversations=10, planned=len(requests),
                      max_tokens=16, temperature=0, rows=rows)
        path = run / f"{name}.json"
        for index, turn, sample_id, messages in requests:
            body = dict(model=args.model, messages=messages, temperature=0, max_tokens=16,
                        chat_template_kwargs={"enable_thinking": False})
            req = Request(args.url.rstrip("/") + "/v1/chat/completions",
                          json.dumps(body).encode(), {"Content-Type": "application/json"})
            start = time.monotonic()
            with urlopen(req, timeout=180) as response:
                output = json.load(response)
            rows.append(dict(conversation=index, id=sample_id, turn=turn,
                             elapsed_seconds=time.monotonic()-start,
                             usage=output["usage"], choice=output["choices"][0]))
            prompt = sum(r["usage"]["prompt_tokens"] for r in rows)
            hits = [r["usage"].get("prompt_tokens_details", {}).get("cached_tokens")
                    for r in rows]
            report["summary"] = dict(completed=len(rows), prompt_tokens=prompt,
                                     cached_tokens=sum(hits) if None not in hits else None,
                                     elapsed_seconds=sum(r["elapsed_seconds"] for r in rows))
            tmp = path.with_suffix(".tmp")
            tmp.write_text(json.dumps(report, ensure_ascii=False, indent=2), encoding="utf8")
            tmp.replace(path)
        print(name, report["summary"], flush=True)


if __name__ == "__main__":
    main()
