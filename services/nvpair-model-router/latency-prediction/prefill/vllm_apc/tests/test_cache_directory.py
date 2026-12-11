# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

from unittest import TestCase

from vllm_apc.cache_directory import CacheDirectory, PrefixHit


class DirectoryTests(TestCase):
    def test_history_selection_and_expiry(self):
        now = [1]
        directory = CacheDirectory("m", 2, history_ttl=2, clock=lambda: now[0])
        directory.record_completed("replica", [1, 2, 3, 4], "tenant")
        candidates = ["local", "replica"]
        prompt = [1, 2, 3, 4]
        self.assertEqual(directory.lookup(candidates, prompt, "tenant")["replica"],
                         PrefixHit(2, 0))
        self.assertEqual(directory.lookup(candidates, prompt)["replica"], PrefixHit(0, 0))
        now[0] += 2
        self.assertEqual(directory.lookup(candidates, prompt, "tenant")["replica"], PrefixHit(0, 0))

    def test_snapshot_replaces_estimates_and_requires_contiguous_prefix(self):
        directory = CacheDirectory("m", 2)
        prompt = [1, 2, 3, 4, 5]
        directory.record_completed("a", prompt)
        first, second = directory.hashes(prompt)
        directory.replace_snapshot("a", [second])
        self.assertEqual(directory.lookup(["a"], prompt)["a"], PrefixHit(0, 0))
        directory.replace_snapshot("a", [first, second])
        self.assertEqual(directory.lookup(["a"], prompt)["a"], PrefixHit(4, 4))
        directory.reset("a")
        self.assertEqual(directory.lookup(["a"], prompt)["a"], PrefixHit(0, 0))
