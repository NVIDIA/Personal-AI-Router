"""Train one quality router per pool (A: the 12 historical models, B:
the same 12 plus the 2 new ones) on the training questions of all six
datasets together, and compare them pairwise on the validation questions
of the six datasets.

Both routers use the historical MF settings (rank 64, linear encoder,
lr 1e-3, 200 epochs, seed 1234); nothing is tuned.  A validation
question counts when every one of the 14 models has a grade for it, so
A and B are always compared on the same questions.
"""

import json
from math import comb

import pandas as pd

from ...data import io
from .accept import MERGED_DIR
from .compare import (
    POOL_A,
    POOL_B,
    cost_latency,
    evaluate_dataset,
    train_both,
)
from .config import DATASETS, RESULTS_DIR, SPLIT

POOLED = "pooled"
QUERY_COLUMNS = ("sample_id", "dataset", "prompt", "model_input")
CHOICE_COLUMNS = ((POOL_A, "a_choice"), (POOL_B, "b_choice"))
POOLED_DIR = RESULTS_DIR / "pooled"


def build_pooled():
    """Write the six merged datasets as one dataset directory; returns the
    size of its splits."""
    queries, executions, parts = [], [], {"train": [], "val": []}
    for dataset in DATASETS:
        table, answers = io.load_dataset(MERGED_DIR, dataset)
        queries.append(table[list(QUERY_COLUMNS)])
        executions.append(answers)
        split = io.read_split(
            MERGED_DIR / dataset / "splits" / f"{SPLIT}.json"
        )
        for name, ids in parts.items():
            ids.extend(str(sample_id) for sample_id in split[name])
    io.save_dataset(
        MERGED_DIR,
        POOLED,
        pd.concat(queries, ignore_index=True),
        pd.concat(executions, ignore_index=True),
    )
    io.write_split(MERGED_DIR / POOLED / "splits" / f"{SPLIT}.json", parts)
    return {name: len(ids) for name, ids in parts.items()}


def _with_source(decisions):
    """The decisions indexed by question, with the dataset every question
    came from."""
    queries, _ = io.load_dataset(MERGED_DIR, POOLED, validate=False)
    source = queries.set_index("sample_id")["dataset"]
    return decisions.assign(
        source=decisions["sample_id"].map(source)
    ).set_index("sample_id")


def _per_dataset(frame):
    """Every source dataset's questions in turn, then all of them."""
    for dataset in (*DATASETS, POOLED):
        yield dataset, (
            frame if dataset == POOLED else frame[frame["source"] == dataset]
        )


def mcnemar_p(improved, regressed):
    """Two-sided exact binomial test of improved against regressed."""
    total = improved + regressed
    if total == 0:
        return 1.0
    lower = min(improved, regressed)
    tail = sum(comb(total, k) for k in range(lower + 1)) / 2**total
    return min(1.0, 2 * tail)


def by_dataset(frame):
    """Per source dataset, and over all of them: the paired result of the
    two routers."""
    rows = []
    for dataset, mine in _per_dataset(frame):
        ca = mine["a_correct"].to_numpy()
        cb = mine["b_correct"].to_numpy()
        improved = int(((ca == 0) & (cb == 1)).sum())
        regressed = int(((ca == 1) & (cb == 0)).sum())
        rows.append(
            {
                "dataset": dataset,
                "n_paired": len(mine),
                "accuracy_a": float(ca.mean()),
                "accuracy_b": float(cb.mean()),
                "diff_pp": float((cb.mean() - ca.mean()) * 100),
                "improved": improved,
                "regressed": regressed,
                "p_value": mcnemar_p(improved, regressed),
            }
        )
    return pd.DataFrame(rows)


def selection(frame):
    """Per source dataset, and over all of them: how many questions each
    router gave to each model."""
    rows = []
    for dataset, mine in _per_dataset(frame):
        for pool, column in CHOICE_COLUMNS:
            for model, count in mine[column].value_counts().items():
                rows.append(
                    {
                        "dataset": dataset,
                        "pool": pool,
                        "model": model,
                        "selected": int(count),
                    }
                )
    return pd.DataFrame(rows)


def cost_by_dataset(frame):
    """Per source dataset, and over all of them: price, output length and
    elapsed time of the answers each router selected."""
    _, executions = io.load_dataset(MERGED_DIR, POOLED)
    rows = []
    for dataset, mine in _per_dataset(frame):
        mine = mine.reset_index()
        choices = {pool: mine[column] for pool, column in CHOICE_COLUMNS}
        rows.extend(cost_latency(dataset, mine, choices, executions))
    return pd.DataFrame(rows)


def main_pooled():
    sizes = build_pooled()
    for pool, out_dir in train_both(POOLED).items():
        print(f"{POOLED} {pool}: {out_dir}")
    result, decisions, utilization, _, missing = evaluate_dataset(POOLED)
    frame = _with_source(decisions)
    POOLED_DIR.mkdir(parents=True, exist_ok=True)
    for name, table in (
        ("by_dataset", by_dataset(frame)),
        ("cost_latency", cost_by_dataset(frame)),
        ("decisions", decisions),
        ("selection", selection(frame)),
        ("utilization", pd.DataFrame(utilization)),
    ):
        table.to_csv(POOLED_DIR / f"{name}.csv", index=False, encoding="utf-8")
    (POOLED_DIR / "summary.json").write_text(
        json.dumps(
            {"splits": sizes, "result": result, "missing": missing}, indent=1
        ),
        encoding="utf-8",
    )
    print(by_dataset(frame).to_string(index=False))
    print(json.dumps(result, indent=1))
    return 0
