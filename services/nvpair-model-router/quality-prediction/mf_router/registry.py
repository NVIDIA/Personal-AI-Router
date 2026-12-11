"""Model registry: price, speed and endpoint of every routable model.

Read from ``configs/models.yaml``; the order of the ``models`` list is the
model pool order (and therefore the column order of a trained model).
"""

from dataclasses import dataclass
from pathlib import Path

import yaml

from .errors import ConfigError


@dataclass(frozen=True)
class ModelSpec:
    name: str
    tag: str = "cloud"
    price_prompt: float = 0.0
    price_completion: float = 0.0
    price_request: float = 0.0
    prefill_tps: float | None = None
    decode_tps: float | None = None
    speed_source: str = "unknown"
    endpoint_url: str | None = None
    endpoint_api: str = "openai"
    endpoint_model: str | None = None

    @classmethod
    def from_dict(cls, entry):
        price = entry.get("price") or {}
        speed = entry.get("speed") or {}
        endpoint = entry.get("endpoint") or {}
        return cls(
            name=str(entry["name"]),
            tag=str(entry.get("tag", "cloud")),
            price_prompt=float(price.get("prompt", 0.0)),
            price_completion=float(price.get("completion", 0.0)),
            price_request=float(price.get("request", 0.0)),
            prefill_tps=_optional_float(speed.get("prefill_tps")),
            decode_tps=_optional_float(speed.get("decode_tps")),
            speed_source=str(speed.get("source", "unknown")),
            endpoint_url=endpoint.get("url"),
            endpoint_api=str(endpoint.get("api", "openai")),
            endpoint_model=endpoint.get("model"),
        )

    @property
    def speed(self):
        return (self.prefill_tps, self.decode_tps)

    def decision_cost(self, avg_completion_tokens):
        """Cost per routed request in token-price units: completion price +
        request fee amortized over the average response length + prompt
        price."""
        return (
            self.price_completion
            + self.price_request / avg_completion_tokens
            + self.price_prompt
        )

    def request_cost(self, prompt_tokens, completion_tokens):
        if prompt_tokens is None or completion_tokens is None:
            return float("nan")
        return (
            self.price_prompt * prompt_tokens
            + self.price_completion * completion_tokens
            + self.price_request
        )


def _optional_float(value):
    return None if value is None else float(value)


class ModelRegistry:
    def __init__(self, specs):
        self._specs = {}
        for spec in specs:
            if spec.name in self._specs:
                raise ConfigError(f"duplicate model in registry: {spec.name}")
            self._specs[spec.name] = spec

    @classmethod
    def load(cls, path):
        path = Path(path)
        if not path.exists():
            raise ConfigError(f"model registry not found: {path}")
        with path.open(encoding="utf-8") as handle:
            data = yaml.safe_load(handle) or {}
        if not isinstance(data.get("models"), list):
            raise ConfigError(f"{path}: expected a top-level 'models' list")
        try:
            return cls(
                [ModelSpec.from_dict(entry) for entry in data["models"]]
            )
        except (KeyError, TypeError, ValueError) as error:
            raise ConfigError(
                f"{path}: invalid model entry ({error})"
            ) from error

    @property
    def names(self):
        return list(self._specs)

    def get(self, name):
        try:
            return self._specs[name]
        except KeyError:
            raise ConfigError(
                f"model {name!r} is not in the registry"
            ) from None

    def present(self, model_names):
        """Registry-ordered subset of ``model_names``."""
        wanted = set(model_names)
        return [name for name in self._specs if name in wanted]

    def speeds(self, models):
        """``{model: (prefill_tps, decode_tps)}``; fails if one is missing."""
        speeds = {}
        for model in models:
            spec = self.get(model)
            if spec.prefill_tps is None or spec.decode_tps is None:
                raise ConfigError(
                    f"model {model!r} has no speed in the registry"
                )
            speeds[model] = spec.speed
        return speeds
