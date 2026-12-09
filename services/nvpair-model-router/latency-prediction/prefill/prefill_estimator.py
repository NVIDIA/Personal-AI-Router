"""Instance-specific full prefill predictions. Durations use seconds."""

from collections import defaultdict
from dataclasses import dataclass
from math import isfinite
from statistics import fmean
from threading import RLock
from typing import Iterable, Sequence

from vllm_apc import PrefixLookup


@dataclass(frozen=True)
class TaskKey:
    originated_from: str
    engine: str
    run_id: str
    id: str


@dataclass(frozen=True)
class RateSample:
    profile_id: str
    gpu_percent: int
    cpu_percent: int
    bandwidth_gbps: float
    prefill_tps: float


class RateUnavailable(LookupError):
    pass


class PredictionMissing(LookupError):
    pass


def _bucket(percent: int | None, width: int) -> int:
    if type(percent) is not int or not 0 <= percent <= 100:
        raise ValueError("load must be an integer percentage in [0, 100]")
    return min(percent, 99) // width


class RateTable:
    def __init__(self, samples: Iterable[RateSample], bin_width: int = 10):
        if type(bin_width) is not int or not 1 <= bin_width <= 100:
            raise ValueError("bin_width must be an integer in [1, 100]")
        self._width = bin_width
        self.samples = tuple(samples)
        groups = defaultdict(list)
        for sample in self.samples:
            if not isfinite(sample.prefill_tps) or sample.prefill_tps <= 0:
                continue
            try:
                gpu = _bucket(sample.gpu_percent, bin_width)
                cpu = _bucket(sample.cpu_percent, bin_width)
            except ValueError:
                continue
            groups[sample.profile_id, gpu, cpu].append(sample.prefill_tps)
        self._rates = {key: fmean(values) for key, values in groups.items()}

    def lookup_prefill_rate(self, profile_id, gpu_percent, cpu_percent):
        gpu = _bucket(gpu_percent, self._width)
        cpu = _bucket(cpu_percent, self._width)
        try:
            return self._rates[profile_id, gpu, cpu]
        except KeyError as exc:
            raise RateUnavailable(profile_id, gpu, cpu) from exc


class PrefillEstimator:
    def __init__(self, prefixes: PrefixLookup, rates: RateTable, *, disabled=(),
                 unsupported=()):
        self._prefixes = prefixes
        self._rates = rates
        self._disabled = frozenset(disabled)
        self._unsupported = frozenset(unsupported)
        self._records = {}
        self._lock = RLock()

    def estimate_and_store_prefill(self, key: TaskKey, host_uuid: str,
                                   instance_id: str, profile_id: str,
                                   token_ids: Sequence[int], gpu_percent: int | None,
                                   cpu_percent: int | None) -> float:
        if not all((host_uuid, instance_id, profile_id)) or not token_ids:
            raise ValueError("instance, host, profile and final tokens are required")
        if instance_id in self._unsupported:
            raise NotImplementedError("instance does not support suffix-only costing")
        with self._lock:
            estimated = 0
            if instance_id not in self._disabled:
                hit = self._prefixes.lookup_prefix(instance_id, token_ids)
                estimated = hit.estimated_tokens
                if not 0 <= hit.confirmed_tokens <= estimated <= len(token_ids):
                    raise ValueError("invalid prefix observation")
            rate = self._rates.lookup_prefill_rate(profile_id, gpu_percent, cpu_percent)
            seconds = (len(token_ids) - estimated) / rate
            self._records[key, host_uuid] = seconds
            return seconds

    def lookup_prefill(self, key: TaskKey, host_uuid: str) -> float:
        with self._lock:
            try:
                return self._records[key, host_uuid]
            except KeyError as exc:
                raise PredictionMissing(key, host_uuid) from exc

    def discard(self, key: TaskKey, host_uuid: str):
        with self._lock:
            self._records.pop((key, host_uuid), None)
