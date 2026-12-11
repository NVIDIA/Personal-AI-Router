"""Public interface of mf_router.

``load(weights_dir)`` returns a ``QualityPredictor``; its ``predict_quality``
turns query texts into a ``QualityScores`` object holding the model list and
the quality matrix.  Nothing else in the package is meant to be imported from
outside.
"""

import numpy as np

from .data.embed import CachedEmbedder, SentenceTransformerEmbedder
from .errors import UnknownModelError, WeightsMismatchError
from .weights import load_model


class QualityScores:
    """Predicted quality: ``models[i]`` is column ``i`` of ``matrix``."""

    def __init__(self, models, matrix):
        self._models = list(models)
        self._matrix = np.asarray(matrix, dtype=np.float32)
        if self._matrix.ndim != 2 or self._matrix.shape[1] != len(
            self._models
        ):
            raise ValueError("matrix must have one column per model")

    @property
    def models(self):
        return list(self._models)

    @property
    def matrix(self):
        """float32 array of shape ``(n_queries, n_models)``."""
        return self._matrix

    def to_df(self):
        import pandas as pd

        return pd.DataFrame(self._matrix, columns=self._models)

    def __len__(self):
        return self._matrix.shape[0]

    def __repr__(self):
        return f"QualityScores(n_queries={len(self)}, models={self._models})"


class QualityPredictor:
    """Predicts per-model quality for query texts."""

    def __init__(self, model, meta, embedder):
        self._model = model
        self._meta = dict(meta)
        self._embedder = embedder

    @property
    def models(self):
        """Trained models in weight order (the column order of the matrix)."""
        return list(self._meta["models"])

    @property
    def meta(self):
        return dict(self._meta)

    def predict_quality(self, queries, candidates=None, on_unknown="raise"):
        """Embed ``queries`` and return their predicted quality.

        ``candidates`` restricts the columns (default: every trained model);
        a candidate without a trained vector raises ``UnknownModelError`` or,
        with ``on_unknown="skip"``, is dropped.
        """
        prompts = [str(query) for query in queries]
        if not prompts:
            embeddings = np.zeros((0, self._model.embedding_dim), np.float32)
        else:
            embeddings = self._embedder.embed(prompts)
        return self.predict_quality_from_embeddings(
            embeddings, candidates, on_unknown
        )

    def predict_quality_from_embeddings(
        self, embeddings, candidates=None, on_unknown="raise"
    ):
        """Same as ``predict_quality`` for pre-computed embeddings."""
        columns = self._columns(candidates, on_unknown)
        embeddings = np.asarray(embeddings, dtype=np.float32)
        if embeddings.ndim != 2 or (
            embeddings.shape[0]
            and embeddings.shape[1] != self._model.embedding_dim
        ):
            raise WeightsMismatchError(
                f"embeddings must be (n, {self._model.embedding_dim}), "
                f"got {embeddings.shape}"
            )
        quality = self._model.predict(embeddings)
        return QualityScores(
            [self._meta["models"][j] for j in columns], quality[:, columns]
        )

    def _columns(self, candidates, on_unknown):
        models = self._meta["models"]
        if candidates is None:
            return list(range(len(models)))
        wanted = list(dict.fromkeys(str(name) for name in candidates))
        index = {name: j for j, name in enumerate(models)}
        unknown = [name for name in wanted if name not in index]
        if unknown:
            if on_unknown == "raise":
                raise UnknownModelError(
                    f"no trained vector for models: {unknown}"
                )
            if on_unknown != "skip":
                raise ValueError("on_unknown must be 'raise' or 'skip'")
        columns = [index[name] for name in wanted if name in index]
        if not columns:
            raise UnknownModelError("no candidate has a trained vector")
        return columns


def load(weights_dir, embedder=None, cache_path=None):
    """Load a weights directory (``train`` output) into a predictor.

    ``embedder`` defaults to the sentence-transformers model named in the
    weights; ``cache_path`` adds an on-disk embedding cache for that default.
    """
    model, meta = load_model(weights_dir)
    if embedder is None:
        inner = SentenceTransformerEmbedder(meta["embedding_model"])
        embedder = CachedEmbedder(inner, cache_path)
    return QualityPredictor(model, meta, embedder)


__all__ = [
    "QualityPredictor",
    "QualityScores",
    "UnknownModelError",
    "WeightsMismatchError",
    "load",
]
