# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Instance-scoped prefix estimates for Prefill latency prediction."""

from typing import Mapping, Sequence

from .prefix_reader import PrefixHit, PrefixReader


class PrefixLookup:
    def __init__(self, readers: Mapping[str, PrefixReader]):
        self._readers = dict(readers)

    def lookup_prefix(self, instance_id: str, token_ids: Sequence[int]) -> PrefixHit:
        """Return the directory observation; an unregistered instance raises KeyError."""
        reader = self._readers[instance_id]
        return reader.lookup([instance_id], token_ids, None)[instance_id]
