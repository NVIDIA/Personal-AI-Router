"""Calling models: a small protocol plus an OpenAI-compatible HTTP client.

Models are never part of this module.  ``LLMClient`` is the only thing the
collection tooling depends on: pass the built-in ``OpenAICompatibleClient``
(configured from a ``models.yaml`` endpoint) or any object with a
``complete(prompt, **options) -> Completion`` method.
"""

import json
import time
import urllib.error
import urllib.request
from dataclasses import dataclass
from typing import Protocol

from ..registry import ModelSpec


@dataclass
class Completion:
    """One model answer.  ``error`` is "" on success."""

    text: str = ""
    prompt_tokens: int | None = None
    completion_tokens: int | None = None
    reasoning_tokens: int | None = None
    ttft_s: float | None = None
    e2e_s: float | None = None
    prefill_tps: float | None = None
    decode_tps: float | None = None
    error: str = ""


class LLMClient(Protocol):
    name: str

    def complete(self, prompt: str, **options) -> Completion: ...


class OpenAICompatibleClient:
    """``POST {base_url}/chat/completions`` client on the standard library.

    Transport failures are retried; when they persist the returned
    ``Completion`` carries ``error`` instead of raising, so a long collection
    run records the failed query and moves on.
    """

    def __init__(
        self,
        base_url,
        model,
        name=None,
        timeout=600.0,
        retries=2,
        backoff=2.0,
        extra_body=None,
        headers=None,
    ):
        self.base_url = base_url.rstrip("/")
        self.model = model
        self.name = name or model
        self.timeout = timeout
        self.retries = retries
        self.backoff = backoff
        self.extra_body = dict(extra_body or {})
        self.headers = dict(headers or {})

    @classmethod
    def from_spec(cls, spec: ModelSpec, **kwargs):
        if not spec.endpoint_url:
            raise ValueError(
                f"model {spec.name!r} has no endpoint in the registry"
            )
        return cls(
            spec.endpoint_url,
            spec.endpoint_model or spec.name,
            name=spec.name,
            **kwargs,
        )

    def complete(
        self,
        prompt,
        max_tokens=None,
        temperature=None,
        reasoning_effort=None,
        **options,
    ):
        body = {
            "model": self.model,
            "messages": [{"role": "user", "content": prompt}],
        }
        if max_tokens is not None:
            body["max_tokens"] = max_tokens
        if temperature is not None:
            body["temperature"] = temperature
        if reasoning_effort is not None:
            body["reasoning_effort"] = reasoning_effort
        body.update(self.extra_body)
        body.update(options)
        payload = json.dumps(body).encode("utf-8")
        headers = {"Content-Type": "application/json", **self.headers}
        started = time.perf_counter()
        last_error = ""
        for attempt in range(self.retries + 1):
            request = urllib.request.Request(
                self.base_url + "/chat/completions",
                data=payload,
                headers=headers,
                method="POST",
            )
            try:
                with urllib.request.urlopen(
                    request, timeout=self.timeout
                ) as response:
                    answer = json.loads(response.read().decode("utf-8"))
                return self._parse(answer, time.perf_counter() - started)
            except urllib.error.HTTPError as error:
                last_error = f"HTTP {error.code}: {error.reason}"
                if error.code < 500 and error.code != 429:
                    break
            except (urllib.error.URLError, TimeoutError, OSError) as error:
                last_error = f"{type(error).__name__}: {error}"
            except (ValueError, KeyError, IndexError) as error:
                last_error = f"bad response: {type(error).__name__}: {error}"
                break
            if attempt < self.retries:
                time.sleep(self.backoff * (attempt + 1))
        return Completion(
            error=last_error, e2e_s=time.perf_counter() - started
        )

    def _parse(self, answer, elapsed):
        message = answer["choices"][0]["message"]
        usage = answer.get("usage") or {}
        details = usage.get("completion_tokens_details") or {}
        metrics = answer.get("metrics") or {}
        latency = metrics.get("request_latency") or {}
        completion = Completion(
            text=message.get("content") or "",
            prompt_tokens=usage.get("prompt_tokens"),
            completion_tokens=usage.get("completion_tokens"),
            reasoning_tokens=details.get("reasoning_tokens"),
            e2e_s=elapsed,
        )
        if latency.get("start_to_first_token_ms") is not None:
            completion.ttft_s = latency["start_to_first_token_ms"] / 1000.0
        prefill_tokens = (metrics.get("prefill") or {}).get("tokens")
        decode_tokens = (metrics.get("decode") or {}).get("tokens")
        first_to_done = latency.get("first_token_to_done_ms")
        if prefill_tokens and completion.ttft_s:
            completion.prefill_tps = prefill_tokens / completion.ttft_s
        if decode_tokens and first_to_done:
            completion.decode_tps = decode_tokens / (first_to_done / 1000.0)
        return completion
