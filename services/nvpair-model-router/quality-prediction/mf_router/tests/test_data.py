import tempfile
import unittest
from pathlib import Path

import numpy as np
import pandas as pd

from mf_router.config import ScoreConfig, TrainConfig
from mf_router.core.split import split_ids
from mf_router.data import io, schema
from mf_router.data.embed import CachedEmbedder, embedding_hash
from mf_router.data.legacy import (
    attach_mmlu_gold,
    import_legacy_pickle,
    legacy_models,
    legacy_token_count,
    parse_mmlu_prompt,
    unwrap_prompt,
)
from mf_router.errors import ConfigError, DataError
from mf_router.evaluate import (
    baselines,
    evaluate_policies,
    evaluate_wtp_sweep,
    pool_scores,
)
from mf_router.registry import ModelRegistry
from mf_router.tests.test_api import HashEmbedder
from mf_router.train import train


def registry_dict():
    return {
        "models": [
            {
                "name": "a",
                "price": {"prompt": 0.0, "completion": 0.0},
                "speed": {"prefill_tps": 100.0, "decode_tps": 50.0},
            },
            {
                "name": "b",
                "price": {
                    "prompt": 1e-06,
                    "completion": 2e-06,
                    "request": 0.001,
                },
                "speed": {"prefill_tps": 3000.0, "decode_tps": 85.0},
            },
            {
                "name": "c",
                "price": {"prompt": 1e-05, "completion": 3e-05},
                "speed": {"prefill_tps": 2500.0, "decode_tps": 42.0},
            },
        ]
    }


def synthetic_dataset(n=60):
    prompts = [f"prompt number {i} asks about topic {i % 3}" for i in range(n)]
    queries = pd.DataFrame(
        {
            "sample_id": [f"q{i}" for i in range(n)],
            "dataset": "syn",
            "prompt": prompts,
            "gold": "A",
        }
    )
    rows = []
    for model, skill in (("a", 1), ("b", 2), ("c", 3)):
        for i in range(n):
            if model == "c" and i % 7 == 0:
                continue
            correct = 1.0 if (i % 3) == (skill % 3) or i % 5 == 0 else 0.0
            rows.append(
                {
                    "sample_id": f"q{i}",
                    "model_name": model,
                    "response": "A",
                    "correct": correct,
                    "prompt_tokens": 10,
                    "completion_tokens": 4,
                    "cost_usd": 0.001 if model != "a" else 0.0,
                }
            )
    executions = pd.DataFrame(rows).reindex(columns=schema.EXECUTION_COLUMNS)
    return queries, executions


class TestTables(unittest.TestCase):
    def test_roundtrip_and_matrices(self):
        queries, executions = synthetic_dataset()
        with tempfile.TemporaryDirectory() as tmp:
            io.save_dataset(tmp, "syn", queries, executions)
            loaded_q, loaded_e = io.load_dataset(tmp, "syn")
            self.assertEqual(len(loaded_q), 60)
            self.assertEqual(len(loaded_e), 171)
            performance = io.performance_matrix(
                loaded_q, loaded_e, ["a", "b", "c"]
            )
            self.assertEqual(performance.shape, (60, 3))
            self.assertEqual(np.isnan(performance[:, 2]).sum(), 9)
            self.assertEqual(performance[0, 0], 1.0)
            costs = io.cost_matrix(loaded_q, loaded_e, ["a", "b", "c"])
            self.assertEqual(costs[0, 0], 0.0)
            self.assertTrue(np.isnan(costs[0, 2]))
            averages = io.average_completion_tokens(
                loaded_e, ["a", "b", "c"], loaded_q["sample_id"]
            )
            self.assertEqual(averages, {"a": 4.0, "b": 4.0, "c": 4.0})
            parts = split_ids(loaded_q["sample_id"])
            io.write_split(Path(tmp) / "s.json", parts)
            self.assertEqual(io.read_split(Path(tmp) / "s.json"), parts)
            self.assertEqual(len(io.fingerprint(loaded_q, parts["train"])), 16)

    def test_validation(self):
        queries, executions = synthetic_dataset()
        with self.assertRaises(DataError):
            schema.validate_queries(queries.drop(columns=["prompt"]))
        with self.assertRaises(DataError):
            schema.validate_queries(pd.concat([queries, queries.head(1)]))
        with self.assertRaises(DataError):
            schema.validate_executions(
                pd.concat([executions, executions.head(1)])
            )
        with self.assertRaises(DataError):
            bad = executions.copy()
            bad.loc[0, "correct"] = 0.5
            schema.validate_executions(bad)


class TestLegacyAdapter(unittest.TestCase):
    def test_legacy_frame(self):
        frame = pd.DataFrame(
            {
                "sample_id": ["s1", "s2", "s3"],
                "prompt": [
                    "['Question one']",
                    "['Question two']",
                    "['Question three']",
                ],
                "eval_name": ["mmlu"] * 3,
                "m": [1.0, 0.0, np.nan],
                "m|model_response": ["['A']", "['B']", np.nan],
                "m|total_cost": [0.01, 0.01, np.nan],
                "n": [0.0, 1.0, 1.0],
                "n|model_response": ["['B']", "['A']", "['C']"],
                "gold": ["A", "A", "C"],
            }
        )
        self.assertEqual(legacy_models(frame), ["m", "n"])
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "legacy.pkl"
            frame.to_pickle(path)
            queries, executions = import_legacy_pickle(path, "mmlu")
        self.assertEqual(queries["prompt"].tolist(), frame["prompt"].tolist())
        self.assertEqual(
            queries["model_input"].tolist(),
            ["Question one", "Question two", "Question three"],
        )
        self.assertEqual(queries["gold"].tolist(), ["A", "A", "C"])
        self.assertEqual(queries["subject"].unique().tolist(), ["mmlu"])
        self.assertEqual(len(executions), 5)
        self.assertEqual(
            executions[executions["model_name"] == "m"]["sample_id"].tolist(),
            ["s1", "s2"],
        )
        self.assertEqual(
            executions.columns.tolist(), list(schema.EXECUTION_COLUMNS)
        )
        schema.validate_executions(executions)

    def test_unwrap_and_token_count(self):
        self.assertEqual(unwrap_prompt("['abc']"), "abc")
        self.assertEqual(unwrap_prompt("plain"), "plain")
        self.assertEqual(unwrap_prompt("[not a literal]"), "[not a literal]")
        self.assertEqual(legacy_token_count("", "gpt-3.5-turbo-1106"), 0)
        self.assertEqual(
            legacy_token_count("['A']", "gpt-3.5-turbo-1106"),
            legacy_token_count("['A']", "gpt-3.5-turbo-1106"),
        )


def mmlu_prompt(question, options):
    lines = [f"{letter}) {text}" for letter, text in options.items()]
    return (
        "Please answer with the letter of the correct answer.\n\n"
        + "\n".join([question] + lines)
        + '\nPrint only a single choice from "A" or "B" or "C" or "D" '
        "without explanation. Answer:"
    )


class TestMmluGold(unittest.TestCase):
    QUESTION = (
        "Select the best translation into predicate logic: "
        "No senior graduates without a major."
    )
    SYMBOL_OPTIONS = [
        "(∀x)( ~Sx ⊃ ~Gx)",
        "~(∀x)(Sx ⊃ Gx)",
        "(∀x) ~(Sx ⊃ ~Gx)",
        "(∀x)(Sx ⊃ ~Gx)",
    ]

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        key = pd.DataFrame(
            {
                "question": [self.QUESTION],
                "subject": ["formal_logic"],
                "choices": [np.array(self.SYMBOL_OPTIONS, dtype=object)],
                "answer": [3],
            }
        )
        for split in ("test", "validation", "dev"):
            part = key if split == "test" else key.iloc[:0]
            part.to_parquet(
                Path(self.tmp.name) / f"{split}-00000-of-00001.parquet"
            )
        self.shuffled = {
            "A": self.SYMBOL_OPTIONS[1],
            "B": self.SYMBOL_OPTIONS[0],
            "C": self.SYMBOL_OPTIONS[3],
            "D": self.SYMBOL_OPTIONS[2],
        }
        self.queries = pd.DataFrame(
            {
                "sample_id": ["logic", "dup", "unknown"],
                "dataset": "mmlu",
                "prompt": "",
                "subject": ["formal_logic"] * 3,
                "model_input": [
                    mmlu_prompt(self.QUESTION, self.shuffled),
                    mmlu_prompt(
                        self.QUESTION,
                        {
                            "A": self.SYMBOL_OPTIONS[3],
                            "B": self.SYMBOL_OPTIONS[3],
                            "C": self.SYMBOL_OPTIONS[0],
                            "D": self.SYMBOL_OPTIONS[1],
                        },
                    ),
                    mmlu_prompt("Not in the key?", self.shuffled),
                ],
            }
        )

    def test_parse_prompt(self):
        text = mmlu_prompt("Q?", {"A": "one", "B": "two"})
        self.assertEqual(
            parse_mmlu_prompt(text), ("Q?", {"A": "one", "B": "two"})
        )
        question, options = parse_mmlu_prompt(f"['{text}']")
        self.assertEqual(question, "Q?")
        self.assertEqual(options, {"A": "one", "B": "two"})

    def test_gold_needs_a_unique_match(self):
        graded, unmatched = attach_mmlu_gold(self.queries, self.tmp.name)
        self.assertEqual(graded["gold"].tolist(), ["C", None, None])
        self.assertEqual(unmatched, ["dup", "unknown"])

    def test_existing_gold_is_kept(self):
        self.queries["gold"] = ["B", None, None]
        graded, unmatched = attach_mmlu_gold(self.queries, self.tmp.name)
        self.assertEqual(graded["gold"].tolist(), ["B", None, None])
        self.assertEqual(unmatched, ["dup", "unknown"])


class TestEmbedCache(unittest.TestCase):
    def test_cache_reuses_vectors(self):
        with tempfile.TemporaryDirectory() as tmp:
            cache = Path(tmp) / "c.pkl"
            inner = HashEmbedder(8)
            embedder = CachedEmbedder(inner, cache_path=cache)
            first = embedder.embed(["a", "b", "a"])
            self.assertEqual(first.shape, (3, 8))
            self.assertEqual(embedder.size, 2)
            np.testing.assert_array_equal(first[0], first[2])
            again = CachedEmbedder(inner, cache_path=cache).embed(["b"])
            np.testing.assert_array_equal(again[0], first[1])
            self.assertEqual(
                embedding_hash("x", "m"), embedding_hash("x", "m")
            )
            self.assertNotEqual(
                embedding_hash("x", "m"), embedding_hash("x", "n")
            )
            cache_only = CachedEmbedder(name=inner.name, cache_path=cache)
            cache_only.embed(["a"])
            with self.assertRaises(ValueError):
                cache_only.embed(["missing"])


class TestRegistryAndConfig(unittest.TestCase):
    def test_registry(self):
        import yaml

        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "models.yaml"
            path.write_text(yaml.safe_dump(registry_dict()), encoding="utf-8")
            registry = ModelRegistry.load(path)
            missing = Path(tmp) / "nope.yaml"
        self.assertEqual(registry.names, ["a", "b", "c"])
        self.assertEqual(registry.present(["c", "zz", "a"]), ["a", "c"])
        self.assertEqual(registry.speeds(["b"]), {"b": (3000.0, 85.0)})
        self.assertAlmostEqual(
            registry.get("b").decision_cost(100.0), 2e-06 + 0.001 / 100 + 1e-06
        )
        self.assertAlmostEqual(
            registry.get("b").request_cost(10, 20), 1e-05 + 4e-05 + 0.001
        )
        self.assertTrue(np.isnan(registry.get("b").request_cost(None, 20)))
        with self.assertRaises(ConfigError):
            registry.get("zzz")
        with self.assertRaises(ConfigError):
            ModelRegistry.load(missing)

    def test_train_config(self):
        config = TrainConfig.from_dict(
            {"name": "w", "dataset": "d", "score": {"policy": "quality"}}
        )
        self.assertEqual(config.score.policy, "quality")
        self.assertEqual(config.fractions["train"], 0.7)
        with self.assertRaises(ConfigError):
            TrainConfig.from_dict({"name": "w", "bogus": 1})
        with self.assertRaises(ConfigError):
            ScoreConfig(policy="bogus")
        self.assertEqual(ScoreConfig().params["w_quality"], 0.6)


class TestTrainAndEvaluate(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.queries, self.executions = synthetic_dataset()
        io.save_dataset(
            self.root / "datasets", "syn", self.queries, self.executions
        )
        self.registry = ModelRegistry.load(self._registry_file())

    def tearDown(self):
        self.tmp.cleanup()

    def _registry_file(self):
        import yaml

        path = self.root / "models.yaml"
        path.write_text(yaml.safe_dump(registry_dict()), encoding="utf-8")
        return path

    def test_train_evaluate_route(self):
        config = TrainConfig(
            name="syn_r4",
            dataset="syn",
            rank=4,
            epochs=20,
            registry=str(self.root / "models.yaml"),
            datasets_dir=str(self.root / "datasets"),
            weights_dir=str(self.root / "weights"),
            cache_path=None,
        )
        out = train(config, registry=self.registry, embedder=HashEmbedder(16))
        meta = __import__(
            "mf_router.weights", fromlist=["read_meta"]
        ).read_meta(out)
        self.assertEqual(meta["models"], ["a", "b", "c"])
        self.assertEqual(meta["n_train"], 42)
        self.assertEqual(meta["api_version"], 1)
        self.assertTrue((out / "model.pt").exists())
        parts = io.read_split(
            self.root / "datasets" / "syn" / "splits" / "default.json"
        )
        self.assertEqual(set(parts), {"train", "val", "test"})

        from mf_router.api import load

        predictor = load(out, embedder=HashEmbedder(16))
        results = evaluate_policies(
            predictor,
            self.registry,
            self.queries,
            self.executions,
            parts["val"],
            [ScoreConfig(policy="quality"), ScoreConfig()],
        )
        self.assertEqual(len(results), 2)
        for result in results:
            self.assertTrue(0.0 <= result.accuracy <= 1.0)
            self.assertEqual(sum(result.mix.values()), len(parts["val"]))
        sweep = evaluate_wtp_sweep(
            predictor,
            self.registry,
            self.queries,
            self.executions,
            parts["val"],
            grid=[0.01, 10.0],
        )
        self.assertEqual(len(sweep), 2)
        pool = pool_scores(predictor, self.registry)
        self.assertEqual(pool.cost_score["a"], 1.0)
        self.assertEqual(pool.cost_score["b"], 0.0)
        self.assertAlmostEqual(pool.decision_cost["b"], 0.000253)
        table = baselines(
            self.queries, self.executions, ["a", "b", "c"], parts["val"]
        )
        self.assertEqual(table[-1]["model"], "oracle")
        self.assertGreaterEqual(
            table[-1]["accuracy"], max(row["accuracy"] for row in table[:-1])
        )


if __name__ == "__main__":
    unittest.main()
