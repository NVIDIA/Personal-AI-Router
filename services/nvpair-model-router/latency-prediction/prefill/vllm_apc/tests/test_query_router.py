# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

import json
import unittest
from pathlib import Path

from vllm_apc import CacheDirectory, Deployment, QueryRouter, TokenizerAdapter


class QueryRouterTests(unittest.TestCase):
    def test_query_alone_selects_a_different_model_and_device(self):
        first = Deployment("local", "model-a", "local-a")
        second = Deployment("edge", "model-b", "edge-b")
        first_cache = CacheDirectory(first.model_id, 2)
        second_cache = CacheDirectory(second.model_id, 2)
        router = QueryRouter([
            (TokenizerAdapter(first, lambda _: [1, 2, 3]), first_cache),
            (TokenizerAdapter(second, lambda _: [4, 5, 6, 7, 8]), second_cache),
        ])
        self.assertEqual(router.route("same query"), first)
        second_cache.record_completed(second.instance_id, [4, 5, 6, 7, 8])
        self.assertEqual(router.route("same query"), second)

    def test_query_to_deployment(self):
        sample = Path(__file__).resolve().parents[1] / "data" / "routing_example.json"
        data = json.loads(sample.read_text(encoding="utf-8"))
        tokens = tuple(range(len(data["query"].split())))
        directory = CacheDirectory(data["model_id"], 2)
        cold = Deployment(**data["cold"])
        warm = Deployment(**data["warm"])
        other = Deployment("edge", "another-model", "edge-other")
        router = QueryRouter(
            (TokenizerAdapter(instance, lambda query: tokens), reader)
            for instance, reader in [
                (cold, directory),
                (warm, directory),
                (other, CacheDirectory(other.model_id, 4)),
            ]
        )
        self.assertEqual(router.route(data["query"]), cold)
        directory.record_completed(warm.instance_id, tokens)
        self.assertEqual(router.route(data["query"]), warm)
        self.assertEqual(router.route(data["query"], model_id=other.model_id), other)
        directory.reset(warm.instance_id)
        self.assertEqual(router.route(data["query"]), cold)
        with self.assertRaises(ValueError):
            router.route(data["query"], model_id="missing")
