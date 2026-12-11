"""Step 二.4 of the plan: accept a collection and build the merged 14-model
tables of every dataset.

The historical tables are only read.  The merged copies (queries, historical
answers plus the answers of the two new models, split) live in
``data/datasets``.  An answer that failed or that has no reference answer
stays what it is, so the acceptance table reports it.
"""

import json
import shutil
from collections import Counter
from pathlib import Path

import pandas as pd

from ...data import io
from ...data.schema import EXECUTION_COLUMNS, validate_executions
from .collect import (
    COLLECT_DIR,
    PENDING,
    REQUEST_ERROR,
    config_id,
    load_run_config,
    read_records,
)
from .config import (
    DATA_DIR,
    DATASETS,
    EMBEDDING_CACHE,
    HISTORICAL_DIR,
    NEW_MODELS,
    RESULTS_DIR,
    SPLIT,
)

MERGED_DIR = DATA_DIR / "datasets"
CACHE_PATH = DATA_DIR / "cache" / EMBEDDING_CACHE.name
ACCEPTANCE_DIR = RESULTS_DIR / "acceptance"


def final_records(model_name, dataset, run_config=None, out_dir=COLLECT_DIR):
    """The records that count: the latest successful answer of every
    question under the current configuration."""
    run_config = run_config or load_run_config()
    fingerprint = config_id(run_config.models[model_name])
    latest = {}
    for record in read_records(
        Path(out_dir) / dataset / f"{model_name}.jsonl"
    ):
        if record["config_id"] == fingerprint and not record["error"]:
            latest[record["sample_id"]] = record
    return list(latest.values())


NUMERIC_COLUMNS = (
    "correct",
    "prompt_tokens",
    "completion_tokens",
    "cost_usd",
    "prefill_tps",
    "decode_tps",
    "ttft_s",
    "e2e_s",
)


def execution_rows(records):
    """Records in the historical execution columns (a missing number is
    NaN, as in the historical tables)."""
    frame = pd.DataFrame(
        [
            {
                "sample_id": record["sample_id"],
                "model_name": record["model_name"],
                "response": record["response"],
                "correct": record["correct"],
                "prompt_tokens": record["prompt_tokens"],
                "completion_tokens": record["completion_tokens"],
                "cost_usd": None,
                "prefill_tps": record["prefill_tps"],
                "decode_tps": record["decode_tps"],
                "ttft_s": record["ttft_s"],
                "e2e_s": record["e2e_s"],
                "error": record["error"],
                "collected_at": record["collected_at"],
                "endpoint": record["endpoint"],
                "gen_config": json.dumps(record["gen_config"], sort_keys=True),
            }
            for record in records
        ],
        columns=list(EXECUTION_COLUMNS),
    )
    return frame.astype({column: float for column in NUMERIC_COLUMNS})


def _answers(model_name, datasets, run_config, out_dir):
    """Per dataset: the question table, the split, every stored attempt and
    the latest successful attempt of each question under the current
    configuration."""
    fingerprint = config_id(run_config.models[model_name])
    for dataset in datasets:
        queries, _ = io.load_dataset(HISTORICAL_DIR, dataset, validate=False)
        parts = io.read_split(
            HISTORICAL_DIR / dataset / "splits" / f"{SPLIT}.json"
        )
        attempts = read_records(
            Path(out_dir) / dataset / f"{model_name}.jsonl"
        )
        successful = [
            record
            for record in attempts
            if record["config_id"] == fingerprint and not record["error"]
        ]
        yield dataset, queries, parts, attempts, successful


def acceptance(
    model_name, run_config=None, out_dir=COLLECT_DIR, datasets=None
):
    """Per dataset and split: expected, answered and graded questions."""
    run_config = run_config or load_run_config()
    rows = []
    for dataset, _, parts, _, successful in _answers(
        model_name, datasets or DATASETS, run_config, out_dir
    ):
        latest = {record["sample_id"]: record for record in successful}
        for split in ("train", "val"):
            ids = [str(sample_id) for sample_id in parts[split]]
            answered = [s for s in ids if s in latest]
            graded = [
                s
                for s in answered
                if latest[s]["correct"] is not None
                and latest[s]["grade_reason"] not in (PENDING, REQUEST_ERROR)
            ]
            rows.append(
                {
                    "model": model_name,
                    "dataset": dataset,
                    "split": split,
                    "expected": len(ids),
                    "answered": len(answered),
                    "graded": len(graded),
                    "missing_answers": len(ids) - len(answered),
                    "no_valid_grade": len(answered) - len(graded),
                    "missing_ids": " ".join(sorted(set(ids) - set(answered))),
                    "ungraded_ids": " ".join(
                        sorted(set(answered) - set(graded))
                    ),
                }
            )
    return pd.DataFrame(rows)


def checks(model_name, run_config=None, out_dir=COLLECT_DIR, datasets=None):
    """Per dataset: attempt counts, duplicate keys, unknown ids and the
    split checks."""
    run_config = run_config or load_run_config()
    fingerprint = config_id(run_config.models[model_name])
    rows = []
    for dataset, queries, parts, attempts, successful in _answers(
        model_name, datasets or DATASETS, run_config, out_dir
    ):
        known = set(queries["sample_id"].astype(str))
        keys = Counter(record["sample_id"] for record in successful)
        train, val = (
            set(map(str, parts[split])) for split in ("train", "val")
        )
        rows.append(
            {
                "model": model_name,
                "dataset": dataset,
                "attempts": len(attempts),
                "failed_attempts": sum(
                    bool(record["error"]) for record in attempts
                ),
                "other_config_attempts": sum(
                    record["config_id"] != fingerprint and not record["error"]
                    for record in attempts
                ),
                "duplicate_keys": sum(
                    1 for count in keys.values() if count > 1
                ),
                "unknown_ids": sum(
                    record["sample_id"] not in known for record in attempts
                ),
                "train_val_overlap": len(train & val),
                "split_covers_table": (train | val) == known,
                "truncated": sum(
                    record["finish_reason"] == "length"
                    for record in successful
                ),
            }
        )
    return pd.DataFrame(rows)


def merge_dataset(dataset, run_config=None, out_dir=COLLECT_DIR):
    """Write the 14-model tables of ``dataset``; returns the answer count
    per model.  Only answers to questions of the table are merged."""
    queries, executions = io.load_dataset(HISTORICAL_DIR, dataset)
    parts = io.read_split(
        HISTORICAL_DIR / dataset / "splits" / f"{SPLIT}.json"
    )
    known = set(queries["sample_id"].astype(str))
    tables = [executions]
    for model in NEW_MODELS:
        records = final_records(model, dataset, run_config, out_dir)
        tables.append(
            execution_rows(
                [record for record in records if record["sample_id"] in known]
            )
        )
    merged = pd.concat(tables, ignore_index=True)[list(EXECUTION_COLUMNS)]
    validate_executions(merged)
    io.save_dataset(MERGED_DIR, dataset, queries, merged)
    io.write_split(
        io.dataset_dir(MERGED_DIR, dataset) / "splits" / f"{SPLIT}.json", parts
    )
    return merged["model_name"].value_counts().sort_index().to_dict()


def copy_embedding_cache():
    """The router embeds the historical ``prompt`` texts; a copy of the
    historical cache keeps the experiment from writing into it."""
    CACHE_PATH.parent.mkdir(parents=True, exist_ok=True)
    if not CACHE_PATH.exists():
        shutil.copy2(EMBEDDING_CACHE, CACHE_PATH)


def main_accept(model_name):
    ACCEPTANCE_DIR.mkdir(parents=True, exist_ok=True)
    for name, table in (
        ("acceptance", acceptance(model_name)),
        ("checks", checks(model_name)),
    ):
        table.to_csv(
            ACCEPTANCE_DIR / f"{name}_{model_name}.csv",
            index=False,
            encoding="utf-8",
        )
        print(table.to_string(index=False))
    return 0


def main_merge():
    copy_embedding_cache()
    counts = {dataset: merge_dataset(dataset) for dataset in DATASETS}
    ACCEPTANCE_DIR.mkdir(parents=True, exist_ok=True)
    (ACCEPTANCE_DIR / "merged_counts.json").write_text(
        json.dumps(counts, indent=1), encoding="utf-8"
    )
    for dataset, entry in counts.items():
        print(dataset, entry)
    return 0
