# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Process-local metadata for one compatible model/tokenizer/block namespace."""

from collections import OrderedDict
from threading import RLock
from time import monotonic
from typing import Callable, Iterable, Sequence

from .hashing import BlockHash, hash_block_chain, make_extra_keys
from .prefix_reader import PrefixHit


class CacheDirectory:
    """Key devices by model-instance ID when a device hosts several replicas.

    The caller supplies the same rendered token IDs and salt as inference.
    Use a separate directory per incompatible tokenization or block format.
    """

    def __init__(
        self,
        model_id: str,
        block_size: int,
        *,
        history_limit: int = 4096,
        history_ttl: float = 300,
        clock: Callable[[], float] = monotonic,
    ):
        if block_size < 1 or history_limit < 1 or history_ttl <= 0:
            raise ValueError("block size, history limit and TTL must be positive")
        self.block_size = block_size
        self._keys = make_extra_keys(model_id=model_id)
        self._limit = history_limit
        self._ttl = history_ttl
        self._clock = clock
        self._lock = RLock()
        self._history: dict[str, OrderedDict[BlockHash, float]] = {}
        self._confirmed: dict[str, set[BlockHash]] = {}

    def hashes(self, tokens: Sequence[int], salt: str | None = None):
        return hash_block_chain(tokens, self.block_size, self._keys, salt)

    def record_completed(self, instance: str, tokens: Sequence[int], salt=None):
        """Observe a successful prefill. Its full blocks are estimates only."""
        hashes = self.hashes(tokens, salt)
        with self._lock:
            history = self._history.setdefault(instance, OrderedDict())
            now = self._clock()
            for key in hashes:
                history[key] = now
                history.move_to_end(key)
                if len(history) > self._limit:
                    history.popitem(last=False)

    def replace_snapshot(self, instance: str, reusable_hashes: Iterable[BlockHash]):
        """Install a complete snapshot of reusable prefixes in directory hash format.

        confirmed_tokens refers to this observation, not a reservation.
        Apply observations in source order and reset on instance restart.
        """
        snapshot = set(reusable_hashes)
        with self._lock:
            self._confirmed[instance] = snapshot
            self._history.pop(instance, None)

    def reset(self, instance: str):
        with self._lock:
            self._confirmed.pop(instance, None)
            self._history.pop(instance, None)

    def lookup(self, instances: Iterable[str], tokens: Sequence[int], salt=None):
        """Read every candidate at one instant, leaving the last token for logits."""
        hashes = self.hashes(tokens[:-1], salt)
        with self._lock:
            cutoff = self._clock() - self._ttl
            hits = {}
            for instance in instances:
                known = self._confirmed.get(instance, set())
                history = self._history.get(instance, {})
                estimated = confirmed = 0
                for key in hashes:
                    if key in known:
                        if confirmed == estimated:
                            confirmed += self.block_size
                    elif history.get(key, float("-inf")) <= cutoff:
                        break
                    estimated += self.block_size
                hits[instance] = PrefixHit(estimated, confirmed)
            return hits
