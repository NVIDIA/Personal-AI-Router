# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

import unittest

from prefill_estimator import (
    PredictionMissing, PrefillEstimator, RateSample, RateTable, TaskKey,
)
from vllm_apc import CacheDirectory, PrefixLookup


class PrefillTests(unittest.TestCase):
    def test_instance_specific_predictions(self):
        directory = CacheDirectory("model", 64)
        tokens = list(range(205))
        directory.record_completed("a", tokens)
        directory.replace_snapshot("b", directory.hashes(tokens)[:1])
        table = RateTable([RateSample("a", 0, 0, 180, 90),
                           RateSample("a", 9, 9, 240, 110),
                           RateSample("b", 100, 100, 240, 300)])
        estimator = PrefillEstimator(PrefixLookup(dict.fromkeys("ab", directory)), table)
        key = TaskKey("origin", "engine", "run", "1")
        for host, load, expected in [("a", 0, .13), ("b", 99, .47)]:
            estimator.estimate_and_store_prefill(key, host, host, host, tokens, load, load)
            self.assertEqual(estimator.lookup_prefill(key, host), expected)
        estimator.discard(key, "a")
        with self.assertRaises(PredictionMissing):
            estimator.lookup_prefill(key, "a")
