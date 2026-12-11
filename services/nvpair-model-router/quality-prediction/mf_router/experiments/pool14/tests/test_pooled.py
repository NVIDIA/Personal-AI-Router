"""Tests of the routers trained on the training questions of several
datasets together."""

import json
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import pandas as pd

from mf_router.data import io
from mf_router.experiments.pool14 import compare, pooled
from mf_router.experiments.pool14.tests.test_compare import (
    ALL_MODELS,
    HISTORICAL,
    build_dataset,
    write_registry,
)

SECOND = "two"


def rename(ids):
    return SECOND + "-" + ids.astype(str)


def copy_dataset(merged):
    """``toy`` a second time: the same questions and training answers under
    other ids; its second historical model has no answer to the hard
    validation questions."""
    queries, executions = io.load_dataset(merged, "toy")
    parts = io.read_split(merged / "toy" / "splits" / "legacy_70_30.json")
    queries = queries.assign(
        sample_id=rename(queries["sample_id"]), dataset=SECOND
    )
    executions = executions.assign(sample_id=rename(executions["sample_id"]))
    hard = executions["sample_id"].str[-2:].astype(int) % 2 == 1
    unanswered = (
        executions["model_name"].eq("h2")
        & hard
        & executions["sample_id"].str.startswith(SECOND + "-val-")
    )
    io.save_dataset(merged, SECOND, queries, executions[~unanswered])
    io.write_split(
        merged / SECOND / "splits" / "legacy_70_30.json",
        {
            name: [SECOND + "-" + sample_id for sample_id in ids]
            for name, ids in parts.items()
        },
    )


class PooledTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        tmp = tempfile.TemporaryDirectory(ignore_cleanup_errors=True)
        cls.addClassCleanup(tmp.cleanup)
        root = Path(tmp.name)
        merged, cache_path = build_dataset(root)
        copy_dataset(merged)
        cls.weights = root / "weights"
        prices = {model: 1e-6 for model in HISTORICAL}
        values = {
            "MERGED_DIR": merged,
            "DATASETS": ("toy", SECOND),
            "WEIGHTS_DIR": cls.weights,
            "CACHE_PATH": cache_path,
            "POOLS": {
                "pool12": write_registry(
                    root / "pool12.yaml", HISTORICAL, prices
                ),
                "pool14": write_registry(
                    root / "pool14.yaml", ALL_MODELS, prices
                ),
            },
        }
        for module in (compare, pooled):
            for name, value in values.items():
                if name not in vars(module):
                    continue
                patcher = mock.patch.object(module, name, value)
                patcher.start()
                cls.addClassCleanup(patcher.stop)
        patcher = mock.patch.object(pooled, "POOLED_DIR", root / "pooled")
        patcher.start()
        cls.addClassCleanup(patcher.stop)
        pooled.main_pooled()

    def table(self, name):
        return pd.read_csv(pooled.POOLED_DIR / f"{name}.csv")

    def test_pooled_table_holds_every_question(self):
        queries, executions = io.load_dataset(pooled.MERGED_DIR, pooled.POOLED)
        self.assertEqual(len(queries), 96)
        self.assertTrue(queries["sample_id"].is_unique)
        self.assertEqual(
            queries["dataset"].value_counts().to_dict(),
            {"toy": 48, SECOND: 48},
        )
        self.assertEqual(len(executions), 96 * len(ALL_MODELS) - 6)
        parts = io.read_split(
            pooled.MERGED_DIR / "pooled" / "splits" / "legacy_70_30.json"
        )
        self.assertEqual(
            {name: len(ids) for name, ids in parts.items()},
            {"train": 72, "val": 24},
        )

    def test_both_pools_train_on_every_training_question(self):
        metas = {
            pool: json.loads(
                (self.weights / f"pooled_{pool}" / "meta.json").read_text(
                    encoding="utf-8"
                )
            )
            for pool in ("pool12", "pool14")
        }
        self.assertEqual(metas["pool12"]["n_train"], 72)
        self.assertEqual(metas["pool14"]["n_train"], 72)
        self.assertEqual(
            metas["pool12"]["train_fingerprint"],
            metas["pool14"]["train_fingerprint"],
        )
        self.assertEqual(
            (metas["pool12"]["models"], metas["pool14"]["models"]),
            (list(HISTORICAL), list(ALL_MODELS)),
        )
        self.assertEqual(metas["pool14"]["score"]["policy"], "quality")

    def test_by_dataset_adds_up_to_the_pooled_result(self):
        table = self.table("by_dataset").set_index("dataset")
        self.assertEqual(
            table["n_paired"].to_dict(), {"toy": 10, SECOND: 5, "pooled": 15}
        )
        rows = table[["accuracy_a", "accuracy_b"]]
        self.assertEqual(rows.loc["toy"].tolist(), [0.5, 1.0])
        self.assertEqual(rows.loc[SECOND].tolist(), [1.0, 1.0])
        self.assertAlmostEqual(rows.loc["pooled", "accuracy_a"], 10 / 15)
        self.assertEqual(
            (
                table.loc["pooled", "improved"],
                table.loc["pooled", "regressed"],
            ),
            (5, 0),
        )

    def test_p_value_of_the_paired_difference(self):
        table = self.table("by_dataset").set_index("dataset")
        self.assertAlmostEqual(table.loc["toy", "p_value"], 0.0625)
        self.assertAlmostEqual(table.loc[SECOND, "p_value"], 1.0)
        self.assertAlmostEqual(table.loc["pooled", "p_value"], 0.0625)
        self.assertAlmostEqual(pooled.mcnemar_p(107, 66), 0.002262, places=6)
        self.assertAlmostEqual(pooled.mcnemar_p(0, 0), 1.0)

    def test_selection_counts_every_question(self):
        table = self.table("selection")
        self.assertEqual(sorted(table["pool"].unique()), ["pool12", "pool14"])
        counts = {
            dataset: int(group["selected"].sum())
            for (dataset, _), group in table.groupby(["dataset", "pool"])
        }
        self.assertEqual(counts, {"toy": 10, SECOND: 5, "pooled": 15})

    def test_cost_table_splits_the_pooled_answers(self):
        rows = {
            (row["dataset"], row["pool"]): row
            for _, row in self.table("cost_latency").iterrows()
        }
        self.assertEqual(len(rows), 6)
        for pool in ("pool12", "pool14"):
            split = sum(
                rows[(dataset, pool)]["answers"] for dataset in ("toy", SECOND)
            )
            self.assertEqual(split, rows[("pooled", pool)]["answers"])
        self.assertEqual(rows[("toy", "pool12")]["answers"], 10)
        self.assertEqual(
            rows[("toy", "pool12")]["mean_completion_tokens"], 10.0
        )
        self.assertEqual(
            rows[("toy", "pool14")]["mean_completion_tokens"], 30.0
        )
        self.assertEqual(rows[("toy", "pool14")]["answers_without_time"], 5)

    def test_main_writes_the_tables(self):
        files = sorted(path.name for path in pooled.POOLED_DIR.iterdir())
        self.assertEqual(
            files,
            [
                "by_dataset.csv",
                "cost_latency.csv",
                "decisions.csv",
                "selection.csv",
                "summary.json",
                "utilization.csv",
            ],
        )


if __name__ == "__main__":
    unittest.main()
