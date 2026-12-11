"""Reading and writing the data tables, and building matrices from them."""

import hashlib
import json
from pathlib import Path

import numpy as np
import pandas as pd

from . import schema

QUERIES_FILE = "queries.parquet"
EXECUTIONS_FILE = "executions.parquet"


def read_table(path):
    path = Path(path)
    if path.suffix == ".parquet":
        return pd.read_parquet(path)
    if path.suffix == ".csv":
        return pd.read_csv(path, keep_default_na=False, na_values=[""])
    if path.suffix in (".pkl", ".pickle"):
        return pd.read_pickle(path)
    raise ValueError(f"unsupported table format: {path.suffix}")


def write_table(frame, path):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    if path.suffix == ".parquet":
        frame.to_parquet(path, index=False)
    elif path.suffix == ".csv":
        frame.to_csv(path, index=False)
    else:
        raise ValueError(f"unsupported table format: {path.suffix}")


def dataset_dir(root, name):
    return Path(root) / name


def load_dataset(root, name, validate=True):
    """Return ``(queries, executions)`` of dataset ``name`` under ``root``."""
    directory = dataset_dir(root, name)
    queries = read_table(directory / QUERIES_FILE)
    executions = read_table(directory / EXECUTIONS_FILE)
    if validate:
        schema.validate_queries(queries)
        schema.validate_executions(executions)
    return queries, executions


def save_dataset(root, name, queries, executions):
    directory = dataset_dir(root, name)
    write_table(queries, directory / QUERIES_FILE)
    write_table(executions, directory / EXECUTIONS_FILE)


def select_rows(queries, sample_ids):
    """Rows of ``queries`` whose id is in ``sample_ids``, table order kept."""
    wanted = set(sample_ids)
    return queries[queries["sample_id"].isin(wanted)]


def performance_matrix(queries, executions, models):
    """True quality (n x m, float32, NaN = model not run) in table order."""
    table = executions.pivot(
        index="sample_id", columns="model_name", values="correct"
    )
    table = table.reindex(index=queries["sample_id"], columns=models)
    return table.to_numpy(dtype=np.float32)


def cost_matrix(queries, executions, models):
    """Real cost in USD per (query, model), NaN = not run."""
    table = executions.pivot(
        index="sample_id", columns="model_name", values="cost_usd"
    )
    table = table.reindex(index=queries["sample_id"], columns=models)
    return table.to_numpy(dtype=np.float64)


def average_completion_tokens(executions, models, sample_ids):
    """Mean completion tokens per model over the given queries."""
    subset = executions[executions["sample_id"].isin(set(sample_ids))]
    means = subset.groupby("model_name")["completion_tokens"].mean()
    return {model: float(means[model]) for model in models}


def read_split(path):
    return json.loads(Path(path).read_text(encoding="utf-8"))


def write_split(path, parts):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(parts, indent=1), encoding="utf-8")


def fingerprint(queries, sample_ids):
    """Short hash of the training rows (ids and prompt texts)."""
    digest = hashlib.sha256()
    for row in select_rows(queries, sample_ids).itertuples(index=False):
        digest.update(str(row.sample_id).encode("utf-8"))
        digest.update(b"\x00")
        digest.update(row.prompt.encode("utf-8"))
        digest.update(b"\x00")
    return digest.hexdigest()[:16]
