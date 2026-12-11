import json
import tempfile
import threading
import unittest
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import numpy as np
import pandas as pd

from mf_router.errors import DataError
from mf_router.llm.client import OpenAICompatibleClient
from mf_router.llm.collect import collect, grade_executions
from mf_router.llm.graders import (
    ExactMatchGrader,
    FinalNumberGrader,
    LetterGrader,
    PythonExecGrader,
    make_grader,
)
from mf_router.llm.speed import measure_speed
from mf_router.registry import ModelSpec
from mf_router.serving import create_server
from mf_router.tests.test_api import HashEmbedder, make_predictor

ANSWER = {
    "choices": [{"message": {"content": "The answer is B"}}],
    "usage": {
        "prompt_tokens": 12,
        "completion_tokens": 7,
        "completion_tokens_details": {"reasoning_tokens": 3},
    },
    "metrics": {
        "prefill": {"tokens": 12},
        "decode": {"tokens": 7},
        "request_latency": {
            "start_to_first_token_ms": 40.0,
            "first_token_to_done_ms": 200.0,
        },
    },
}


class _Fake(BaseHTTPRequestHandler):
    status = 200
    fail_times = 0
    calls = []

    def log_message(self, format, *args):
        pass

    def do_POST(self):
        size = int(self.headers.get("Content-Length", "0"))
        _Fake.calls.append(json.loads(self.rfile.read(size)))
        if _Fake.fail_times > 0:
            _Fake.fail_times -= 1
            self.send_response(503)
            self.end_headers()
            return
        status = _Fake.status
        payload = ANSWER if status == 200 else {"error": "nope"}
        encoded = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(encoded)))
        self.end_headers()
        self.wfile.write(encoded)


class _Server:
    def __init__(self):
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), _Fake)
        self.url = f"http://127.0.0.1:{self.server.server_address[1]}"
        self.thread = threading.Thread(
            target=self.server.serve_forever, daemon=True
        )
        self.thread.start()

    def close(self):
        self.server.shutdown()
        self.server.server_close()


class TestClient(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        _Fake.calls = []
        cls.server = _Server()

    @classmethod
    def tearDownClass(cls):
        cls.server.close()

    def client(self, **kwargs):
        return OpenAICompatibleClient(
            self.server.url, "m", retries=1, backoff=0.0, **kwargs
        )

    def test_parses_usage_and_speed(self):
        completion = self.client().complete(
            "hi", max_tokens=5, reasoning_effort="low"
        )
        self.assertEqual(completion.error, "")
        self.assertEqual(completion.text, "The answer is B")
        self.assertEqual(
            (
                completion.prompt_tokens,
                completion.completion_tokens,
                completion.reasoning_tokens,
            ),
            (12, 7, 3),
        )
        self.assertAlmostEqual(completion.prefill_tps, 12 / 0.04)
        self.assertAlmostEqual(completion.decode_tps, 7 / 0.2)
        self.assertAlmostEqual(completion.ttft_s, 0.04)
        self.assertGreaterEqual(completion.e2e_s, 0.0)
        body = _Fake.calls[-1]
        self.assertEqual(body["messages"], [{"role": "user", "content": "hi"}])
        self.assertEqual(body["reasoning_effort"], "low")
        self.assertEqual(body["max_tokens"], 5)

    def test_retries_then_succeeds(self):
        _Fake.fail_times = 1
        before = len(_Fake.calls)
        completion = self.client().complete("hi")
        self.assertEqual(completion.error, "")
        self.assertEqual(len(_Fake.calls) - before, 2)

    def test_client_error_is_not_retried(self):
        _Fake.status = 400
        before = len(_Fake.calls)
        try:
            completion = self.client().complete("hi")
        finally:
            _Fake.status = 200
        self.assertIn("HTTP 400", completion.error)
        self.assertEqual(len(_Fake.calls) - before, 1)

    def test_persistent_failure_returns_error(self):
        _Fake.fail_times = 5
        completion = self.client().complete("hi")
        _Fake.fail_times = 0
        self.assertIn("HTTP 503", completion.error)
        self.assertEqual(completion.text, "")

    def test_from_spec(self):
        spec = ModelSpec(
            "m", endpoint_url=self.server.url, endpoint_model="other"
        )
        client = OpenAICompatibleClient.from_spec(spec)
        self.assertEqual(client.model, "other")
        self.assertEqual(client.complete("x").error, "")
        with self.assertRaises(ValueError):
            OpenAICompatibleClient.from_spec(ModelSpec("m"))


class TestGraders(unittest.TestCase):
    def test_letter(self):
        grader = LetterGrader()
        self.assertEqual(grader.grade("I think B", {"gold": "B"}), 1.0)
        self.assertEqual(grader.grade("I think B", {"gold": "A"}), 0.0)
        self.assertTrue(
            np.isnan(grader.grade("no letter here", {"gold": "A"}))
        )
        self.assertTrue(np.isnan(grader.grade("B", {"gold": None})))
        self.assertEqual(grader.requires, ("gold",))
        self.assertEqual(grader.grade("['\\nB']", {"gold": "B"}), 1.0)
        self.assertEqual(grader.grade("['C)']", {"gold": "B"}), 0.0)
        self.assertEqual(make_grader("python").requires, ("tests",))

    def test_number(self):
        grader = FinalNumberGrader()
        self.assertEqual(grader.grade("#### 42", {"gold": "42"}), 1.0)
        self.assertEqual(
            grader.grade("The answer is 1,234.", {"gold": "1234"}), 1.0
        )
        self.assertEqual(grader.grade("#### 42", {"gold": "43"}), 0.0)
        self.assertTrue(np.isnan(grader.grade("", {"gold": "1"})))

    def test_exact_and_python(self):
        self.assertEqual(
            ExactMatchGrader().grade(" Paris ", {"gold": "paris"}), 1.0
        )
        self.assertEqual(
            PythonExecGrader().grade("x = 1", {"tests": '["x == 1"]'}), 1.0
        )
        self.assertEqual(
            PythonExecGrader().grade("x = 2", {"tests": ["x == 1"]}), 0.0
        )
        slow = PythonExecGrader(timeout=0.5)
        self.assertEqual(
            slow.grade("import time; time.sleep(5)", {"tests": ["True"]}), 0.0
        )
        self.assertTrue(np.isnan(PythonExecGrader().grade("1", {"gold": "1"})))
        with self.assertRaises(ValueError):
            make_grader("nope")


class TestCollect(unittest.TestCase):
    def setUp(self):
        _Fake.calls = []
        _Fake.fail_times = 0
        _Fake.status = 200
        self.server = _Server()
        self.spec = ModelSpec(
            "m",
            price_prompt=1e-06,
            price_completion=2e-06,
            price_request=0.001,
        )
        self.client = OpenAICompatibleClient(
            self.server.url, "m", retries=1, backoff=0.0
        )
        self.queries = pd.DataFrame(
            {
                "sample_id": ["a", "b", "c"],
                "dataset": "d",
                "prompt": "['p a']",
                "model_input": ["p a", "p b", "p c"],
                "gold": ["B", "A", "B"],
            }
        )

    def tearDown(self):
        self.server.close()

    def test_collect_cli_merge_upserts(self):
        import yaml

        from mf_router.data import io, schema

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            old = pd.DataFrame(
                [
                    {
                        "sample_id": s,
                        "model_name": m,
                        "response": "old",
                        "correct": 0.0,
                    }
                    for s, m in (("a", "m"), ("b", "m"), ("a", "x"))
                ]
            ).reindex(columns=schema.EXECUTION_COLUMNS)
            io.save_dataset(root, "d", self.queries, old)
            (root / "models.yaml").write_text(
                yaml.safe_dump(
                    {
                        "models": [
                            {
                                "name": "m",
                                "endpoint": {"url": self.server.url},
                            }
                        ]
                    }
                ),
                encoding="utf-8",
            )
            import mf_router.cli as cli

            cli.main(
                [
                    "collect",
                    "--dataset",
                    "d",
                    "--model",
                    "m",
                    "--grader",
                    "letter",
                    "--merge",
                    "--datasets-dir",
                    str(root),
                    "--registry",
                    str(root / "models.yaml"),
                ]
            )
            _, merged = io.load_dataset(root, "d")
            self.assertEqual(len(merged), 4)
            self.assertEqual(
                merged[merged["model_name"] == "x"]["response"].tolist(),
                ["old"],
            )
            fresh = merged[merged["model_name"] == "m"]
            self.assertEqual(sorted(fresh["sample_id"]), ["a", "b", "c"])
            self.assertEqual(fresh["correct"].tolist(), [1.0, 0.0, 1.0])
            manifest = json.loads((root / "manifest.json").read_text("utf-8"))
            self.assertEqual(manifest["d"]["n_executions"], 4)
            self.assertEqual(manifest["d"]["models"], ["m", "x"])

    def test_collect_grades_costs_and_resumes(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "exec.parquet"
            _Fake.fail_times = 1
            table = collect(
                self.queries,
                self.spec,
                self.client,
                grader=LetterGrader(),
                gen_config={"max_tokens": 8},
                out_path=out,
                workers=2,
            )
            self.assertEqual(len(table), 3)
            self.assertEqual(table["correct"].tolist(), [1.0, 0.0, 1.0])
            self.assertEqual(int((table["error"] != "").sum()), 0)
            self.assertAlmostEqual(
                table["cost_usd"][0], 12e-06 + 7 * 2e-06 + 0.001
            )
            self.assertEqual(
                json.loads(table["gen_config"][0]), {"max_tokens": 8}
            )
            self.assertEqual(table["model_name"].unique().tolist(), ["m"])
            self.assertTrue((out).exists())
            _Fake.calls = []
            again = collect(
                self.queries,
                self.spec,
                self.client,
                grader=LetterGrader(),
                out_path=out,
            )
            self.assertEqual(len(again), 3)
            self.assertEqual(len(_Fake.calls), 0)
            self.assertEqual(
                sorted(table["correct"].tolist()), [0.0, 1.0, 1.0]
            )

    def test_collect_without_grader_and_errors(self):
        _Fake.status = 500
        try:
            table = collect(self.queries, self.spec, self.client)
        finally:
            _Fake.status = 200
        self.assertTrue((table["error"] != "").all())
        self.assertTrue(table["correct"].isna().all())
        graded = grade_executions(self.queries, table, LetterGrader())
        self.assertTrue(graded["correct"].isna().all())

    def test_collect_fails_fast_without_gold(self):
        queries = self.queries.drop(columns=["gold"])
        with self.assertRaisesRegex(DataError, "gold"):
            collect(queries, self.spec, self.client, grader=LetterGrader())
        self.assertEqual(len(_Fake.calls), 0)
        table = collect(self.queries, self.spec, self.client)
        with self.assertRaisesRegex(DataError, "gold"):
            grade_executions(queries, table, LetterGrader())

    def test_measure_speed(self):
        result = measure_speed(self.client, ["a", "b"], max_tokens=4)
        self.assertAlmostEqual(result["prefill_tps"], 12 / 0.04)
        self.assertEqual(result["n"], 2)


class TestServing(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = create_server(make_predictor(), port=0)
        cls.thread = threading.Thread(
            target=cls.server.serve_forever, daemon=True
        )
        cls.thread.start()
        cls.url = f"http://127.0.0.1:{cls.server.server_address[1]}"

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def get(self, path):
        with urllib.request.urlopen(self.url + path, timeout=5) as response:
            return json.loads(response.read().decode("utf-8"))

    def post(self, path, body):
        data = json.dumps(body).encode("utf-8")
        request = urllib.request.Request(
            self.url + path,
            data=data,
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        try:
            with urllib.request.urlopen(request, timeout=5) as response:
                return response.status, json.loads(
                    response.read().decode("utf-8")
                )
        except urllib.error.HTTPError as error:
            return error.code, json.loads(error.read().decode("utf-8"))

    def test_health_and_quality(self):
        health = self.get("/health")
        self.assertEqual(health["status"], "ok")
        self.assertEqual(health["models"], ["a", "b"])
        status, body = self.post("/v1/quality", {"queries": ["q1", "q2"]})
        self.assertEqual(status, 200)
        self.assertEqual(body["models"], ["a", "b"])
        self.assertEqual(len(body["scores"]), 2)
        self.assertEqual(len(body["scores"][0]), 2)
        status, body = self.post(
            "/v1/quality", {"queries": ["q1"], "candidates": ["b"]}
        )
        self.assertEqual((status, body["models"]), (200, ["b"]))

    def test_errors(self):
        self.assertEqual(
            self.post(
                "/v1/quality", {"queries": ["q"], "candidates": ["zzz"]}
            )[0],
            422,
        )
        self.assertEqual(self.post("/v1/quality", {"queries": "q"})[0], 400)
        self.assertEqual(self.post("/v1/quality", {})[0], 400)
        self.assertEqual(self.post("/nope", {})[0], 404)
        self.assertEqual(
            self.post(
                "/v1/quality",
                {
                    "queries": ["q"],
                    "candidates": ["zzz"],
                    "on_unknown": "skip",
                },
            )[0],
            422,
        )


class TestCli(unittest.TestCase):
    def test_train_overrides(self):
        from mf_router.cli import _parse_overrides, apply_overrides
        from mf_router.config import TrainConfig

        config = apply_overrides(
            TrainConfig(name="w", dataset="d"),
            _parse_overrides(
                ["rank=8", "name=w8", 'score={"policy": "quality"}']
            ),
        )
        self.assertEqual(
            (config.rank, config.name, config.score.policy),
            (8, "w8", "quality"),
        )
        self.assertEqual(config.score.w_quality, 0.6)
        self.assertIs(apply_overrides(config, {}), config)

    def test_route_command(self):
        from mf_router.weights import save_weights

        predictor = make_predictor(("a", "b"))
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            save_weights(
                root / "w",
                predictor._model,
                predictor.meta | {"score": {"policy": "quality"}},
            )
            (root / "prompts.txt").write_text(
                "first\n\nsecond\n", encoding="utf-8"
            )
            registry = (
                "models:\n"
                "  - name: a\n    speed: {prefill_tps: 1, decode_tps: 1}\n"
                "  - name: b\n    speed: {prefill_tps: 2, decode_tps: 2}\n"
            )
            (root / "models.yaml").write_text(registry, encoding="utf-8")
            import mf_router.cli as cli

            original = cli.load_predictor
            cli.load_predictor = lambda args: __import__(
                "mf_router.api", fromlist=["QualityPredictor"]
            ).QualityPredictor(
                predictor._model, predictor.meta, HashEmbedder(16)
            )
            try:
                cli.main(
                    [
                        "route",
                        "--weights",
                        str(root / "w"),
                        "--input",
                        str(root / "prompts.txt"),
                        "--datasets-dir",
                        str(root),
                        "--policy",
                        "quality",
                    ]
                )
            finally:
                cli.load_predictor = original
            out = root / "prompts_decisions.csv"
            self.assertTrue(out.exists())
            frame = pd.read_csv(out)
            self.assertEqual(frame["prompt"].tolist(), ["first", "second"])
            self.assertEqual(len(frame), 2)
            self.assertTrue(set(frame["model"]) <= {"a", "b"})


if __name__ == "__main__":
    unittest.main()
