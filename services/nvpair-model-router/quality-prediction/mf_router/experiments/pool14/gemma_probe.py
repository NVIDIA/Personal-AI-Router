"""Length-setting check of Gemma 4: the pilot questions that hit the output
cap, and a few that did not, answered again with sampled decoding and with
thinking switched off in the chat template.

Run from the repository root::

    python -m mf_router.experiments.pool14.gemma_probe
"""

import hashlib
import math
from concurrent.futures import ThreadPoolExecutor

import pandas as pd

from ...data import io
from .collect import RecordingClient, bypass_proxies, load_run_config
from .config import HISTORICAL_DIR, RESULTS_DIR
from .grading import Gold
from .inputs import send_text
from .verify import GOLD_DIR

MODEL = "gemma-4-26b-a4b"
MAX_TOKENS = 8192
WORKERS = 3
SAMPLED = {"temperature": 1.0, "top_k": 64, "top_p": 0.95, "seed": 1234}
NO_THINK = {"chat_template_kwargs": {"enable_thinking": False}}
VARIANTS = {
    "think-sampled": SAMPLED,
    "think-sampled-again": SAMPLED,
    "no-think-greedy": {"temperature": 0.0, **NO_THINK},
    "no-think-sampled": {**SAMPLED, **NO_THINK},
}
AGAIN = {"mmlu-nutrition.val.140", "mbpp.dev.92"}
QUESTIONS = {
    "mmlu": [
        "mmlu-nutrition.val.140",
        "mmlu-professional-law.val.742",
        "mmlu-electrical-engineering.val.9",
        "mmlu-high-school-world-history.val.97",
    ],
    "gsm8k": [
        "grade-school-math.dev.2163",
        "grade-school-math.dev.5417",
        "grade-school-math.dev.1212",
        "grade-school-math.dev.4177",
    ],
    "hellaswag": ["hellaswag.val.6395", "hellaswag.val.8713"],
    "mbpp": ["mbpp.dev.342", "mbpp.dev.125", "mbpp.dev.92"],
    "winogrande": ["winogrande.dev.949", "winogrande.dev.1036"],
}


def answer(job, client):
    dataset, sample_id, text, gold, variant, options = job
    completion = client.complete(text, max_tokens=MAX_TOKENS, **options)
    record = {
        "dataset": dataset,
        "sample_id": sample_id,
        "variant": variant,
        "error": completion.error,
        "finish_reason": completion.finish_reason,
        "completion_tokens": completion.completion_tokens,
        "e2e_s": completion.e2e_s,
        "reasoning_chars": len(completion.reasoning),
        "reasoning_sha": hashlib.sha256(
            completion.reasoning.encode("utf-8")
        ).hexdigest()[:12],
        "response": completion.text[:200],
        "correct": None,
        "grade_reason": "",
    }
    if not completion.error:
        value, reason = gold.grade_reasoned(
            sample_id, dataset, completion.text
        )
        record.update(
            correct=None if math.isnan(value) else value,
            grade_reason=reason,
        )
    return record


def main():
    run_config = load_run_config()
    model = run_config.models[MODEL]
    client = RecordingClient(
        model.endpoint,
        model.api_model,
        name=model.name,
        timeout=run_config.timeout_s,
        retries=run_config.retries,
    )
    bypass_proxies()
    jobs = []
    for dataset, ids in QUESTIONS.items():
        queries, _ = io.load_dataset(HISTORICAL_DIR, dataset, validate=False)
        gold = Gold(io.read_table(GOLD_DIR / f"{dataset}.parquet"))
        for row in io.select_rows(queries, ids).itertuples(index=False):
            text = send_text(dataset, row.prompt, row.model_input)
            variants = dict(VARIANTS)
            if str(row.sample_id) not in AGAIN:
                del variants["think-sampled-again"]
            for variant, options in variants.items():
                jobs.append(
                    (dataset, str(row.sample_id), text, gold, variant, options)
                )
    with ThreadPoolExecutor(WORKERS) as pool:
        records = list(pool.map(lambda job: answer(job, client), jobs))
    frame = pd.DataFrame(records)
    RESULTS_DIR.joinpath("pilot").mkdir(parents=True, exist_ok=True)
    frame.drop(columns=["response"]).to_csv(
        RESULTS_DIR / "pilot" / "gemma_modes.csv",
        index=False,
        encoding="utf-8",
    )
    print(frame.drop(columns=["response"]).to_string(index=False))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
