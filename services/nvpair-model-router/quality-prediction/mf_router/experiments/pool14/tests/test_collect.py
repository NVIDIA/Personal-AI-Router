"""Tests of the pool-14 collector against a stub endpoint on localhost."""

import json
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from unittest import mock

import pandas as pd

from mf_router.experiments.pool14 import collect
from mf_router.experiments.pool14.collect import (
    ModelConfig,
    RecordingClient,
    RunConfig,
)
from mf_router.experiments.pool14.collect import collect as run_collect
from mf_router.experiments.pool14.collect import (
    completed_ids,
    config_id,
    coverage,
    freeze,
    read_records,
    require_frozen,
    summarize,
    write_records,
)
from mf_router.experiments.pool14.grading import GRADER_VERSION
from mf_router.experiments.pool14.keys import GOLD_COLUMNS

CODE = "```python\ndef add(a, b):\n    return a + b\n```"


class Stub(BaseHTTPRequestHandler):
    """Answers ``The answer is B``, or ``CODE`` to code requests; answers
    500 to the prompts in ``Stub.failing``."""

    failing = set()
    served = []

    def log_message(self, *args):
        pass

    def _send(self, status, payload):
        body = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        self._send(200, {"object": "list", "data": [{"id": "stub-model"}]})

    def do_POST(self):
        request = json.loads(
            self.rfile.read(int(self.headers["Content-Length"]))
        )
        prompt = request["messages"][0]["content"]
        Stub.served.append(prompt)
        if prompt in Stub.failing:
            self._send(500, {"error": {"message": "boom"}})
            return
        content = CODE if "CODE" in prompt else "The answer is B"
        self._send(
            200,
            {
                "choices": [
                    {
                        "message": {
                            "content": content,
                            "reasoning_content": "thinking",
                        },
                        "finish_reason": "stop",
                    }
                ],
                "usage": {
                    "prompt_tokens": 5,
                    "completion_tokens": 3,
                    "completion_tokens_details": {"reasoning_tokens": 2},
                },
            },
        )


def silent(*args):
    pass


def write_dataset(root, name, inputs, gold_rows, split):
    directory = root / name
    (directory / "splits").mkdir(parents=True)
    queries = pd.DataFrame(
        {
            "sample_id": list(inputs),
            "prompt": [repr([text]) for text in inputs.values()],
            "model_input": list(inputs.values()),
        }
    )
    queries.to_parquet(directory / "queries.parquet")
    pd.DataFrame({"sample_id": [], "model_name": []}).to_parquet(
        directory / "executions.parquet"
    )
    (directory / "splits" / "legacy_70_30.json").write_text(json.dumps(split))
    (root / "gold").mkdir(exist_ok=True)
    pd.DataFrame(gold_rows, columns=GOLD_COLUMNS).to_parquet(
        root / "gold" / f"{name}.parquet"
    )


class CollectTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = ThreadingHTTPServer(("127.0.0.1", 0), Stub)
        threading.Thread(target=cls.server.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def setUp(self):
        tmp = tempfile.TemporaryDirectory(ignore_cleanup_errors=True)
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        write_dataset(
            root,
            "mmlu",
            {"q1": "Question one", "q2": "Question two (FAIL)", "q3": "Three"},
            [
                ("q1", "B", "ok", "", "", ""),
                ("q2", "B", "ok", "", "", ""),
                ("q3", "C", "ok", "", "", ""),
            ],
            {"train": ["q1", "q2"], "val": ["q3"]},
        )
        write_dataset(
            root,
            "mbpp",
            {"m1": "CODE: add two numbers"},
            [("m1", "", "ok", "", '["assert add(1, 2) == 3"]', "[]")],
            {"train": ["m1"], "val": []},
        )
        Stub.failing, Stub.served = {"Question two (FAIL)"}, []
        self.out = root / "out"
        self.ids = {"mmlu": ["q1", "q2", "q3"]}
        port = self.server.server_address[1]
        self.model = ModelConfig(
            "stub",
            f"http://127.0.0.1:{port}/v1",
            "stub-model",
            "stub deployment",
            {"default": {"max_tokens": 16, "temperature": 0.0}},
        )
        self.run_config = RunConfig({"stub": self.model}, 2, 30.0, 0)
        for name, value in (
            ("HISTORICAL_DIR", root),
            ("GOLD_DIR", root / "gold"),
            ("PILOT_DIR", root / "pilot"),
        ):
            patcher = mock.patch.object(collect, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)

    def records(self, dataset="mmlu"):
        path = self.out / dataset / "stub.jsonl"
        return {r["sample_id"]: r for r in read_records(path)}

    def test_records_and_grades(self):
        failed = run_collect(
            "stub", self.ids, self.run_config, self.out, log=silent
        )
        self.assertEqual(failed, 1)
        records = self.records()
        self.assertEqual(len(records), 3)
        good = records["q1"]
        self.assertEqual(
            (good["correct"], good["grade_reason"]), (1.0, "letter")
        )
        self.assertEqual(
            (good["finish_reason"], good["reasoning"]), ("stop", "thinking")
        )
        self.assertEqual(good["reasoning_tokens"], 2)
        self.assertEqual(good["config_id"], config_id(self.model))
        self.assertEqual(good["grader_version"], GRADER_VERSION)
        self.assertEqual(
            good["gen_config"], {"max_tokens": 16, "temperature": 0.0}
        )
        self.assertEqual(records["q3"]["correct"], 0.0)
        bad = records["q2"]
        self.assertTrue(bad["error"].startswith("HTTP 500"))
        self.assertEqual(bad["grade_reason"], "request_error")
        self.assertIsNone(bad["correct"])
        self.assertEqual(
            completed_ids(list(records.values()), config_id(self.model)),
            {"q1", "q3"},
        )

    def test_rerun_requests_only_the_failures(self):
        run_collect("stub", self.ids, self.run_config, self.out, log=silent)
        Stub.served.clear()
        Stub.failing = set()
        self.assertEqual(
            run_collect(
                "stub", self.ids, self.run_config, self.out, log=silent
            ),
            0,
        )
        self.assertEqual(Stub.served, ["Question two (FAIL)"])
        self.assertEqual(len(self.records()), 3)
        self.assertEqual(
            completed_ids(
                list(self.records().values()), config_id(self.model)
            ),
            {"q1", "q2", "q3"},
        )

    def test_interrupted_append_is_dropped_on_resume(self):
        Stub.failing = set()
        run_collect("stub", self.ids, self.run_config, self.out, log=silent)
        path = self.out / "mmlu" / "stub.jsonl"
        with path.open("a", encoding="utf-8") as handle:
            handle.write('{"sample_id": "q9", "respo')
        Stub.served.clear()
        self.assertEqual(
            run_collect(
                "stub", self.ids, self.run_config, self.out, log=silent
            ),
            0,
        )
        self.assertEqual(Stub.served, [])
        self.assertEqual(set(self.records()), {"q1", "q2", "q3"})

    def test_pending_grades_are_finished_on_a_rerun(self):
        ids = {"mbpp": ["m1"]}
        run_collect("stub", ids, self.run_config, self.out, log=silent)
        path = self.out / "mbpp" / "stub.jsonl"
        records = read_records(path)
        records[0].update(correct=None, grade_reason="pending")
        write_records(path, records)
        Stub.served.clear()
        self.assertEqual(
            run_collect("stub", ids, self.run_config, self.out, log=silent),
            0,
        )
        self.assertEqual(Stub.served, [])
        record = self.records("mbpp")["m1"]
        self.assertEqual(
            (record["correct"], record["grade_reason"]), (1.0, "pass")
        )

    def test_changed_configuration_rerequests_everything(self):
        run_collect("stub", self.ids, self.run_config, self.out, log=silent)
        Stub.served.clear()
        Stub.failing = set()
        model = ModelConfig(
            "stub",
            self.model.endpoint,
            "stub-model",
            "stub deployment",
            {"default": {"max_tokens": 32, "temperature": 0.0}},
        )
        run_collect(
            "stub",
            self.ids,
            RunConfig({"stub": model}, 2, 30.0, 0),
            self.out,
            log=silent,
        )
        self.assertEqual(len(Stub.served), 3)

    def test_mbpp_is_graded_after_the_requests(self):
        failed = run_collect(
            "stub", {"mbpp": ["m1"]}, self.run_config, self.out, log=silent
        )
        self.assertEqual(failed, 0)
        record = self.records("mbpp")["m1"]
        self.assertEqual(
            (record["correct"], record["grade_reason"]), (1.0, "pass")
        )

    def test_coverage_per_split(self):
        run_collect("stub", self.ids, self.run_config, self.out, log=silent)
        rows = coverage(
            "stub", self.run_config, self.out, datasets=["mmlu"]
        ).set_index("split")
        self.assertEqual(rows.loc["train", "expected"], 2)
        self.assertEqual(rows.loc["train", "answered"], 1)
        self.assertEqual(rows.loc["val", "answered"], 1)
        self.assertEqual(rows.loc["train", "unknown_ids"], 0)
        self.assertEqual(rows.loc["train", "duplicate_ids"], 0)
        self.assertEqual(rows.loc["train", "failed_attempts"], 1)


class ConfigTests(unittest.TestCase):
    MODEL = ModelConfig(
        "stub", "http://x/v1", "m", "dep", {"default": {"max_tokens": 8}}
    )

    def test_config_id_follows_the_generation_parameters(self):
        same = ModelConfig(
            "stub",
            "http://other/v1",
            "m",
            "dep",
            {"default": {"max_tokens": 8}},
        )
        longer = ModelConfig(
            "stub", "http://x/v1", "m", "dep", {"default": {"max_tokens": 16}}
        )
        self.assertEqual(len(config_id(self.MODEL)), 12)
        self.assertEqual(config_id(self.MODEL), config_id(same))
        self.assertNotEqual(config_id(self.MODEL), config_id(longer))

    def test_freeze_guards_the_full_collection(self):
        run_config = RunConfig({"stub": self.MODEL}, 1, 1.0, 0)
        changed = RunConfig(
            {
                "stub": ModelConfig(
                    "stub",
                    "http://x/v1",
                    "m",
                    "dep",
                    {"default": {"max_tokens": 16}},
                )
            },
            1,
            1.0,
            0,
        )
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "frozen_config.json"
            with mock.patch.object(collect, "FROZEN_CONFIG", path):
                with self.assertRaises(RuntimeError):
                    require_frozen(self.MODEL)
                freeze("stub", run_config)
                self.assertEqual(
                    require_frozen(self.MODEL)["config_id"],
                    config_id(self.MODEL),
                )
                with self.assertRaises(RuntimeError):
                    require_frozen(changed.models["stub"])
                freeze("stub", changed)
                self.assertEqual(
                    require_frozen(changed.models["stub"])["config_id"],
                    config_id(changed.models["stub"]),
                )

    def test_recording_client_keeps_finish_reason_and_reasoning(self):
        client = RecordingClient("http://127.0.0.1:9/v1", "m", retries=0)
        answer = {
            "choices": [
                {
                    "message": {"content": "", "reasoning": "long thought"},
                    "finish_reason": "length",
                }
            ]
        }
        completion = client._parse(answer, 1.0)
        self.assertEqual(
            (completion.text, completion.reasoning, completion.finish_reason),
            ("", "long thought", "length"),
        )


class SummarizeTests(unittest.TestCase):
    def test_counts(self):
        frame = pd.DataFrame(
            [
                {
                    "dataset": "mmlu",
                    "error": "",
                    "finish_reason": "length",
                    "correct": 1.0,
                    "completion_tokens": 8.0,
                    "e2e_s": 2.0,
                },
                {
                    "dataset": "mmlu",
                    "error": "",
                    "finish_reason": "stop",
                    "correct": 0.0,
                    "completion_tokens": 4.0,
                    "e2e_s": 1.0,
                },
                {
                    "dataset": "mmlu",
                    "error": "",
                    "finish_reason": "stop",
                    "correct": None,
                    "completion_tokens": 4.0,
                    "e2e_s": 1.0,
                },
                {
                    "dataset": "mmlu",
                    "error": "HTTP 500",
                    "finish_reason": None,
                    "correct": None,
                    "completion_tokens": None,
                    "e2e_s": 9.0,
                },
            ]
        )
        row = summarize(frame).iloc[0]
        self.assertEqual(
            (row["answered"], row["truncated"], row["graded"]), (3, 1, 2)
        )
        self.assertEqual(row["accuracy"], 0.5)


if __name__ == "__main__":
    unittest.main()
