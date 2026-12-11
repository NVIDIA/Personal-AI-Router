"""Parity with the original RouterBench ``MFRouter`` on the real MMLU data.

Requires ``data/smoke_mmlu_edge_0shot.pkl`` and the legacy embedding cache
``data/embedding_cache_all-MiniLM-L6-v2.pkl`` (both git-ignored); skipped
otherwise.  Run from the repository root.
"""

import tempfile
import unittest
from collections import Counter
from pathlib import Path

import numpy as np
import pandas as pd
import torch

from mf_router.api import QualityPredictor, load
from mf_router.core import scoring
from mf_router.core.model import MFConfig, MFModel
from mf_router.core.split import legacy_train_test
from mf_router.data import io
from mf_router.data.embed import CachedEmbedder
from mf_router.data.legacy import import_legacy_pickle, legacy_models
from mf_router.evaluate import pool_scores
from mf_router.registry import ModelRegistry
from mf_router.weights import save_weights

REPO = Path(__file__).resolve().parents[2]
DATA = REPO / "data" / "smoke_mmlu_edge_0shot.pkl"
CACHE = REPO / "data" / "embedding_cache_all-MiniLM-L6-v2.pkl"
REGISTRY = REPO / "mf_router" / "configs" / "models.yaml"
EMBEDDING_MODEL = "all-MiniLM-L6-v2"
HPARAMS = dict(rank=64, encoder="linear", lr=0.001, epochs=200, seed=1234)


def _legacy_modules():
    try:
        from embedding.cache import EmbeddingCache
        from routers.mf_router import MFRouter
        from utils import WILLINGNESS_TO_PAY, build_train_eval_dataset

        return (
            EmbeddingCache,
            MFRouter,
            WILLINGNESS_TO_PAY,
            build_train_eval_dataset,
        )
    except ImportError:
        return None


LEGACY = _legacy_modules()
READY = DATA.exists() and CACHE.exists() and REGISTRY.exists() and LEGACY


@unittest.skipUnless(READY, "needs the legacy MMLU pickle, cache and modules")
class TestLegacyParity(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        EmbeddingCache, MFRouter, cls.wtp_grid, build = LEGACY
        raw = pd.read_pickle(DATA)
        cls.models = legacy_models(raw)
        cls.legacy_train, cls.legacy_val = build(
            "mmlu", ["mmlu"], raw, fraction=0.7
        )
        cls.router = MFRouter(
            embedding_model=EMBEDDING_MODEL,
            cache=EmbeddingCache(None, local_mode=True),
            train_file=cls.legacy_train,
            models_to_route=cls.models,
            **HPARAMS,
        )
        cls.registry = ModelRegistry.load(REGISTRY)

        queries, executions = import_legacy_pickle(DATA, "mmlu")
        train_ids, val_ids = legacy_train_test(queries["sample_id"])
        cls.queries, cls.executions = queries, executions
        cls.train_ids, cls.val_ids = train_ids, val_ids
        cls.train_rows = io.select_rows(queries, train_ids)
        cls.val_rows = io.select_rows(queries, val_ids)
        cls.embedder = CachedEmbedder(name=EMBEDDING_MODEL, cache_path=None)
        cls.embedder.import_legacy(CACHE)
        cls.performance = io.performance_matrix(
            cls.train_rows, executions, cls.models
        )
        cls.model, _ = MFModel.fit(
            cls.embedder.embed(cls.train_rows["prompt"].tolist()),
            cls.performance,
            MFConfig(**HPARAMS),
        )
        cls.meta = {
            "name": "mmlu_parity",
            "models": cls.models,
            "embedding_model": EMBEDDING_MODEL,
            "rank": HPARAMS["rank"],
            "encoder": HPARAMS["encoder"],
            "avg_completion_tokens": io.average_completion_tokens(
                executions, cls.models, train_ids
            ),
        }
        cls.predictor = QualityPredictor(cls.model, cls.meta, cls.embedder)
        cls.pool = pool_scores(cls.predictor, cls.registry)
        cls.val_prompts = cls.val_rows["prompt"].tolist()
        cls.val_quality = cls.predictor.predict_quality(cls.val_prompts).matrix

    def test_split_tables_and_averages_match_legacy(self):
        self.assertEqual(set(self.train_ids), set(self.legacy_train.sample_id))
        self.assertEqual(set(self.val_ids), set(self.legacy_val.sample_id))
        self.assertEqual(len(self.train_ids), 2100)
        self.assertEqual(len(self.val_ids), 900)
        self.assertEqual(
            self.train_rows["prompt"].tolist(),
            self.legacy_train["prompt"].tolist(),
        )
        legacy_performance = self.legacy_train[self.models].to_numpy(
            dtype=np.float32
        )
        np.testing.assert_array_equal(
            np.isnan(self.performance), np.isnan(legacy_performance)
        )
        np.testing.assert_array_equal(
            np.nan_to_num(self.performance), np.nan_to_num(legacy_performance)
        )
        for model in self.models:
            self.assertAlmostEqual(
                self.meta["avg_completion_tokens"][model],
                float(self.router.average_response_length[model]),
                places=9,
            )
            self.assertAlmostEqual(
                self.pool.decision_cost[model],
                self.router.decision_cost_per_model()[model],
                places=15,
            )

    def test_parameters_are_bit_identical(self):
        legacy_embeddings = np.vstack(
            self.router.cache.batch_get_embedding(
                tuple(self.legacy_train.prompt.values.tolist()),
                EMBEDDING_MODEL,
            )
        )
        np.testing.assert_array_equal(
            self.embedder.embed(self.train_rows["prompt"].tolist()),
            legacy_embeddings.astype(np.float32),
        )
        for ours, theirs in (
            (
                self.model.prompt_encoder.weight,
                self.router.prompt_encoder.weight,
            ),
            (self.model.prompt_encoder.bias, self.router.prompt_encoder.bias),
            (self.model.model_factors, self.router.model_factors),
            (self.model.model_bias, self.router.model_bias),
        ):
            self.assertTrue(torch.equal(ours, theirs))

    def test_quality_matrix_matches_legacy(self):
        legacy = self.router.predict_performance(self.val_prompts).to_numpy()
        np.testing.assert_array_equal(self.val_quality, legacy)

    def test_decisions_match_legacy_for_every_wtp(self):
        for wtp in self.wtp_grid:
            expected = self.router.batch_route_prompts(
                self.val_prompts, willingness_to_pay=wtp
            ).tolist()
            actual = scoring.route(
                scoring.WTP,
                self.val_quality,
                self.models,
                self.pool,
                willingness_to_pay=wtp,
            )
            self.assertEqual(actual, expected, f"wtp={wtp}")
            self.assertEqual(len(actual), 900)

    def test_multi_objective_matches_legacy_and_report(self):
        legacy = self.router.latency_scores_from_speeds(
            self.registry.speeds(self.models)
        )
        expected = self.router.batch_route_prompts_multi_objective(
            self.val_prompts, legacy, 0.6, 0.2, 0.2
        ).tolist()
        ours = scoring.route(
            scoring.MULTI_OBJECTIVE,
            self.val_quality,
            self.models,
            self.pool,
            w_quality=0.6,
            w_latency=0.2,
            w_cost=0.2,
        )
        self.assertEqual(ours, expected)
        mix = Counter(ours)
        self.assertEqual(mix["qwen3.8-27b"], 758)
        self.assertEqual(mix["gpt-3.5-turbo-1106"], 134)
        self.assertEqual(mix["mistralai/mixtral-8x7b-chat"], 8)
        self.assertEqual(sum(mix.values()), 900)

    def test_saved_weights_decide_without_datasets(self):
        with tempfile.TemporaryDirectory() as tmp:
            save_weights(tmp, self.model, self.meta)
            embedder = CachedEmbedder(name=EMBEDDING_MODEL, cache_path=None)
            embedder.import_legacy(CACHE)
            reloaded = load(tmp, embedder=embedder)
            self.assertEqual(reloaded.models, self.models)
            np.testing.assert_array_equal(
                reloaded.predict_quality(self.val_prompts).matrix,
                self.val_quality,
            )
            with self.assertRaises(Exception) as caught:
                reloaded.predict_quality(
                    self.val_prompts[:1], candidates=["x"]
                )
            self.assertEqual(
                type(caught.exception).__name__, "UnknownModelError"
            )


if __name__ == "__main__":
    unittest.main()
