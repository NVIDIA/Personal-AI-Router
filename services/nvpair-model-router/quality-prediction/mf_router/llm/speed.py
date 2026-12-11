"""Measure a model's prefill and decode speed through an ``LLMClient``."""

import statistics

from ..errors import MFError


def measure_speed(client, prompts, gen_config=None, max_tokens=256):
    """Median prefill / decode tokens per second over ``prompts``.

    Uses the server-reported timings when present; otherwise decode speed
    falls back to ``completion_tokens / e2e_s`` and prefill speed is NaN.
    """
    completions = [
        client.complete(prompt, max_tokens=max_tokens, **(gen_config or {}))
        for prompt in prompts
    ]
    prefill = [c.prefill_tps for c in completions if c.prefill_tps]
    decode = [c.decode_tps for c in completions if c.decode_tps]
    fallback = [
        c.completion_tokens / c.e2e_s
        for c in completions
        if not c.decode_tps and c.completion_tokens and c.e2e_s
    ]
    decode = decode or fallback
    if not decode:
        raise MFError("no completion carried timing information")
    return {
        "prefill_tps": statistics.median(prefill) if prefill else float("nan"),
        "decode_tps": statistics.median(decode),
        "n": len(decode),
    }
