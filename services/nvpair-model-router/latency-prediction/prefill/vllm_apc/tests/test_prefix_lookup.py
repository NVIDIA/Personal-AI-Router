# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

from unittest import TestCase

from vllm_apc import CacheDirectory, PrefixLookup
from vllm_apc.prefix_reader import PrefixHit


class PrefillLookupTests(TestCase):
    def test_instance_scope_and_live_updates(self):
        directory = CacheDirectory("model", 64)
        lookup = PrefixLookup({"a": directory, "b": directory})
        tokens = list(range(205))
        directory.record_completed("a", tokens)
        self.assertEqual(lookup.lookup_prefix("a", tokens), PrefixHit(192, 0))
        self.assertEqual(lookup.lookup_prefix("b", tokens), PrefixHit(0, 0))
        directory.replace_snapshot("a", directory.hashes(tokens)[:1])
        self.assertEqual(lookup.lookup_prefix("a", tokens), PrefixHit(64, 64))
        directory.reset("a")
        self.assertEqual(lookup.lookup_prefix("a", tokens), PrefixHit(0, 0))
        with self.assertRaises(KeyError):
            lookup.lookup_prefix("missing", tokens)
