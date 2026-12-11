# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Read engine-reported prefix metadata for hybrid and recurrent models."""

from collections import OrderedDict
from math import gcd, lcm
from threading import RLock
from time import monotonic
from typing import Callable, Iterable, Literal, Sequence

from .hashing import BlockHash, hash_block_chain, make_extra_keys, sha256
from .prefix_reader import PrefixHit


class StateCacheDirectory:
    def __init__(
        self,
        model_id: str,
        block_size: int,
        *,
        kind: Literal["hybrid", "recurrent"] = "hybrid",
        state_block_size: int | None = None,
        match_unit: int | None = None,
        history_limit: int = 4096,
        history_ttl: float = 300,
        clock: Callable[[], float] = monotonic,
    ):
        state_size = block_size if state_block_size is None else state_block_size
        unit = gcd(block_size, state_size) if match_unit is None else match_unit
        if min(block_size, state_size, unit) <= 0:
            raise ValueError("block sizes and match unit must be positive")
        if block_size % unit or state_size % unit:
            raise ValueError("match unit must divide both block sizes")
        if kind not in ("hybrid", "recurrent"):
            raise ValueError("expected hybrid or recurrent")
        self.kind = kind
        self.match_unit = unit
        self._kv_stride = block_size // unit
        self._fine = state_size > unit
        alignment = state_size if kind == "recurrent" else lcm(block_size, state_size)
        self._state_stride = 1 if self._fine else alignment // unit
        self._keys = make_extra_keys(model_id=model_id) or ()
        self._snapshots: dict[str, frozenset[BlockHash]] = {}
        if history_limit < 1 or history_ttl <= 0:
            raise ValueError("history limit and TTL must be positive")
        self._history: dict[str, OrderedDict[bytes, float]] = {}
        self._history_limit = history_limit
        self._history_ttl = history_ttl
        self._clock = clock
        self._lock = RLock()

    def _prompt_key(self, tokens, salt):
        return sha256((self._keys, salt or None, tuple(tokens)))

    def record_completed(self, instance: str, tokens: Sequence[int], salt=None):
        """Record successful execution, including the partial block and last token."""
        key = self._prompt_key(tokens, salt)
        with self._lock:
            history = self._history.setdefault(instance, OrderedDict())
            history[key] = self._clock()
            history.move_to_end(key)
            if len(history) > self._history_limit:
                history.popitem(last=False)

    def kv_hashes(self, tokens: Sequence[int], salt: str | None = None):
        """One prefix hash per full match unit, including partial-block boundaries."""
        return hash_block_chain(tokens, self.match_unit, self._keys, salt)

    def state_hashes(self, tokens: Sequence[int], salt: str | None = None):
        """State keys in the reference engine's separate recurrent namespace."""
        return hash_block_chain(
            tokens, self.match_unit, (*self._keys, "recurrent-state"), salt
        )

    def replace_snapshot(self, instance: str, stored_hashes: Iterable[BlockHash]):
        """Publish all resident KV and state keys together in source order."""
        snapshot = frozenset(stored_hashes)
        with self._lock:
            self._snapshots[instance] = snapshot
            self._history.pop(instance, None)

    def reset(self, instance: str):
        with self._lock:
            self._snapshots.pop(instance, None)
            self._history.pop(instance, None)

    def _kv_limit(self, hashes, known):
        """Count consecutive full blocks, then inspect the next block's tail."""
        stride = self._kv_stride
        limit = 0
        for end in range(stride, len(hashes) + 1, stride):
            if hashes[end - 1] not in known:
                break
            limit = end
        if self._fine:
            for end in range(min(len(hashes), limit + stride - 1), limit, -1):
                if hashes[end - 1] in known:
                    return end
        return limit

    def lookup(self, instances: Iterable[str], tokens: Sequence[int], salt=None):
        prefix = tokens[:-1]
        states = self.state_hashes(prefix, salt)
        kv = self.kv_hashes(prefix, salt) if self.kind == "hybrid" else None
        stride = self._state_stride
        hits = {}
        prompt_key = self._prompt_key(tokens, salt)
        with self._lock:
            cutoff = self._clock() - self._history_ttl
            for instance in instances:
                known = self._snapshots.get(instance, frozenset())
                limit = len(states) if kv is None else self._kv_limit(kv, known)
                # A later state cannot substitute for a missing state at limit.
                units = next(
                    (end for end in range(limit - limit % stride, 0, -stride)
                     if states[end - 1] in known),
                    0,
                )
                hit = units * self.match_unit
                observed = self._history.get(instance, {}).get(prompt_key)
                if observed is not None and observed <= cutoff:
                    observed = None
                hits[instance] = PrefixHit(hit, hit, observed)
        return hits
