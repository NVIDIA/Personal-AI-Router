"""Step 二 of the plan: collect and grade the answers of the two new models.

Every request appends one record to ``data/collect/<dataset>/<model>.jsonl``.
A run skips the questions that already have a successful record under the
same frozen configuration, so it resumes where it stopped and re-requests
only the failures.
"""

import hashlib
import json
import math
import threading
import time
import urllib.request
from concurrent.futures import ThreadPoolExecutor, as_completed
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path

import pandas as pd
import yaml

from ...data import io
from ...llm.client import OpenAICompatibleClient
from .config import (
    DATA_DIR,
    DATASETS,
    HERE,
    HISTORICAL_DIR,
    PILOT_PER_DATASET,
    RESULTS_DIR,
    SPLIT,
)
from .grading import GRADER_VERSION, Gold
from .inputs import send_text
from .verify import GOLD_DIR

COLLECT_DIR = DATA_DIR / "collect"
RUN_CONFIG = HERE / "configs" / "run.yaml"
FROZEN_CONFIG = RESULTS_DIR / "frozen_config.json"
PILOT_DIR = RESULTS_DIR / "pilot"
DEFAULT_GENERATION = "default"
PENDING = "pending"
REQUEST_ERROR = "request_error"


@dataclass(frozen=True)
class ModelConfig:
    name: str
    endpoint: str
    api_model: str
    deployment: str
    generation: dict

    def generation_for(self, dataset):
        """Generation parameters of a request for ``dataset``."""
        return dict(
            self.generation.get(dataset, self.generation[DEFAULT_GENERATION])
        )

    def identity(self):
        """Everything that can change an answer."""
        return {
            "api_model": self.api_model,
            "deployment": self.deployment,
            "generation": self.generation,
        }


@dataclass(frozen=True)
class RunConfig:
    models: dict
    workers: int
    timeout_s: float
    retries: int


def load_run_config(path=RUN_CONFIG):
    data = yaml.safe_load(Path(path).read_text(encoding="utf-8"))
    if data["grader_version"] != GRADER_VERSION:
        raise RuntimeError(
            f"{path}: grader version {data['grader_version']} is not the "
            f"frozen grader {GRADER_VERSION}"
        )
    models = {
        name: ModelConfig(
            name=name,
            endpoint=entry["endpoint"],
            api_model=entry["api_model"],
            deployment=entry["deployment"],
            generation=entry["generation"],
        )
        for name, entry in data["models"].items()
    }
    return RunConfig(
        models=models,
        workers=int(data["workers"]),
        timeout_s=float(data["timeout_s"]),
        retries=int(data["retries"]),
    )


def config_id(model):
    """Fingerprint of everything that can change the answers of ``model``."""
    payload = {"grader_version": GRADER_VERSION, **model.identity()}
    digest = hashlib.sha256(
        json.dumps(payload, sort_keys=True).encode("utf-8")
    ).hexdigest()
    return digest[:12]


def bypass_proxies():
    """LAN endpoints are unreachable through the machine's HTTP proxy."""
    urllib.request.install_opener(
        urllib.request.build_opener(urllib.request.ProxyHandler({}))
    )


class RecordingClient(OpenAICompatibleClient):
    """``OpenAICompatibleClient`` that also keeps the finish reason and the
    reasoning text of an answer."""

    def _parse(self, answer, elapsed):
        completion = super()._parse(answer, elapsed)
        choice = answer["choices"][0]
        message = choice.get("message") or {}
        completion.finish_reason = choice.get("finish_reason")
        completion.reasoning = (
            message.get("reasoning_content") or message.get("reasoning") or ""
        )
        return completion


def server_model_id(endpoint):
    """Model id the server reports (``GET /v1/models``)."""
    bypass_proxies()
    with urllib.request.urlopen(
        endpoint.rstrip("/") + "/models", timeout=30
    ) as response:
        answer = json.loads(response.read().decode("utf-8"))
    return answer["data"][0]["id"]


def read_records(path):
    if not Path(path).exists():
        return []
    lines = Path(path).read_text(encoding="utf-8").splitlines()
    return [json.loads(line) for line in lines if line.strip()]


def _drop_partial_line(path):
    """An interrupted append can leave an unfinished last line; remove it
    before the file is read or appended to."""
    if not path.exists():
        return
    lines = path.read_text(encoding="utf-8").splitlines()
    removed = 0
    while lines:
        try:
            json.loads(lines[-1])
            break
        except json.JSONDecodeError:
            lines.pop()
            removed += 1
    if removed:
        path.write_text(
            "".join(line + "\n" for line in lines), encoding="utf-8"
        )


def write_records(path, records):
    Path(path).parent.mkdir(parents=True, exist_ok=True)
    text = "".join(
        json.dumps(record, ensure_ascii=False) + "\n" for record in records
    )
    Path(path).write_text(text, encoding="utf-8")


def completed_ids(records, fingerprint):
    """Sample ids with a successful record under configuration
    ``fingerprint``."""
    return {
        record["sample_id"]
        for record in records
        if record["config_id"] == fingerprint and not record["error"]
    }


def _now():
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


def _store(value):
    """Grade as stored in JSON: missing reference answers become null."""
    return None if math.isnan(value) else value


def _graded(record, value, reason):
    record["correct"] = _store(value)
    record["grade_reason"] = reason


def request_one(client, model, dataset, row, gold, fingerprint):
    """One request and its record."""
    text = send_text(dataset, row.prompt, row.model_input)
    generation = model.generation_for(dataset)
    completion = client.complete(text, **generation)
    record = {
        "dataset": dataset,
        "sample_id": str(row.sample_id),
        "model_name": model.name,
        "config_id": fingerprint,
        "grader_version": GRADER_VERSION,
        "input_sha256": hashlib.sha256(text.encode("utf-8")).hexdigest(),
        "endpoint": client.base_url,
        "gen_config": generation,
        "collected_at": _now(),
        "response": "",
        "reasoning": "",
        "correct": None,
        "grade_reason": "",
        "finish_reason": None,
        "prompt_tokens": completion.prompt_tokens,
        "completion_tokens": completion.completion_tokens,
        "reasoning_tokens": completion.reasoning_tokens,
        "ttft_s": completion.ttft_s,
        "e2e_s": completion.e2e_s,
        "prefill_tps": completion.prefill_tps,
        "decode_tps": completion.decode_tps,
        "error": completion.error,
    }
    if completion.error:
        record["grade_reason"] = REQUEST_ERROR
        return record
    record.update(
        response=completion.text,
        reasoning=completion.reasoning,
        finish_reason=completion.finish_reason,
    )
    if dataset == "mbpp":
        record["grade_reason"] = PENDING
        return record
    value, reason = gold.grade_reasoned(
        row.sample_id, dataset, completion.text
    )
    _graded(record, value, reason)
    return record


def grade_pending(dataset, model, gold, out_dir=COLLECT_DIR):
    """Grade the answers still waiting for one.  MBPP code runs one answer
    at a time so a timeout is the answer's own running time."""
    path = Path(out_dir) / dataset / f"{model}.jsonl"
    records = read_records(path)
    changed = False
    for record in records:
        if record["error"] or record["grade_reason"] != PENDING:
            continue
        value, reason = gold.grade_reasoned(
            record["sample_id"], dataset, record["response"]
        )
        _graded(record, value, reason)
        changed = True
    if changed:
        write_records(path, records)


def collect(
    model_name,
    sample_ids,
    run_config=None,
    out_dir=COLLECT_DIR,
    log=print,
):
    """Answer ``sample_ids`` (per dataset) with ``model_name``; returns the
    number of questions left without a successful answer."""
    run_config = run_config or load_run_config()
    model = run_config.models[model_name]
    fingerprint = config_id(model)
    client = RecordingClient(
        model.endpoint,
        model.api_model,
        name=model.name,
        timeout=run_config.timeout_s,
        retries=run_config.retries,
    )
    bypass_proxies()
    failed = 0
    for dataset, ids in sample_ids.items():
        failed += _collect_dataset(
            dataset, ids, model, client, fingerprint, run_config, out_dir, log
        )
    return failed


def _collect_dataset(
    dataset, ids, model, client, fingerprint, run_config, out_dir, log
):
    queries, _ = io.load_dataset(HISTORICAL_DIR, dataset, validate=False)
    rows = {
        str(row.sample_id): row
        for row in io.select_rows(queries, ids).itertuples(index=False)
    }
    gold = Gold(io.read_table(GOLD_DIR / f"{dataset}.parquet"))
    path = Path(out_dir) / dataset / f"{model.name}.jsonl"
    _drop_partial_line(path)
    done = completed_ids(read_records(path), fingerprint)
    todo = [sample_id for sample_id in ids if sample_id not in done]
    log(f"{dataset}: {len(ids) - len(todo)} done, {len(todo)} to request")
    if todo:
        _request_all(
            dataset,
            todo,
            rows,
            model,
            client,
            gold,
            fingerprint,
            path,
            run_config.workers,
            log,
        )
    grade_pending(dataset, model.name, gold, out_dir)
    done = completed_ids(read_records(path), fingerprint)
    return sum(1 for sample_id in ids if sample_id not in done)


def _request_all(
    dataset, todo, rows, model, client, gold, fingerprint, path, workers, log
):
    """Request ``todo`` and append every record to ``path``."""
    path.parent.mkdir(parents=True, exist_ok=True)
    lock = threading.Lock()
    started = time.time()
    failed = 0

    def run(sample_id):
        return request_one(
            client, model, dataset, rows[sample_id], gold, fingerprint
        )

    with ThreadPoolExecutor(workers) as pool:
        tasks = [pool.submit(run, sample_id) for sample_id in todo]
        for done, task in enumerate(as_completed(tasks), 1):
            record = task.result()
            with lock:
                with path.open("a", encoding="utf-8") as handle:
                    handle.write(json.dumps(record, ensure_ascii=False) + "\n")
            failed += bool(record["error"])
            if done % 25 == 0 or done == len(todo):
                minutes = (time.time() - started) / 60
                log(
                    f"  {dataset}: {done}/{len(todo)} "
                    f"({failed} failed, {minutes:.1f} min)"
                )


def pilot_ids(dataset):
    """Fixed pilot sample: the first training questions of the split."""
    parts = io.read_split(
        HISTORICAL_DIR / dataset / "splits" / f"{SPLIT}.json"
    )
    return [str(sample_id) for sample_id in parts["train"][:PILOT_PER_DATASET]]


def full_ids(dataset):
    """Every question of the dataset in table order."""
    queries, _ = io.load_dataset(HISTORICAL_DIR, dataset, validate=False)
    return queries["sample_id"].astype(str).tolist()


def pilot_report(model_name, out_dir=COLLECT_DIR):
    """One row per pilot answer, written to ``results/pilot``."""
    rows = []
    for dataset in DATASETS:
        queries, _ = io.load_dataset(HISTORICAL_DIR, dataset, validate=False)
        queries = queries.set_index(queries["sample_id"].astype(str))
        gold = io.read_table(GOLD_DIR / f"{dataset}.parquet").set_index(
            "sample_id"
        )
        records = read_records(Path(out_dir) / dataset / f"{model_name}.jsonl")
        latest = {record["sample_id"]: record for record in records}
        for sample_id in pilot_ids(dataset):
            record = latest.get(sample_id)
            if record is None:
                continue
            row = queries.loc[sample_id]
            text = send_text(dataset, row.prompt, row.model_input)
            rows.append(
                {
                    "dataset": dataset,
                    "sample_id": sample_id,
                    "gold": gold.at[sample_id, "gold"],
                    "correct": record["correct"],
                    "grade_reason": record["grade_reason"],
                    "finish_reason": record["finish_reason"],
                    "completion_tokens": record["completion_tokens"],
                    "reasoning_tokens": record["reasoning_tokens"],
                    "e2e_s": record["e2e_s"],
                    "error": record["error"],
                    "input_chars": len(text),
                    "input_head": text[:300],
                    "input_tail": text[-200:],
                    "response": record["response"],
                    "reasoning_head": record["reasoning"][:300],
                }
            )
    frame = pd.DataFrame(rows)
    PILOT_DIR.mkdir(parents=True, exist_ok=True)
    frame.to_csv(
        PILOT_DIR / f"pilot_{model_name}.csv",
        index=False,
        encoding="utf-8",
    )
    return frame


def summarize(frame, by="dataset"):
    """Per-group answer, truncation and accuracy counts."""
    parts = []
    for name, part in frame.groupby(by, sort=False):
        answered = part[part["error"] == ""]
        truncated = int((answered["finish_reason"] == "length").sum())
        graded = answered[answered["correct"].notna()]
        parts.append(
            {
                by: name,
                "answered": len(answered),
                "truncated": truncated,
                "graded": len(graded),
                "accuracy": graded["correct"].mean(),
                "completion_tokens": answered["completion_tokens"].mean(),
                "e2e_s": answered["e2e_s"].mean(),
            }
        )
    return pd.DataFrame(parts)


def freeze(model_name, run_config=None):
    """Record the configuration the full collection of ``model_name`` must
    use."""
    run_config = run_config or load_run_config()
    model = run_config.models[model_name]
    frozen = {}
    if FROZEN_CONFIG.exists():
        frozen = json.loads(FROZEN_CONFIG.read_text(encoding="utf-8"))
    frozen.setdefault("models", {})[model_name] = {
        "config_id": config_id(model),
        "grader_version": GRADER_VERSION,
        "frozen_at": _now(),
        **model.identity(),
    }
    FROZEN_CONFIG.parent.mkdir(parents=True, exist_ok=True)
    FROZEN_CONFIG.write_text(
        json.dumps(frozen, indent=1, ensure_ascii=False), encoding="utf-8"
    )
    return frozen


def require_frozen(model):
    """Stop when ``model``'s configuration is not the frozen one."""
    if not FROZEN_CONFIG.exists():
        raise RuntimeError(
            "no frozen configuration: run the pilot, then freeze"
        )
    frozen = json.loads(FROZEN_CONFIG.read_text(encoding="utf-8"))
    entry = frozen.get("models", {}).get(model.name)
    current = config_id(model)
    if entry is None:
        raise RuntimeError(f"{model.name}: not frozen yet")
    if entry["config_id"] != current:
        raise RuntimeError(
            f"{model.name}: configuration {current} is not the frozen one "
            f"{entry['config_id']}; re-run the pilot and freeze again"
        )
    return entry


def coverage(
    model_name, run_config=None, out_dir=COLLECT_DIR, datasets=DATASETS
):
    """Answer and grade coverage of ``model_name`` per dataset and split."""
    run_config = run_config or load_run_config()
    fingerprint = config_id(run_config.models[model_name])
    rows = []
    for dataset in datasets:
        queries, _ = io.load_dataset(HISTORICAL_DIR, dataset, validate=False)
        known = set(queries["sample_id"].astype(str))
        parts = io.read_split(
            HISTORICAL_DIR / dataset / "splits" / f"{SPLIT}.json"
        )
        records = read_records(Path(out_dir) / dataset / f"{model_name}.jsonl")
        good = [
            record
            for record in records
            if record["config_id"] == fingerprint and not record["error"]
        ]
        for split in ("train", "val"):
            ids = [str(sample_id) for sample_id in parts[split]]
            done = {
                record["sample_id"]
                for record in good
                if record["sample_id"] in ids
            }
            graded = {
                record["sample_id"]
                for record in good
                if record["sample_id"] in ids
                and record["grade_reason"] not in (PENDING, REQUEST_ERROR)
            }
            rows.append(
                {
                    "dataset": dataset,
                    "split": split,
                    "expected": len(ids),
                    "answered": len(done),
                    "graded": len(graded),
                }
            )
        frame = pd.DataFrame(good)
        rows[-2].update(
            unknown_ids=sum(
                record["sample_id"] not in known for record in good
            ),
            duplicate_ids=(
                int(frame["sample_id"].duplicated().sum()) if len(frame) else 0
            ),
            attempts=len(records),
            failed_attempts=sum(bool(record["error"]) for record in records),
            truncated=(
                int((frame.get("finish_reason") == "length").sum())
                if len(frame)
                else 0
            ),
        )
    return pd.DataFrame(rows)


def main_pilot(model_name):
    """Plan step 二.1: answer the fixed pilot sample once."""
    failed = collect(
        model_name, {dataset: pilot_ids(dataset) for dataset in DATASETS}
    )
    summary = summarize(pilot_report(model_name))
    print(summary.to_string(index=False))
    print(f"failed requests: {failed}")
    return 1 if failed else 0


def main_collect(model_name, datasets):
    """Plan step 二.3: answer every question of ``datasets``."""
    run_config = load_run_config()
    require_frozen(run_config.models[model_name])
    datasets = list(datasets or DATASETS)
    failed = collect(
        model_name,
        {dataset: full_ids(dataset) for dataset in datasets},
        run_config,
    )
    print(coverage(model_name, run_config).to_string(index=False))
    print(f"questions without a successful answer: {failed}")
    return 1 if failed else 0


def main_status(model_name):
    run_config = load_run_config()
    table = coverage(model_name, run_config)
    print(table.to_string(index=False))
    return 0
