"""Reference answers and test cases of the six historical datasets.

The imported tables carry ``gold`` for MMLU and GSM8K only.  ARC-Challenge,
HellaSwag and WinoGrande take the answer letter from the original answer
files, mapped to the option order of the actual input.  MBPP takes its test
cases from the sanitized MBPP files.
"""

import ast
import json
import re
import unicodedata
from pathlib import Path

import pandas as pd

from ...data.legacy import (
    mmlu_answer_key,
    mmlu_gold_letter,
    norm_text,
    parse_mmlu_prompt,
)
from .config import GSM8K_KEY, MBPP_KEY_DIR, MC_KEY_DIR, MMLU_KEY_DIR

GOLD_COLUMNS = (
    "sample_id",
    "gold",
    "status",
    "key_gold",
    "tests",
    "test_imports",
)
MC_DATASETS = ("arc-challenge", "hellaswag", "winogrande")
ARC_FILES = ("train", "validation", "test")
MBPP_FILES = ("train", "validation", "test", "prompt")


def loose(text):
    """Question lookup key: lowercase, letters, digits and spaces only."""
    return re.sub(r"[^a-z0-9 ]", "", str(text).lower()).strip()


def _collapse(text):
    return " ".join(str(text).split())


def _casefold(text):
    text = unicodedata.normalize("NFKC", str(text)).casefold()
    return " ".join(text.split())


def parse_mc_input(model_input):
    """``(question, {letter: option text})`` of a multiple-choice input."""
    text = str(model_input)
    start = re.search(r"\bA\)", text)
    if not start:
        return None, None
    begin = start.start()
    rest = text[begin:]
    tail = re.search(r"Print only", rest)
    if tail:
        rest = rest[: tail.start()]
    parts = re.split(r"\b([A-D])\)\s*", rest)
    options = {}
    for index in range(1, len(parts) - 1, 2):
        options[parts[index]] = parts[index + 1].strip().strip("|").strip()
    return text[: start.start()].strip(), options


def map_letter(options, gold_texts):
    """``(letter, how)`` of the option that equals a gold answer text.

    Equalities of increasing looseness are tried in turn and the first one
    that matches any option decides: one match is the answer, several mean
    the question is ambiguous.  A signed number is thereby never merged with
    its negative, which the alphanumeric-only key of the legacy probe did.
    """
    golds = [gold for gold in map(_collapse, gold_texts) if gold]
    for how, same in (
        ("exact", _collapse),
        ("case", _casefold),
        ("alnum", norm_text),
    ):
        letters = sorted(
            {
                letter
                for letter, text in options.items()
                if any(same(text) == same(gold) for gold in golds)
            }
        )
        if letters:
            if len(letters) == 1:
                return letters[0], how
            return None, "ambiguous:" + "".join(letters)
    for gold in golds:
        target = norm_text(gold)
        if len(target) <= 15:
            continue
        letters = sorted(
            letter
            for letter, text in options.items()
            if target in norm_text(text) or norm_text(text) in target
        )
        if len(letters) == 1:
            return letters[0], "contains"
    return None, "no_gold"


def _add(key, question, options, gold):
    key.setdefault(loose(question), []).append((options, str(gold)))


def mc_answer_keys(key_dir):
    """``{dataset: {norm(question): [(option texts, answer text), ...]}}``
    from the original HellaSwag, ARC and WinoGrande answer files."""
    key_dir = Path(key_dir)
    hellaswag = {}
    frame = pd.read_parquet(
        key_dir / "Rowan_hellaswag_validation-00000-of-00001.parquet"
    )
    for row in frame.itertuples(index=False):
        endings = [str(ending) for ending in row.endings]
        _add(hellaswag, row.ctx, endings, endings[int(row.label)])
    arc = {}
    for split in ARC_FILES:
        frame = pd.read_parquet(
            key_dir / f"allenai_ai2_arc_{split}-00000-of-00001.parquet"
        )
        for row in frame.itertuples(index=False):
            labels = [str(label) for label in row.choices["label"]]
            texts = [str(text) for text in row.choices["text"]]
            if str(row.answerKey) in labels:
                index = labels.index(str(row.answerKey))
                _add(arc, row.question, texts, texts[index])
    winogrande = {}
    frame = pd.read_parquet(
        key_dir / "allenai_winogrande_validation-00000-of-00001.parquet"
    )
    for row in frame.itertuples(index=False):
        options = [str(row.option1), str(row.option2)]
        answer = options[int(str(row.answer)) - 1]
        _add(winogrande, row.sentence, options, answer)
    return {
        "hellaswag": hellaswag,
        "arc-challenge": arc,
        "winogrande": winogrande,
    }


def _mc(queries, dataset):
    """Gold letters of a choice dataset.

    ``status`` is the equality that matched (``exact``, ``case``,
    ``alnum``, ``contains``) or the reason there is none; ``key_gold``
    keeps the answer file's text for audit.
    """
    key = mc_answer_keys(MC_KEY_DIR)[dataset]
    rows = []
    for row in queries.itertuples(index=False):
        question, options = parse_mc_input(row.model_input)
        letter, status, text = None, "no_parse", ""
        if options:
            entries = key.get(loose(question), [])
            outcomes = [
                (*map_letter(options, [gold]), gold) for _, gold in entries
            ]
            hit = next((outcome for outcome in outcomes if outcome[0]), None)
            if hit:
                letter, status, text = hit
            elif any(o[1].startswith("ambiguous") for o in outcomes):
                status, text = "ambiguous", "; ".join(o[2] for o in outcomes)
            else:
                status = "no_key" if not entries else "no_gold"
        rows.append((str(row.sample_id), letter, status, text, "", ""))
    return pd.DataFrame(rows, columns=GOLD_COLUMNS)


def _mmlu(queries):
    key = mmlu_answer_key(MMLU_KEY_DIR)
    rows = []
    for row in queries.itertuples(index=False):
        stored = _text(getattr(row, "gold", None))
        derived = mmlu_gold_letter(
            key,
            *parse_mmlu_prompt(row.model_input),
            getattr(row, "subject", None),
        )
        rows.append(
            _row(row, stored or derived, bool(stored or derived), derived)
        )
    return pd.DataFrame(rows, columns=GOLD_COLUMNS)


def gsm8k_answer_key(key_path):
    """``norm(question) -> final answer`` of the GSM8K training file."""
    frame = pd.read_parquet(key_path)
    gold = frame["answer"].astype(str).str.extract(r"####\s*(.+)$")[0]
    questions = frame["question"].astype(str).map(question_key)
    return dict(zip(questions, gold.str.strip()))


def question_key(question):
    return " ".join(str(question).strip().lower().split())


def _gsm8k(queries):
    key = gsm8k_answer_key(GSM8K_KEY)
    rows = []
    for row in queries.itertuples(index=False):
        stored = _text(getattr(row, "gold", None))
        question = ast.literal_eval(row.prompt)[-1]
        reference = key.get(question_key(question))
        rows.append(
            _row(
                row,
                stored or reference,
                bool(stored or reference),
                reference,
                "no_key",
            )
        )
    return pd.DataFrame(rows, columns=GOLD_COLUMNS)


def mbpp_test_key(key_dir):
    """``norm(prompt) -> [tests, imports]`` of the sanitized MBPP files."""
    key_dir = Path(key_dir)
    frames = [
        pd.read_parquet(key_dir / f"{split}.parquet") for split in MBPP_FILES
    ]
    key = pd.concat(frames, ignore_index=True).sort_values("task_id")
    key["name"] = key["prompt"].map(loose)
    key = key.drop_duplicates("name", keep="first").set_index("name")
    return {
        name: (
            [str(test) for test in entry["test_list"]],
            [str(item) for item in entry["test_imports"]],
        )
        for name, entry in key.iterrows()
    }


def _mbpp(queries):
    key = mbpp_test_key(MBPP_KEY_DIR)
    rows = []
    for row in queries.itertuples(index=False):
        entry = key.get(loose(row.model_input))
        if entry is None:
            rows.append(_row(row, "", False, ""))
        else:
            rows.append(
                (
                    str(row.sample_id),
                    "",
                    "ok",
                    "",
                    json.dumps(entry[0]),
                    json.dumps(entry[1]),
                )
            )
    return pd.DataFrame(rows, columns=GOLD_COLUMNS)


def _text(value):
    return None if value is None or pd.isna(value) else str(value)


def _row(sample, gold, found, key_gold, missing="no_gold"):
    return (
        str(sample.sample_id),
        gold or None,
        "ok" if found else missing,
        key_gold or "",
        "",
        "",
    )


def gold_table(queries, dataset):
    """Reference answers of one dataset, one row per query."""
    if dataset in MC_DATASETS:
        return _mc(queries, dataset)
    builder = {"mmlu": _mmlu, "gsm8k": _gsm8k, "mbpp": _mbpp}[dataset]
    return builder(queries)
