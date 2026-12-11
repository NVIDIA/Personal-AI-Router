"""Train a quality model on one dataset and save it as a weights bundle."""

from pathlib import Path

import numpy as np

from .config import resolve_path
from .core import split as split_module
from .core.model import MFConfig, MFModel
from .data import io
from .data.embed import CachedEmbedder, SentenceTransformerEmbedder
from .errors import DataError
from .registry import ModelRegistry
from .weights import save_weights


def train(config, registry=None, embedder=None):
    """Train per ``config``; returns the weights directory."""
    registry = registry or ModelRegistry.load(resolve_path(config.registry))
    datasets_dir, weights_dir = (
        resolve_path(config.datasets_dir),
        resolve_path(config.weights_dir),
    )
    queries, executions = io.load_dataset(datasets_dir, config.dataset)
    parts = _load_or_create_split(config, datasets_dir, queries)
    train_ids = parts["train"]
    train_rows = io.select_rows(queries, train_ids)
    pool = registry.present(executions["model_name"].unique())
    performance = io.performance_matrix(train_rows, executions, pool)
    observed = np.sum(~np.isnan(performance), axis=0)
    if (observed == 0).any():
        missing = [m for m, n in zip(pool, observed) if n == 0]
        raise DataError(f"no training executions for models: {missing}")
    if embedder is None:
        embedder = CachedEmbedder(
            SentenceTransformerEmbedder(
                config.embedding_model, config.embedding_path
            ),
            cache_path=(
                resolve_path(config.cache_path) if config.cache_path else None
            ),
        )
    embeddings = embedder.embed(train_rows["prompt"].tolist())
    mf_config = MFConfig(
        rank=config.rank,
        encoder=config.encoder,
        lr=config.lr,
        epochs=config.epochs,
        seed=config.seed,
    )
    model, loss = MFModel.fit(embeddings, performance, mf_config)
    meta = {
        "name": config.name,
        "dataset": config.dataset,
        "split": config.split,
        "models": pool,
        "embedding_model": config.embedding_model,
        "rank": config.rank,
        "encoder": config.encoder,
        "lr": config.lr,
        "epochs": config.epochs,
        "seed": config.seed,
        "final_loss": loss,
        "n_train": int(len(train_rows)),
        "observed_per_model": {m: int(n) for m, n in zip(pool, observed)},
        "avg_completion_tokens": io.average_completion_tokens(
            executions, pool, train_ids
        ),
        "train_fingerprint": io.fingerprint(queries, train_ids),
        "score": config.score.params | {"policy": config.score.policy},
    }
    out_dir = Path(weights_dir) / config.name
    save_weights(out_dir, model, meta)
    return out_dir


def _load_or_create_split(config, datasets_dir, queries):
    path = (
        io.dataset_dir(datasets_dir, config.dataset)
        / "splits"
        / (config.split + ".json")
    )
    if path.exists():
        return io.read_split(path)
    if "train" not in config.fractions:
        raise DataError("fractions must contain a 'train' part")
    parts = split_module.split_ids(queries["sample_id"], config.fractions)
    io.write_split(path, parts)
    return parts
