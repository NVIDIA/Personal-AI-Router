# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

from unittest import TestCase

from vllm_apc import Deployment, QueryRouter, StateCacheDirectory, TokenizerAdapter
from vllm_apc.prefix_reader import PrefixHit


class StateDirectoryTests(TestCase):
    def test_exact_repeat_is_only_a_tiebreaker(self):
        for kind in ("hybrid", "recurrent"):
            with self.subTest(kind=kind):
                now = [0]
                directory = StateCacheDirectory(
                    "m", 2, kind=kind, history_ttl=3, clock=lambda: now[0]
                )
                tokens = [1, 2, 3]
                router = QueryRouter(
                    (TokenizerAdapter(Deployment(i, "m", i), lambda _: tokens), directory)
                    for i in ("a", "b")
                )
                directory.record_completed("b", tokens, "tenant")
                hit = directory.lookup(["b"], tokens, "tenant")["b"]
                self.assertEqual((hit.confirmed_tokens, hit.estimated_tokens), (0, 0))
                self.assertEqual(router.route("q", salt="tenant").device_id, "b")
                self.assertEqual(router.route("q").device_id, "a")
                tokens[-1] = 4
                self.assertEqual(router.route("q", salt="tenant").device_id, "a")
                tokens[-1] = 3
                now[0] = 3
                self.assertEqual(router.route("q", salt="tenant").device_id, "a")
                directory.record_completed("b", tokens, "tenant")
                directory.reset("b")
                self.assertEqual(router.route("q", salt="tenant").device_id, "a")
                directory.record_completed("b", tokens)
                directory.replace_snapshot("a", directory.kv_hashes(tokens)
                                           + directory.state_hashes(tokens))
                self.assertEqual(router.route("q").device_id, "a")

    def test_missing_state_changes_route(self):
        directory = StateCacheDirectory("m", 64)
        tokens = list(range(193))
        kv = directory.kv_hashes(tokens)
        states = directory.state_hashes(tokens)
        directory.replace_snapshot("a", kv)
        directory.replace_snapshot("b", [*kv[:2], states[1]])
        router = QueryRouter(
            (TokenizerAdapter(Deployment(i, "m", i), lambda _: tokens), directory)
            for i in ("a", "b")
        )
        self.assertEqual(router.route("query").device_id, "b")
        self.assertEqual(directory.lookup(["b"], tokens)["b"], PrefixHit(128, 128))
        directory.reset("b")
        self.assertEqual(directory.lookup(["b"], tokens)["b"], PrefixHit(0, 0))

    def test_fine_tail_requires_matching_state_not_a_later_one(self):
        directory = StateCacheDirectory("m", 8, match_unit=2)
        tokens = list(range(11))
        kv = directory.kv_hashes(tokens, "s")
        states = directory.state_hashes(tokens, "s")
        directory.replace_snapshot("a", [kv[2], states[1], states[4]])
        self.assertEqual(directory.lookup(["a"], tokens, "s")["a"], PrefixHit(4, 4))
        self.assertEqual(directory.lookup(["a"], tokens)["a"], PrefixHit(0, 0))

    def test_sparse_recurrent_checkpoint_and_last_token(self):
        directory = StateCacheDirectory("m", 4, kind="recurrent")
        tokens = list(range(9))
        directory.replace_snapshot("a", [directory.state_hashes(tokens)[1]])
        self.assertEqual(directory.lookup(["a"], tokens)["a"], PrefixHit(8, 8))
        self.assertEqual(directory.lookup(["a"], tokens[:-1])["a"], PrefixHit(0, 0))

    def test_recurrent_routing_after_checkpoint_eviction_and_prefix_fork(self):
        directory = StateCacheDirectory("m", 64, kind="recurrent")
        original = list(range(129))
        fork = original.copy()
        fork[64] = 999
        prompts = {"original": original, "fork": fork}
        at_64, at_128 = directory.state_hashes(original)
        directory.replace_snapshot("a", [at_64])
        directory.replace_snapshot("b", [at_64, at_128])
        directory.replace_snapshot("b", [at_128])
        router = QueryRouter(
            (TokenizerAdapter(Deployment(i, "m", i), prompts.__getitem__), directory)
            for i in ("a", "b")
        )
        self.assertEqual(directory.lookup(["a", "b"], original), {
            "a": PrefixHit(64, 64), "b": PrefixHit(128, 128),
        })
        self.assertEqual(router.route("original").device_id, "b")
        self.assertEqual(directory.lookup(["a", "b"], fork), {
            "a": PrefixHit(64, 64), "b": PrefixHit(0, 0),
        })
        self.assertEqual(router.route("fork").device_id, "a")
