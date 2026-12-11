import json
import unittest
from pathlib import Path

import numpy as np

from mf_router import (
    QualityPredictor,
    QualityScores,
    UnknownModelError,
    WeightsMismatchError,
    load,
)
from mf_router.core.model import MFConfig, MFModel


class HashEmbedder:
    """Deterministic fake embedder for tests."""

    name = "test-emb"

    def __init__(self, dim=16):
        self.dim = dim

    def embed(self, prompts):
        rows = []
        for prompt in prompts:
            seed = int(
                np.random.default_rng(abs(hash(prompt)) % (2**32)).integers(
                    0, 2**32
                )
            )
            rows.append(np.random.default_rng(seed).normal(size=self.dim))
        if not rows:
            return np.zeros((0, self.dim), dtype=np.float32)
        return np.asarray(rows, dtype=np.float32)


def make_predictor(models=("a", "b"), dim=16):
    rng = np.random.default_rng(1)
    embeddings = rng.normal(size=(50, dim))
    performance = rng.random((50, len(models))).astype(np.float32)
    model, _ = MFModel.fit(embeddings, performance, MFConfig(rank=4, epochs=5))
    meta = {
        "models": list(models),
        "embedding_model": "test-emb",
        "rank": 4,
        "encoder": "linear",
        "avg_completion_tokens": {m: 10.0 for m in models},
    }
    return QualityPredictor(model, meta, HashEmbedder(dim))


class TestPublicContract(unittest.TestCase):
    def test_public_names(self):
        import mf_router

        self.assertEqual(
            sorted(mf_router.__all__),
            sorted(
                [
                    "QualityPredictor",
                    "QualityScores",
                    "UnknownModelError",
                    "WeightsMismatchError",
                    "load",
                    "__version__",
                ]
            ),
        )

    def test_module_does_not_import_repo_modules(self):
        import sys

        import mf_router  # noqa: F401

        loaded = [name for name in sys.modules if name.startswith("mf_router")]
        offenders = []
        for name in loaded:
            module = sys.modules[name]
            for attr in vars(module).values():
                if isinstance(attr, type) and attr.__module__ in (
                    "routers.mf_router",
                    "embedding.cache",
                    "utils",
                ):
                    offenders.append(name)
        self.assertEqual(offenders, [])

    def test_predict_quality_shape_and_models(self):
        predictor = make_predictor()
        scores = predictor.predict_quality(["hello", "world", "again"])
        self.assertIsInstance(scores, QualityScores)
        self.assertEqual(scores.models, ["a", "b"])
        self.assertEqual(scores.matrix.shape, (3, 2))
        self.assertEqual(scores.matrix.dtype, np.float32)
        self.assertEqual(len(scores), 3)
        frame = scores.to_df()
        self.assertEqual(list(frame.columns), ["a", "b"])
        self.assertEqual(frame.shape, (3, 2))

    def test_candidates_and_unknown(self):
        predictor = make_predictor(("a", "b", "c"))
        scores = predictor.predict_quality(["x"], candidates=["c", "a"])
        self.assertEqual(scores.models, ["c", "a"])
        np.testing.assert_array_equal(
            scores.matrix,
            predictor.predict_quality(["x"]).matrix[:, [2, 0]],
        )
        with self.assertRaises(UnknownModelError):
            predictor.predict_quality(["x"], candidates=["a", "zzz"])
        skipped = predictor.predict_quality(
            ["x"], candidates=["zzz", "b"], on_unknown="skip"
        )
        self.assertEqual(skipped.models, ["b"])
        with self.assertRaises(UnknownModelError):
            predictor.predict_quality(
                ["x"], candidates=["zzz"], on_unknown="skip"
            )

    def test_empty_queries(self):
        scores = make_predictor().predict_quality([])
        self.assertEqual(scores.matrix.shape, (0, 2))

    def test_deterministic(self):
        predictor = make_predictor()
        first = predictor.predict_quality(["q1", "q2"]).matrix
        second = predictor.predict_quality(["q1", "q2"]).matrix
        np.testing.assert_array_equal(first, second)


class TestLoad(unittest.TestCase):
    def test_load_roundtrip_with_injected_embedder(self):
        import tempfile

        from mf_router.weights import save_weights

        predictor = make_predictor()
        with tempfile.TemporaryDirectory() as tmp:
            save_weights(tmp, predictor._model, predictor.meta)
            loaded = load(tmp, embedder=HashEmbedder(16))
            self.assertEqual(loaded.models, ["a", "b"])
            np.testing.assert_array_equal(
                loaded.predict_quality(["q"]).matrix,
                predictor.predict_quality(["q"]).matrix,
            )

    def test_load_rejects_bad_bundle(self):
        import tempfile

        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "meta.json").write_text(
                '{"api_version": 99}', encoding="utf-8"
            )
            with self.assertRaises(WeightsMismatchError):
                load(tmp, embedder=HashEmbedder())
            with self.assertRaises(WeightsMismatchError):
                load(tmp + "/missing", embedder=HashEmbedder())

    def test_load_rejects_weights_that_do_not_match_meta(self):
        import tempfile

        from mf_router.weights import save_weights

        predictor = make_predictor(("a", "b", "c"))
        with tempfile.TemporaryDirectory() as tmp:
            save_weights(tmp, predictor._model, predictor.meta)
            meta = dict(predictor.meta, models=["a", "b"])
            Path(tmp, "meta.json").write_text(
                json.dumps(meta | {"api_version": 1}), encoding="utf-8"
            )
            with self.assertRaises(WeightsMismatchError):
                load(tmp, embedder=HashEmbedder())

    def test_wrong_embedding_dimension(self):
        predictor = make_predictor(dim=16)
        with self.assertRaises(WeightsMismatchError):
            predictor.predict_quality_from_embeddings(
                np.zeros((2, 8), np.float32)
            )


if __name__ == "__main__":
    unittest.main()
