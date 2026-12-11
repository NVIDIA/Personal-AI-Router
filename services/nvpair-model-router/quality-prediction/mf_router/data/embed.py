"""Prompt embeddings.

``Embedder`` turns prompt texts into one vector per prompt.  ``CachedEmbedder``
stores vectors in a local pickle keyed by ``sha256(prompt + model)``, the same
key the legacy RouterBench cache used, so an existing cache file can be
imported instead of recomputing embeddings.
"""

import hashlib
import pickle
import threading
from pathlib import Path
from typing import Protocol, Sequence

import numpy as np

EMPTY = np.zeros((0, 0), dtype=np.float32)


class Embedder(Protocol):
    name: str

    def embed(self, prompts: Sequence[str]) -> np.ndarray: ...


def embedding_hash(prompt, model_name):
    return hashlib.sha256((prompt + model_name).encode()).hexdigest()


class SentenceTransformerEmbedder:
    """Local sentence-transformers model; ``local_path`` may point at a saved
    copy so nothing is downloaded."""

    def __init__(
        self, model_name, local_path=None, device=None, batch_size=32
    ):
        self.name = model_name
        self._local_path = local_path or model_name
        self._device = device
        self._batch_size = batch_size
        self._lock = threading.Lock()
        self._model = None

    def _load(self):
        if self._model is None:
            try:
                from sentence_transformers import SentenceTransformer
            except ImportError as error:  # pragma: no cover - optional dep
                raise ImportError(
                    "sentence-transformers is required for the default "
                    "embedder; install it or pass embedder= to load()"
                ) from error
            self._model = SentenceTransformer(
                self._local_path, device=self._device
            )
        return self._model

    def embed(self, prompts):
        prompts = list(prompts)
        if not prompts:
            return EMPTY
        with self._lock:
            vectors = self._load().encode(prompts, batch_size=self._batch_size)
        return np.asarray(vectors, dtype=np.float32)


class CachedEmbedder:
    """Wraps another embedder with an on-disk ``{hash: vector}`` cache."""

    def __init__(self, inner=None, cache_path=None, name=None):
        self.inner = inner
        if inner is None and name is None:
            raise ValueError("give an inner embedder or a model name")
        self.name = name or inner.name
        self.cache_path = Path(cache_path) if cache_path is not None else None
        self._cache = {}
        self._lock = threading.Lock()
        self._dirty = False
        if self.cache_path is not None and self.cache_path.exists():
            with self.cache_path.open("rb") as handle:
                self._cache = pickle.load(handle)

    @property
    def size(self):
        return len(self._cache)

    def embed(self, prompts):
        prompts = [str(prompt) for prompt in prompts]
        if not prompts:
            return EMPTY
        with self._lock:
            missing = [
                prompt
                for prompt in dict.fromkeys(prompts)
                if embedding_hash(prompt, self.name) not in self._cache
            ]
            if missing:
                if self.inner is None:
                    raise ValueError(
                        f"{len(missing)} prompts are not in the embedding "
                        "cache and no inner embedder was configured"
                    )
                vectors = np.asarray(
                    self.inner.embed(missing), dtype=np.float32
                )
                if vectors.shape[0] != len(missing):
                    raise ValueError(
                        f"embedder returned {vectors.shape[0]} vectors for "
                        f"{len(missing)} prompts"
                    )
                for prompt, vector in zip(missing, vectors):
                    self._cache[embedding_hash(prompt, self.name)] = vector
                self._dirty = True
                self._save()
            return np.vstack(
                [self._cache[embedding_hash(p, self.name)] for p in prompts]
            )

    def import_legacy(self, path):
        """Merge a legacy cache pickle (list of dicts) into this cache."""
        with Path(path).open("rb") as handle:
            entries = pickle.load(handle)
        with self._lock:
            for entry in entries:
                self._cache.setdefault(
                    entry["hash"],
                    np.asarray(entry["embedding"], dtype=np.float32),
                )
            self._dirty = True
            self._save()

    def _save(self):
        if self.cache_path is not None and self._dirty:
            self.cache_path.parent.mkdir(parents=True, exist_ok=True)
            with self.cache_path.open("wb") as handle:
                pickle.dump(
                    self._cache, handle, protocol=pickle.HIGHEST_PROTOCOL
                )
            self._dirty = False
