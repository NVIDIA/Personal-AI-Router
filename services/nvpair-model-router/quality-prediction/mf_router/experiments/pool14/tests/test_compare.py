"""Tests of the paired 12-model versus 14-model comparison on a small
synthetic dataset whose answers the router can learn exactly."""

import json
import pickle
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import numpy as np
import pandas as pd

from mf_router.data import io
from mf_router.data.embed import embedding_hash
from mf_router.data.schema import EXECUTION_COLUMNS
from mf_router.experiments.pool14 import compare

HISTORICAL = ("h1", "h2")
NEW = ("gemma-4-26b-a4b", "qwen3.6-35b-a3b")
ALL_MODELS = HISTORICAL + NEW
EMBEDDING_MODEL = "all-MiniLM-L6-v2"


def correct(model, kind, number):
    """``h1`` answers every easy question, ``h2`` half of them, the first
    new model the hard ones, the second new model none."""
    if model == NEW[0]:
        return 0.0 if kind == "easy" else 1.0
    if model == "h1":
        return 1.0 if kind == "easy" else 0.0
    if model == "h2":
        return 1.0 if kind == "easy" and number % 4 == 0 else 0.0
    return 0.0


def embedding(kind, number):
    vector = np.zeros(4, np.float32)
    vector[0 if kind == "easy" else 1] = 10.0
    vector[2] = (number % 7) / 7
    vector[3] = 1.0
    return vector


def execution(sample_id, model, kind, number):
    """A historical row for ``h1``/``h2``, a collected row for the new
    models; two validation answers are missing a grade and one answer that
    hit the output cap has no text."""
    new = model in NEW
    failed = (sample_id, model) == ("val-10", NEW[1])
    no_reference = (sample_id, model) == ("val-11", NEW[0])
    capped = (sample_id, model) == ("val-00", NEW[1])
    value = np.nan if no_reference or failed else correct(model, kind, number)
    return {
        "sample_id": sample_id,
        "model_name": model,
        "response": "" if failed or capped else "A",
        "correct": value,
        "prompt_tokens": 5.0,
        "completion_tokens": 50 if new else 10,
        "cost_usd": np.nan if new else 0.001,
        "prefill_tps": None,
        "decode_tps": None,
        "ttft_s": None,
        "e2e_s": (2.0 if model == NEW[0] else 3.0) if new else None,
        "error": "",
        "collected_at": "2026-12-07T00:00:00+00:00",
        "endpoint": None,
        "gen_config": None,
    }


def build_dataset(root):
    queries, executions, cache = [], [], {}
    for split, count in (("train", 36), ("val", 12)):
        for number in range(count):
            kind = "easy" if number % 2 == 0 else "hard"
            sample_id = f"{split}-{number:02d}"
            prompt = f"{kind} question {number}"
            queries.append(
                {
                    "sample_id": sample_id,
                    "dataset": "toy",
                    "prompt": prompt,
                    "model_input": prompt,
                }
            )
            cache[embedding_hash(prompt, EMBEDDING_MODEL)] = embedding(
                kind, number
            )
            executions.extend(
                execution(sample_id, model, kind, number)
                for model in ALL_MODELS
            )
    merged = root / "merged"
    io.save_dataset(
        merged,
        "toy",
        pd.DataFrame(queries),
        pd.DataFrame(executions, columns=list(EXECUTION_COLUMNS)),
    )
    io.write_split(
        merged / "toy" / "splits" / "legacy_70_30.json",
        {
            split: [
                row["sample_id"]
                for row in queries
                if row["sample_id"].startswith(split)
            ]
            for split in ("train", "val")
        },
    )
    cache_path = root / "cache" / "embeddings.pkl"
    cache_path.parent.mkdir(parents=True)
    with cache_path.open("wb") as handle:
        pickle.dump(cache, handle)
    return merged, cache_path


def write_registry(path, models, prices=None):
    lines = ["models:\n"]
    for model in models:
        price = (prices or {}).get(model)
        entry = f"  - name: {model}\n"
        if price:
            entry += f"    price: {{prompt: 0.0, completion: {price}}}\n"
        lines.append(entry)
    path.write_text("".join(lines), encoding="utf-8")
    return path


class CompareTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        tmp = tempfile.TemporaryDirectory(ignore_cleanup_errors=True)
        cls.addClassCleanup(tmp.cleanup)
        root = Path(tmp.name)
        merged, cache_path = build_dataset(root)
        weights = root / "weights"
        prices = {model: 1e-6 for model in HISTORICAL}
        registries = {
            "pool12": write_registry(root / "pool12.yaml", HISTORICAL, prices),
            "pool14": write_registry(root / "pool14.yaml", ALL_MODELS, prices),
        }
        for name, value in (
            ("MERGED_DIR", merged),
            ("WEIGHTS_DIR", weights),
            ("CACHE_PATH", cache_path),
            ("POOLS", registries),
        ):
            patcher = mock.patch.object(compare, name, value)
            patcher.start()
            cls.addClassCleanup(patcher.stop)
        cls.out_dir = {
            pool: compare.train_pool(pool, "toy") for pool in registries
        }

    @classmethod
    def parts(cls):
        return compare.evaluate_dataset("toy")

    def test_both_pools_train_on_the_same_questions(self):
        metas = {
            pool: json.loads(
                (out_dir / "meta.json").read_text(encoding="utf-8")
            )
            for pool, out_dir in self.out_dir.items()
        }
        self.assertEqual(metas["pool12"]["models"], list(HISTORICAL))
        self.assertEqual(metas["pool14"]["models"], list(ALL_MODELS))
        self.assertEqual(
            metas["pool12"]["train_fingerprint"],
            metas["pool14"]["train_fingerprint"],
        )
        self.assertEqual(
            (metas["pool12"]["n_train"], metas["pool12"]["rank"]),
            (36, 64),
        )
        self.assertEqual(metas["pool12"]["score"]["policy"], "quality")

    def test_paired_questions_need_every_grade(self):
        result, _, _, _, missing = self.parts()
        self.assertEqual(
            (result["n_val"], result["n_paired"], result["n_excluded"]),
            (12, 10, 2),
        )
        self.assertEqual(missing["excluded_ids"], ["val-10", "val-11"])
        self.assertEqual(
            missing["per_model"],
            {NEW[0]: 1, NEW[1]: 1, "h1": 0, "h2": 0},
        )

    def test_capped_answer_without_text_keeps_its_grade(self):
        result, decisions, _, _, missing = self.parts()
        self.assertNotIn("val-00", missing["excluded_ids"])
        self.assertIn("val-00", decisions["sample_id"].tolist())
        self.assertEqual(result["n_excluded"], 2)

    def test_counts_match_the_decision_table(self):
        result, decisions, utilization, _, _ = self.parts()
        self.assertEqual(len(decisions), result["n_paired"])
        self.assertEqual(
            result["correct_a"], int(decisions["a_correct"].sum())
        )
        self.assertEqual(
            result["correct_b"], int(decisions["b_correct"].sum())
        )
        self.assertEqual(result["improved"], int(decisions["improved"].sum()))
        self.assertEqual(
            result["regressed"], int(decisions["regressed"].sum())
        )
        self.assertAlmostEqual(
            result["accuracy_b"] - result["accuracy_a"],
            result["diff_pp"] / 100,
        )
        self.assertEqual(
            result["regressed"] - result["improved"],
            result["correct_a"] - result["correct_b"],
        )
        chosen = decisions["b_choice"].value_counts().to_dict()
        self.assertEqual(
            sum(row["selected"] for row in utilization),
            sum(chosen.get(model, 0) for model in NEW),
        )
        gemma = next(row for row in utilization if row["model"] == NEW[0])
        self.assertEqual(gemma["single_accuracy"], 0.5)

    def test_the_new_model_raises_the_paired_accuracy(self):
        result, _, _, _, _ = self.parts()
        self.assertEqual(
            (result["accuracy_a"], result["accuracy_b"], result["diff_pp"]),
            (0.5, 1.0, 50.0),
        )
        self.assertEqual(
            (
                result["improved"],
                result["regressed"],
                result["changed_choices"],
            ),
            (5, 0, 5),
        )
        self.assertEqual((result["oracle_a"], result["oracle_b"]), (0.5, 1.0))
        self.assertEqual(
            (
                result["complementary_questions"],
                result["complementary_routed_right"],
            ),
            (5, 5),
        )

    def test_cost_and_latency_of_the_chosen_answers(self):
        _, _, _, timing, _ = self.parts()
        rows = {row["pool"]: row for row in timing}
        self.assertAlmostEqual(rows["pool12"]["mean_cost_priced_usd"], 0.001)
        self.assertAlmostEqual(rows["pool14"]["mean_cost_priced_usd"], 0.001)
        self.assertEqual(
            (
                rows["pool12"]["priced_answers"],
                rows["pool14"]["priced_answers"],
            ),
            (10, 5),
        )
        self.assertEqual(
            (
                rows["pool12"]["unpriced_share"],
                rows["pool14"]["unpriced_share"],
            ),
            (0.0, 0.5),
        )
        self.assertEqual(rows["pool12"]["answers_without_time"], 10)
        self.assertEqual(rows["pool14"]["answers_without_time"], 5)
        self.assertEqual(rows["pool14"]["mean_completion_tokens"], 30.0)


if __name__ == "__main__":
    unittest.main()
