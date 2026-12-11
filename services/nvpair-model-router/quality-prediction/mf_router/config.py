"""Training and scoring configuration (YAML)."""

from dataclasses import dataclass, field
from pathlib import Path

import yaml

from .core.scoring import POLICIES
from .errors import ConfigError

PACKAGE_ROOT = Path(__file__).resolve().parent


def resolve_path(value):
    path = Path(value)
    return path if path.is_absolute() else PACKAGE_ROOT / path


@dataclass(frozen=True)
class ScoreConfig:
    policy: str = "multi_objective"
    willingness_to_pay: float = 0.0
    w_quality: float = 0.6
    w_latency: float = 0.2
    w_cost: float = 0.2
    min_quality: float | None = None

    def __post_init__(self):
        if self.policy not in POLICIES:
            raise ConfigError(f"policy must be one of {POLICIES}")

    @property
    def params(self):
        return {
            "willingness_to_pay": self.willingness_to_pay,
            "w_quality": self.w_quality,
            "w_latency": self.w_latency,
            "w_cost": self.w_cost,
            "min_quality": self.min_quality,
        }

    @classmethod
    def from_dict(cls, data):
        return cls(**(data or {}))


@dataclass(frozen=True)
class TrainConfig:
    name: str
    dataset: str
    split: str = "default"
    fractions: dict = field(
        default_factory=lambda: {"train": 0.7, "val": 0.15, "test": 0.15}
    )
    embedding_model: str = "all-MiniLM-L6-v2"
    embedding_path: str | None = None
    cache_path: str = "datasets/cache/embeddings.pkl"
    rank: int = 64
    encoder: str = "linear"
    lr: float = 0.001
    epochs: int = 200
    seed: int = 1234
    registry: str = "configs/models.yaml"
    datasets_dir: str = "datasets"
    weights_dir: str = "weights"
    score: ScoreConfig = field(default_factory=ScoreConfig)

    @classmethod
    def from_dict(cls, data):
        data = dict(data)
        data["score"] = ScoreConfig.from_dict(data.pop("score", None))
        known = {f for f in cls.__dataclass_fields__}
        unknown = set(data) - known
        if unknown:
            raise ConfigError(f"unknown config keys: {sorted(unknown)}")
        return cls(**data)

    @classmethod
    def load(cls, path):
        path = Path(path)
        with path.open(encoding="utf-8") as handle:
            data = yaml.safe_load(handle) or {}
        return cls.from_dict(data)

    def resolved(self):
        return (
            resolve_path(self.registry),
            resolve_path(self.datasets_dir),
            resolve_path(self.weights_dir),
            resolve_path(self.cache_path) if self.cache_path else None,
        )
