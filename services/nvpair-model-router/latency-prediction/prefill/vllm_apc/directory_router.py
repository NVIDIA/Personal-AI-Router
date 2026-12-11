# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Read-only selection among eligible replicas of the requested model."""

from typing import Iterable, Sequence

from .engine_adapter import Deployment, EngineAdapter
from .prefix_reader import PrefixHit, PrefixReader


def _rank(tokens: Sequence[int], hit: PrefixHit) -> tuple[int, int]:
    return len(tokens) - hit.estimated_tokens, -hit.confirmed_tokens


class QueryRouter:
    """Northbound selection among configured, eligible model instances.

    Each reader is scoped to the adapter's cache namespace. Deployment order
    breaks ties. An omitted model ID makes every configured model eligible.
    """

    def __init__(self, instances: Iterable[tuple[EngineAdapter, PrefixReader]]):
        self._instances = tuple(instances)
        ids = [adapter.deployment.instance_id for adapter, _ in self._instances]
        if len(set(ids)) != len(ids):
            raise ValueError("instance IDs must be unique")

    def route(
        self, query: str, *, model_id: str | None = None, salt: str | None = None
    ) -> Deployment:
        ranked = []
        for adapter, reader in self._instances:
            deployment = adapter.deployment
            if model_id is not None and deployment.model_id != model_id:
                continue
            tokens = adapter.prompt_tokens(query)
            key = deployment.instance_id
            hit = reader.lookup([key], tokens, salt)[key]
            ranked.append((_rank(tokens, hit), deployment, hit))
        if not ranked:
            raise ValueError("no eligible model instances")
        best_rank, best, _ = min(ranked, key=lambda item: item[0])
        peers = [item for item in ranked if item[1].model_id == best.model_id]
        if any(hit.confirmed_tokens for _, _, hit in peers):
            return best
        repeats = [
            (hit.exact_repeat_at, deployment)
            for rank, deployment, hit in peers
            if rank == best_rank and hit.exact_repeat_at is not None
        ]
        return max(repeats, key=lambda item: item[0])[1] if repeats else best
