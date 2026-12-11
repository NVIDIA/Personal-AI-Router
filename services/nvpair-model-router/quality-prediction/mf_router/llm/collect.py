"""Collect a model's answers for a queries table (resumable, concurrent).

Each answered query becomes one ``executions`` row: response, correctness
(from a grader), token usage, cost (registry price) and timings.  The table
is checkpointed to ``out_path`` so an interrupted run continues where it
stopped; rows with an empty ``error`` are not requested again.
"""

import json
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone

import pandas as pd

from ..data.schema import EXECUTION_COLUMNS
from ..errors import DataError


def collect(
    queries,
    spec,
    client,
    grader=None,
    gen_config=None,
    out_path=None,
    workers=1,
    checkpoint_every=20,
):
    """Return the executions table for ``spec`` over ``queries``."""
    gen_config = dict(gen_config or {})
    done = _load_done(out_path)
    pending = queries[~queries["sample_id"].isin(done)]
    if grader is not None and not pending.empty:
        require_grader_inputs(grader, pending)
    rows = list(done.values())
    if not pending.empty:
        records = [row for row in pending.to_dict("records")]
        with ThreadPoolExecutor(max_workers=max(1, workers)) as pool:
            futures = [
                pool.submit(_run_one, record, spec, client, grader, gen_config)
                for record in records
            ]
            for count, future in enumerate(futures, start=1):
                rows.append(future.result())
                if out_path and count % checkpoint_every == 0:
                    _write(rows, out_path)
        if out_path:
            _write(rows, out_path)
    return _to_frame(rows)


def require_grader_inputs(grader, queries):
    """Raise ``DataError`` before any model call when a column the grader
    needs is missing or empty for every query."""
    for column in getattr(grader, "requires", ()):
        if column not in queries.columns or queries[column].isna().all():
            raise DataError(
                f"{type(grader).__name__} needs the queries[{column!r}] "
                "column, which is missing or empty; import the dataset with "
                "its answer key (--key-dir) or add the column"
            )


def grade_executions(queries, executions, grader):
    """Re-grade an executions table (``correct`` and ``error`` columns)."""
    lookup = queries.set_index("sample_id")
    known = executions["sample_id"].isin(lookup.index)
    if known.any():
        require_grader_inputs(
            grader, lookup.loc[executions["sample_id"][known]]
        )
    corrected = []
    for row in executions.to_dict("records"):
        query = (
            lookup.loc[row["sample_id"]].to_dict()
            if row["sample_id"] in lookup.index
            else {}
        )
        if row.get("error"):
            corrected.append(float("nan"))
            continue
        corrected.append(float(grader.grade(row.get("response", ""), query)))
    executions = executions.copy()
    executions["correct"] = corrected
    return executions


def _run_one(record, spec, client, grader, gen_config):
    prompt = record.get("model_input")
    if not isinstance(prompt, str) or not prompt:
        prompt = record["prompt"]
    completion = client.complete(prompt, **gen_config)
    correct = float("nan")
    error = completion.error
    if not error and grader is not None:
        correct = float(grader.grade(completion.text, record))
    return {
        "sample_id": str(record["sample_id"]),
        "model_name": spec.name,
        "response": completion.text,
        "correct": correct,
        "prompt_tokens": completion.prompt_tokens,
        "completion_tokens": completion.completion_tokens,
        "cost_usd": spec.request_cost(
            completion.prompt_tokens, completion.completion_tokens
        ),
        "prefill_tps": completion.prefill_tps,
        "decode_tps": completion.decode_tps,
        "ttft_s": completion.ttft_s,
        "e2e_s": completion.e2e_s,
        "error": error,
        "collected_at": datetime.now(timezone.utc).isoformat(),
        "endpoint": getattr(client, "base_url", "") or "",
        "gen_config": json.dumps(gen_config, sort_keys=True),
    }


def _load_done(out_path):
    if not out_path:
        return {}
    try:
        table = pd.read_parquet(out_path)
    except FileNotFoundError:
        return {}
    table = table[table["error"] == ""]
    return {str(row["sample_id"]): row for row in table.to_dict("records")}


def _to_frame(rows):
    frame = pd.DataFrame(rows, columns=list(EXECUTION_COLUMNS))
    if not frame.empty:
        duplicated = frame["sample_id"].duplicated()
        if duplicated.any():
            raise DataError("duplicate sample_id in executions")
    return frame


def _write(rows, out_path):
    from pathlib import Path

    path = Path(out_path)
    path.parent.mkdir(parents=True, exist_ok=True)
    _to_frame(rows).to_parquet(path, index=False)
