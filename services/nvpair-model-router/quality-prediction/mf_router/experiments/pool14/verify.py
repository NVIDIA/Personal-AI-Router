"""Step 一 of the plan: freeze the reference answers, then replay the frozen
graders on the answers the historical models gave and compare the grades
with the stored ``correct``."""

import hashlib
import json
import sys
from concurrent.futures import ThreadPoolExecutor

from ...data import io
from ...data.legacy import MMLU_KEY_SPLITS
from .config import (
    DATA_DIR,
    DATASETS,
    GSM8K_KEY,
    HISTORICAL_DIR,
    MBPP_KEY_DIR,
    MC_KEY_DIR,
    MMLU_KEY_DIR,
    REPO_ROOT,
    RESULTS_DIR,
    SPLIT,
)
from .grading import GRADER_VERSION, Gold, to_number
from .inputs import input_defects
from .keys import ARC_FILES, MBPP_FILES, gold_table

GOLD_DIR = DATA_DIR / "gold"
GRADING_DIR = RESULTS_DIR / "grading"
QWEN = "qwen3.8-27b"
MBPP_WORKERS = 8
PROBLEMS = ("no_parse", "no_key", "no_gold", "ambiguous")
REFERENCE_SPLITS = {"mmlu": ("stored", "derived"), "gsm8k": ("stored", "key")}


def file_hash(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()[:16]


def content_hash(frame):
    """Fingerprint of a reference answer table's content."""
    data = frame.to_csv(index=False).encode("utf-8")
    return hashlib.sha256(data).hexdigest()[:16]


def answer_files():
    """Answer files the reference answers are derived from."""
    files = [
        MMLU_KEY_DIR / f"{split}-00000-of-00001.parquet"
        for split in MMLU_KEY_SPLITS
    ]
    files += [
        MC_KEY_DIR / "Rowan_hellaswag_validation-00000-of-00001.parquet",
        MC_KEY_DIR / "allenai_winogrande_validation-00000-of-00001.parquet",
        GSM8K_KEY,
    ]
    files += [
        MC_KEY_DIR / f"allenai_ai2_arc_{split}-00000-of-00001.parquet"
        for split in ARC_FILES
    ]
    files += [MBPP_KEY_DIR / f"{split}.parquet" for split in MBPP_FILES]
    return files


def freeze_gold():
    """Write the reference answer tables and their manifest.  Tables frozen
    earlier are kept: a changed table stops the run."""
    manifest_path = GOLD_DIR / "manifest.json"
    manifest = {
        "grader_version": GRADER_VERSION,
        "split": SPLIT,
        "answer_files": {
            path.relative_to(REPO_ROOT).as_posix(): file_hash(path)
            for path in answer_files()
        },
        "datasets": {},
    }
    previous = (
        json.loads(manifest_path.read_text(encoding="utf-8"))
        if manifest_path.exists()
        else {}
    )
    tables = {}
    for dataset in DATASETS:
        queries, _ = io.load_dataset(HISTORICAL_DIR, dataset)
        frame = gold_table(queries, dataset)
        path = GOLD_DIR / f"{dataset}.parquet"
        io.write_table(frame, path)
        digest = content_hash(frame)
        frozen = (
            previous.get("datasets", {}).get(dataset, {}).get("gold_sha256")
        )
        if frozen and frozen != digest:
            raise RuntimeError(
                f"{dataset}: reference answers changed after they were frozen"
            )
        manifest["datasets"][dataset] = {
            "n": len(frame),
            "status": frame["status"].value_counts().to_dict(),
            "gold_sha256": digest,
        }
        tables[dataset] = frame
    manifest_path.write_text(
        json.dumps(manifest, indent=1, ensure_ascii=False), encoding="utf-8"
    )
    return manifest, tables


def replay(dataset, executions, gold, workers=MBPP_WORKERS):
    """Every stored answer with the grade the frozen grader gives it."""
    rows = executions[
        ["sample_id", "model_name", "response", "correct"]
    ].copy()
    answers = list(rows.itertuples(index=False))
    if dataset == "mbpp":
        grades = _mbpp_grades(gold, answers, workers)
    else:
        grades = [
            gold.grade(a.sample_id, dataset, a.response) for a in answers
        ]
    rows["replayed"] = grades
    both_missing = rows["correct"].isna() & rows["replayed"].isna()
    rows["same"] = both_missing | rows["correct"].eq(rows["replayed"])
    return rows


def _mbpp_grades(gold, answers, workers):
    def grade_one(answer):
        return gold.grade_reasoned(answer.sample_id, "mbpp", answer.response)

    with ThreadPoolExecutor(workers) as pool:
        graded = list(pool.map(grade_one, answers))
    # A timeout under parallel load is not the answer's own running time.
    return [
        grade_one(answer)[0] if reason == "timeout" else value
        for answer, (value, reason) in zip(answers, graded)
    ]


def reference_check(dataset, frame):
    """Stored reference answers against the original answer files."""
    if dataset not in REFERENCE_SPLITS:
        return None
    stored, source = REFERENCE_SPLITS[dataset]
    if dataset == "gsm8k":
        same = [
            to_number(a) == to_number(b)
            for a, b in zip(frame["gold"], frame["key_gold"])
        ]
    else:
        same = [
            a == b or (a is None and b in ("", None))
            for a, b in zip(frame["gold"], frame["key_gold"])
        ]
    different = frame.loc[[not ok for ok in same], "sample_id"].tolist()
    return {
        "compared": len(frame),
        "equal": int(sum(same)),
        "different": len(different),
        "different_ids": different,
    }


def dataset_summary(dataset, queries, gold_frame, replay_rows):
    problems = gold_frame[gold_frame["status"].isin(PROBLEMS)]
    qwen = replay_rows[replay_rows["model_name"] == QWEN]
    differing = replay_rows[~replay_rows["same"]]
    by_model = differing.groupby("model_name").size()
    return {
        "n_queries": len(queries),
        "n_gold": int(len(gold_frame) - len(problems)),
        "status": gold_frame["status"].value_counts().to_dict(),
        "problem_ids": problems[["sample_id", "status", "key_gold"]].to_dict(
            "records"
        ),
        "input_defects": len(input_defects(queries, dataset)),
        "reference_check": reference_check(dataset, gold_frame),
        "qwen": {
            "compared": int(len(qwen)),
            "answered": int(
                qwen["response"].astype(str).str.strip().ne("").sum()
            ),
            "agree": int(qwen["same"].sum()),
            "stored_accuracy": float(qwen["correct"].mean()),
            "replayed_accuracy": float(qwen["replayed"].mean()),
        },
        "all_models": {
            "compared": int(len(replay_rows)),
            "agree": int(replay_rows["same"].sum()),
            "disagree_by_model": {
                model: int(count) for model, count in by_model.items()
            },
        },
    }


def main(argv=None):
    """Freeze the reference answers, replay and compare; returns 0."""
    manifest, _ = freeze_gold()
    summaries = {}
    GRADING_DIR.mkdir(parents=True, exist_ok=True)
    for dataset in DATASETS:
        queries, executions = io.load_dataset(HISTORICAL_DIR, dataset)
        gold = Gold(io.read_table(GOLD_DIR / f"{dataset}.parquet"))
        rows = replay(dataset, executions, gold)
        differing = rows[~rows["same"]].merge(
            gold.frame[["sample_id", "gold", "status"]], on="sample_id"
        )
        differing.to_csv(
            GRADING_DIR / f"differences_{dataset}.csv", index=False
        )
        summaries[dataset] = dataset_summary(
            dataset, queries, gold.frame, rows
        )
        print(
            f"{dataset}: gold {summaries[dataset]['n_gold']}/"
            f"{summaries[dataset]['n_queries']} | qwen replay "
            f"{summaries[dataset]['qwen']['agree']}/"
            f"{summaries[dataset]['qwen']['compared']} | all models "
            f"{summaries[dataset]['all_models']['agree']}/"
            f"{summaries[dataset]['all_models']['compared']}",
            flush=True,
        )
    summary = {
        "grader_version": GRADER_VERSION,
        "gold_sha256": {
            dataset: entry["gold_sha256"]
            for dataset, entry in manifest["datasets"].items()
        },
        "datasets": summaries,
    }
    (GRADING_DIR / "summary.json").write_text(
        json.dumps(summary, indent=1, ensure_ascii=False), encoding="utf-8"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
