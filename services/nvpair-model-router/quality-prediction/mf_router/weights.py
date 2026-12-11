"""Weight bundles: ``model.pt`` (encoder + per-model factors), ``meta.json``.

The meta records everything needed to rebuild and use the model: the ordered
model list, the embedding model, hyper-parameters, seed, the training-data
fingerprint, the average completion tokens per model (for the decision cost)
and the ``api_version`` of the bundle format.
"""

import json
from pathlib import Path

import torch

from .core.model import MFConfig, MFModel
from .errors import WeightsMismatchError

API_VERSION = 1
MODEL_FILE = "model.pt"
META_FILE = "meta.json"


def save_weights(directory, model, meta):
    directory = Path(directory)
    directory.mkdir(parents=True, exist_ok=True)
    torch.save(model.state_dict(), directory / MODEL_FILE)
    payload = dict(meta, api_version=API_VERSION)
    (directory / META_FILE).write_text(
        json.dumps(payload, indent=2, ensure_ascii=False), encoding="utf-8"
    )


def read_meta(directory):
    path = Path(directory) / META_FILE
    if not path.exists():
        raise WeightsMismatchError(f"no weights found at {path}")
    with path.open(encoding="utf-8") as handle:
        meta = json.load(handle)
    if meta.get("api_version") != API_VERSION:
        raise WeightsMismatchError(
            f"{path}: api_version {meta.get('api_version')!r} is not "
            f"supported (expected {API_VERSION})"
        )
    for key in ("models", "embedding_model", "rank", "encoder"):
        if key not in meta:
            raise WeightsMismatchError(f"{path}: meta lacks {key!r}")
    return meta


def load_model(directory):
    """Return ``(MFModel, meta)`` rebuilt from a weights directory."""
    meta = read_meta(directory)
    state = torch.load(
        Path(directory) / MODEL_FILE, map_location="cpu", weights_only=True
    )
    config = MFConfig(rank=meta["rank"], encoder=meta["encoder"])
    try:
        model = MFModel.from_state_dict(state, config)
        n_models = model.model_factors.shape[0]
        if (
            n_models != len(meta["models"])
            or model.model_bias.shape[0] != n_models
        ):
            raise ValueError(
                f"{n_models} model vectors but "
                f"{len(meta['models'])} models in meta"
            )
    except (KeyError, IndexError, RuntimeError, ValueError) as error:
        raise WeightsMismatchError(
            f"{directory}: weights do not match meta ({error})"
        ) from error
    return model, meta
