import unittest

import numpy as np
import torch

from mf_router.core.model import MLP, MFConfig, MFModel
from mf_router.core.scoring import (
    MULTI_OBJECTIVE,
    WTP,
    PoolScores,
    cost_scores,
    feasible_models,
    latency_scores,
    route,
)
from mf_router.core.split import legacy_train_test, split_ids


def synthetic(n=40, m=3, d=8, seed=0):
    rng = np.random.default_rng(seed)
    embeddings = rng.normal(size=(n, d)).astype(np.float64)
    latent = rng.normal(size=(d, m))
    performance = (0.5 + 0.4 * np.tanh(embeddings @ latent)).astype(np.float32)
    performance[rng.random((n, m)) < 0.2] = np.nan
    return embeddings, performance


class TestModel(unittest.TestCase):
    def test_fit_reduces_loss_and_is_deterministic(self):
        embeddings, performance = synthetic()
        config = MFConfig(rank=4, epochs=50)
        first, loss_first = MFModel.fit(embeddings, performance, config)
        second, _ = MFModel.fit(embeddings, performance, config)
        self.assertTrue(torch.equal(first.model_factors, second.model_factors))
        self.assertTrue(
            torch.equal(
                first.prompt_encoder.weight, second.prompt_encoder.weight
            )
        )
        one_epoch, loss_one = MFModel.fit(
            embeddings, performance, MFConfig(rank=4, epochs=1)
        )
        self.assertLess(loss_first, loss_one)

    def test_predict_shape_and_mask(self):
        embeddings, performance = synthetic()
        model, _ = MFModel.fit(
            embeddings, performance, MFConfig(rank=4, epochs=5)
        )
        predicted = model.predict(embeddings)
        self.assertEqual(predicted.shape, performance.shape)
        self.assertEqual(predicted.dtype, np.float32)
        self.assertEqual(model.embedding_dim, embeddings.shape[1])
        self.assertEqual(model.rank, 4)

    def test_mlp_encoder(self):
        embeddings, performance = synthetic()
        model, _ = MFModel.fit(
            embeddings, performance, MFConfig(rank=4, encoder=MLP, epochs=5)
        )
        state = model.state_dict()
        self.assertIn("0.weight", state["prompt_encoder"])
        rebuilt = MFModel.from_state_dict(state, MFConfig(rank=4, encoder=MLP))
        np.testing.assert_array_equal(
            model.predict(embeddings), rebuilt.predict(embeddings)
        )

    def test_state_dict_roundtrip_is_exact(self):
        embeddings, performance = synthetic()
        model, _ = MFModel.fit(
            embeddings, performance, MFConfig(rank=4, epochs=5)
        )
        rebuilt = MFModel.from_state_dict(model.state_dict(), MFConfig(rank=4))
        np.testing.assert_array_equal(
            model.predict(embeddings), rebuilt.predict(embeddings)
        )

    def test_invalid_config(self):
        with self.assertRaises(ValueError):
            MFConfig(encoder="cnn").validate()
        with self.assertRaises(ValueError):
            MFConfig(rank=0).validate()


class TestSplit(unittest.TestCase):
    def test_parts_are_disjoint_and_complete(self):
        ids = [f"q{i}" for i in range(100)]
        parts = split_ids(ids)
        self.assertEqual(set(parts), {"train", "val", "test"})
        self.assertEqual(len(parts["train"]), 70)
        self.assertEqual(len(parts["val"]), 15)
        self.assertEqual(len(set(sum(parts.values(), []))), 100)
        self.assertEqual(parts, split_ids(ids))

    def test_legacy_split_is_70_30_seeded(self):
        ids = [f"q{i}" for i in range(10)]
        train, val = legacy_train_test(ids)
        self.assertEqual(len(train), 7)
        self.assertEqual(set(train) | set(val), set(ids))
        self.assertEqual((train, val), legacy_train_test(ids))


class TestScoring(unittest.TestCase):
    def setUp(self):
        self.models = ["a", "b", "c"]
        self.quality = np.array(
            [[0.9, 0.5, 0.5], [0.1, 0.8, 0.7], [0.2, 0.3, 0.9]],
            dtype=np.float32,
        )

    def test_quality_policy(self):
        self.assertEqual(
            route("quality", self.quality, self.models), ["a", "b", "c"]
        )

    def test_latency_scores_use_competitive_ranks(self):
        scores = latency_scores(
            {"a": (100, 100), "b": (100, 50), "c": (50, 100)}
        )
        self.assertEqual(scores["a"], 1.0 - 0 / 6)
        self.assertEqual(scores["b"], 1.0 - (0 + 2) / 6)
        self.assertEqual(scores["c"], 1.0 - (2 + 0) / 6)
        tied = latency_scores({"a": (1, 1), "b": (1, 1)})
        self.assertEqual(tied, {"a": 1.0, "b": 1.0})

    def test_cost_scores(self):
        self.assertEqual(
            cost_scores({"a": 0.0, "b": 0.0}), {"a": 1.0, "b": 1.0}
        )
        self.assertEqual(
            cost_scores({"a": 1.0, "b": 3.0}),
            {"a": 1.0 - 1.0 / 3.0, "b": 0.0},
        )

    def test_wtp_moves_to_cheap_model(self):
        pool = PoolScores(
            {"a": 3.0, "b": 1.0, "c": 1.0}, {"a": 0, "b": 0, "c": 0}
        )
        expensive = route(
            WTP, self.quality, self.models, pool, willingness_to_pay=10.0
        )
        cheap = route(
            WTP, self.quality, self.models, pool, willingness_to_pay=0.5
        )
        self.assertEqual(expensive, ["a", "b", "c"])
        self.assertEqual(cheap, ["b", "b", "c"])

    def test_multi_objective_and_min_quality(self):
        pool = PoolScores(
            {"a": 0.0, "b": 0.0, "c": 0.0},
            {"a": 1.0, "b": 0.5, "c": 0.0},
        )
        self.assertEqual(
            route(
                MULTI_OBJECTIVE,
                self.quality,
                self.models,
                pool,
                w_quality=0.0,
                w_latency=1.0,
                w_cost=0.0,
            ),
            ["a", "a", "a"],
        )
        with_min = route(
            MULTI_OBJECTIVE,
            self.quality,
            self.models,
            pool,
            w_quality=0.0,
            w_latency=1.0,
            w_cost=0.0,
            min_quality=0.8,
        )
        self.assertEqual(with_min, ["a", "b", "c"])

    def test_feasible_models(self):
        self.assertEqual(
            feasible_models(self.quality, self.models, 0.6),
            [["a"], ["b", "c"], ["c"]],
        )

    def test_bad_inputs(self):
        with self.assertRaises(ValueError):
            route("quality", self.quality[:, :2], self.models)
        with self.assertRaises(ValueError):
            route(
                "wtp", self.quality, self.models, None, willingness_to_pay=1.0
            )
        with self.assertRaises(ValueError):
            route("nope", self.quality, self.models)


if __name__ == "__main__":
    unittest.main()
