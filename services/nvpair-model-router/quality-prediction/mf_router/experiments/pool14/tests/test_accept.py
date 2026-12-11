"""Tests of the acceptance table and of the merged 14-model tables."""

import math
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import pandas as pd

from mf_router.data import io
from mf_router.data.schema import EXECUTION_COLUMNS
from mf_router.experiments.pool14 import accept
from mf_router.experiments.pool14.collect import (
    ModelConfig,
    RunConfig,
    config_id,
    write_records,
)

GEMMA, QWEN = "gemma-4-26b-a4b", "qwen3.6-35b-a3b"
OLD_CONFIG = "000000000000"


def write_historical(root, ids, train, val):
    queries = pd.DataFrame(
        {
            "sample_id": ids,
            "dataset": "toy",
            "prompt": [f"prompt {sample_id}" for sample_id in ids],
            "model_input": [f"input {sample_id}" for sample_id in ids],
        }
    )
    executions = pd.DataFrame(
        [
            {
                "sample_id": sample_id,
                "model_name": model,
                "response": "A",
                "correct": 1.0,
                "prompt_tokens": 5.0,
                "completion_tokens": 1,
                "cost_usd": 0.001,
                "prefill_tps": None,
                "decode_tps": None,
                "ttft_s": None,
                "e2e_s": None,
                "error": "",
                "collected_at": "2024-01-01T00:00:00",
                "endpoint": None,
                "gen_config": None,
            }
            for sample_id in ids
            for model in ("h1", "h2")
        ],
        columns=list(EXECUTION_COLUMNS),
    )
    io.save_dataset(root, "toy", queries, executions)
    io.write_split(
        root / "toy" / "splits" / "legacy_70_30.json",
        {"train": train, "val": val},
    )


def record(sample_id, model, fingerprint, correct=1.0, error="", reason="ok"):
    return {
        "dataset": "toy",
        "sample_id": sample_id,
        "model_name": model,
        "config_id": fingerprint,
        "grader_version": "pool14-1.0",
        "input_sha256": "",
        "endpoint": "http://x/v1",
        "gen_config": {"max_tokens": 8},
        "collected_at": "2026-12-07T00:00:00+00:00",
        "response": "" if error else "B",
        "reasoning": "",
        "correct": None if error or correct is None else correct,
        "grade_reason": "request_error" if error else reason,
        "finish_reason": None if error else "stop",
        "prompt_tokens": 5,
        "completion_tokens": None if error else 3,
        "reasoning_tokens": None,
        "ttft_s": None if error else 0.5,
        "e2e_s": None if error else 1.0,
        "prefill_tps": None,
        "decode_tps": None if error else 4.0,
        "error": error,
    }


class AcceptTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(ignore_cleanup_errors=True)
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        self.historical = root / "historical"
        write_historical(
            self.historical,
            ["q1", "q2", "q3", "q4", "q5"],
            ["q1", "q2", "q3"],
            ["q4", "q5"],
        )
        self.out = root / "collect"
        self.merged = root / "merged"
        models = {
            name: ModelConfig(name, "http://x/v1", name, "dep", {"d": {}})
            for name in (GEMMA, QWEN)
        }
        self.run_config = RunConfig(models, 1, 1.0, 0)
        self.fingerprint = config_id(models[GEMMA])
        for name, value in (
            ("HISTORICAL_DIR", self.historical),
            ("DATASETS", ("toy",)),
            ("MERGED_DIR", self.merged),
        ):
            patcher = mock.patch.object(accept, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)
        gemma = [
            record("q1", GEMMA, self.fingerprint),
            dict(
                record("q1", GEMMA, self.fingerprint),
                collected_at="2026-12-08T00:00:00+00:00",
            ),
            record("q2", GEMMA, self.fingerprint, error="HTTP 500"),
            record("q2", GEMMA, self.fingerprint),
            record("q3", GEMMA, OLD_CONFIG),
            record("q4", GEMMA, self.fingerprint, correct=None),
            record("zz", GEMMA, self.fingerprint),
        ]
        write_records(self.out / "toy" / f"{GEMMA}.jsonl", gemma)
        write_records(
            self.out / "toy" / f"{QWEN}.jsonl",
            [
                record(sample_id, QWEN, config_id(models[QWEN]))
                for sample_id in ("q1", "q2", "q3", "q4", "q5")
            ],
        )

    def test_final_records_keep_the_latest_answer_under_the_config(self):
        records = accept.final_records(GEMMA, "toy", self.run_config, self.out)
        latest = {entry["sample_id"]: entry for entry in records}
        self.assertEqual(set(latest), {"q1", "q2", "q4", "zz"})
        self.assertEqual(
            latest["q1"]["collected_at"], "2026-12-08T00:00:00+00:00"
        )
        self.assertIsNone(latest["q4"]["correct"])

    def test_acceptance_counts_per_split(self):
        table = accept.acceptance(GEMMA, self.run_config, self.out).set_index(
            "split"
        )
        train, val = table.loc["train"], table.loc["val"]
        self.assertEqual(
            train[["expected", "answered", "graded"]].tolist(), [3, 2, 2]
        )
        self.assertEqual(train["missing_ids"], "q3")
        self.assertEqual(
            val[["expected", "answered", "graded"]].tolist(), [2, 1, 0]
        )
        self.assertEqual(
            (val["missing_ids"], val["ungraded_ids"]), ("q5", "q4")
        )

    def test_checks_count_attempts_and_keys(self):
        row = accept.checks(GEMMA, self.run_config, self.out).iloc[0]
        values = row[
            [
                "attempts",
                "failed_attempts",
                "other_config_attempts",
                "duplicate_keys",
                "unknown_ids",
                "train_val_overlap",
                "split_covers_table",
                "truncated",
            ]
        ].tolist()
        self.assertEqual(values, [7, 1, 1, 1, 1, 0, True, 0])

    def test_execution_rows_are_numeric_with_empty_cost(self):
        frame = accept.execution_rows(
            accept.final_records(GEMMA, "toy", self.run_config, self.out)
        )
        self.assertEqual(list(frame.columns), list(EXECUTION_COLUMNS))
        for column in ("correct", "cost_usd", "e2e_s", "completion_tokens"):
            self.assertTrue(pd.api.types.is_float_dtype(frame[column]))
        self.assertTrue(frame["cost_usd"].isna().all())
        by_id = frame.set_index("sample_id")
        self.assertTrue(math.isnan(by_id.at["q4", "correct"]))
        self.assertEqual(by_id.at["q1", "correct"], 1.0)

    def test_merge_keeps_the_history_and_adds_the_new_answers(self):
        counts = accept.merge_dataset("toy", self.run_config, self.out)
        self.assertEqual(counts, {GEMMA: 3, QWEN: 5, "h1": 5, "h2": 5})
        queries, executions = io.load_dataset(self.merged, "toy")
        self.assertEqual(len(queries), 5)
        self.assertEqual(len(executions), 18)
        gemma = executions[executions["model_name"] == GEMMA]
        self.assertEqual(sorted(gemma["sample_id"]), ["q1", "q2", "q4"])
        self.assertTrue(pd.api.types.is_float_dtype(executions["correct"]))
        self.assertTrue((executions["cost_usd"].dropna() == 0.001).all())
        parts = io.read_split(
            self.merged / "toy" / "splits" / "legacy_70_30.json"
        )
        self.assertEqual(
            parts, {"train": ["q1", "q2", "q3"], "val": ["q4", "q5"]}
        )


if __name__ == "__main__":
    unittest.main()
