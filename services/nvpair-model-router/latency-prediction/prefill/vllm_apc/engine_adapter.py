# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Southbound contract for a deployed model instance."""

from dataclasses import dataclass
from typing import Callable, Protocol, Sequence


@dataclass(frozen=True)
class Deployment:
    device_id: str
    model_id: str
    instance_id: str


class EngineAdapter(Protocol):
    deployment: Deployment

    def prompt_tokens(self, query: str) -> Sequence[int]:
        """Render and tokenize the query exactly as this instance serves it."""
        ...


@dataclass(frozen=True)
class TokenizerAdapter:
    """Bind an existing engine client or local tokenizer to the routing API."""

    deployment: Deployment
    encode: Callable[[str], Sequence[int]]

    def prompt_tokens(self, query: str) -> Sequence[int]:
        return self.encode(query)
