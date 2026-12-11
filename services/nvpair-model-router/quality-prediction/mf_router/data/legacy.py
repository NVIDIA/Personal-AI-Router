"""Adapter for the legacy RouterBench wide pickle.

The legacy file has one row per prompt and, per model, three columns:
``<model>`` (correctness), ``<model>|model_response`` and
``<model>|total_cost``.  ``import_legacy_pickle`` turns it into the
``queries`` and ``executions`` tables; model order follows the legacy column
order so a trained model keeps the same factors.

Completion tokens are counted with ``tokencost`` exactly as the legacy router
did (``legacy_token_count``), which keeps the average response length — and
therefore the decision cost — identical.  The legacy average covered every
training row; here it covers the executed rows, which is the same number when
every model answered every training prompt (true for the edge datasets).

The legacy pickles carry no reference answers.  ``attach_mmlu_gold`` derives
the MMLU answer letter from the official key files, the same way the legacy
collector did, so a new model's answers can be graded.
"""

import ast
import re
import unicodedata
from datetime import datetime, timezone
from pathlib import Path

import pandas as pd

from ..errors import DataError
from .schema import EXECUTION_COLUMNS

RESPONSE_SUFFIX = "|model_response"
COST_SUFFIX = "|total_cost"
MMLU_KEY_SPLITS = ("test", "validation", "dev")


def legacy_models(frame):
    """Models in legacy column order."""
    return [
        str(column)[: -len(RESPONSE_SUFFIX)]
        for column in frame.columns
        if str(column).endswith(RESPONSE_SUFFIX)
    ]


def unwrap_prompt(raw):
    """Text the legacy collectors sent to a model (first list element)."""
    if isinstance(raw, str) and raw.startswith("[") and raw.endswith("]"):
        try:
            inner = ast.literal_eval(raw)
        except (ValueError, SyntaxError):
            return raw
        if isinstance(inner, list) and inner:
            return str(inner[0])
    return raw


def legacy_token_count(response, model_name):
    """Token count exactly as the legacy router computed it."""
    from tokencost import count_string_tokens

    if isinstance(response, str):
        if not response:
            return 0
        if response[0] == "[" and response[-1] == "]":
            response = str(ast.literal_eval(response))
    elif not isinstance(response, list):
        response = str(response)
    return int(count_string_tokens(response, model_name))


def import_legacy_pickle(path, dataset=None):
    """Return ``(queries, executions)`` for one legacy pickle."""
    path = Path(path)
    raw = pd.read_pickle(path)
    prompts = raw["prompt"].tolist()
    if not all(isinstance(prompt, str) for prompt in prompts):
        raise DataError(f"{path}: prompt column must hold strings")
    queries = pd.DataFrame(
        {
            "sample_id": raw["sample_id"].astype(str),
            "dataset": dataset or path.stem,
            "prompt": prompts,
            "model_input": [unwrap_prompt(prompt) for prompt in prompts],
        }
    )
    if "gold" in raw.columns:
        queries["gold"] = raw["gold"].astype(str)
    if "eval_name" in raw.columns:
        queries["subject"] = (
            raw["eval_name"]
            .astype(str)
            .str.replace("mmlu-", "", n=1)
            .str.replace("-", "_", regex=False)
        )
    if queries["sample_id"].duplicated().any():
        raise DataError(f"{path}: duplicate sample_id values")
    collected_at = datetime.fromtimestamp(
        path.stat().st_mtime, tz=timezone.utc
    ).isoformat()
    parts = []
    sample_ids = queries["sample_id"].to_numpy()
    for model in legacy_models(raw):
        response_column = model + RESPONSE_SUFFIX
        cost_column = model + COST_SUFFIX
        executed = (
            raw[response_column].notna() & raw[model].notna()
        ).to_numpy()
        costs = (
            raw[cost_column].to_numpy()
            if cost_column in raw.columns
            else [float("nan")] * len(raw)
        )
        part = pd.DataFrame(
            {
                "sample_id": sample_ids[executed].tolist(),
                "model_name": model,
                "response": [
                    str(value)
                    for value in raw[response_column].to_numpy()[executed]
                ],
                "correct": pd.to_numeric(
                    pd.Series(raw[model].to_numpy()[executed]), errors="coerce"
                ),
                "cost_usd": pd.to_numeric(
                    pd.Series(costs, dtype=object)[executed], errors="coerce"
                ),
                "error": "",
                "collected_at": collected_at,
            }
        )
        part["completion_tokens"] = [
            legacy_token_count(response, model)
            for response in part["response"]
        ]
        parts.append(part)
    executions = pd.concat(parts, ignore_index=True)
    executions = executions.reindex(columns=EXECUTION_COLUMNS)
    return queries, executions


def norm_text(text):
    """Lowercase NFKD with every non-alphanumeric character removed."""
    text = unicodedata.normalize("NFKD", str(text)).lower()
    return re.sub(r"[^a-z0-9]", "", text)


def _norm_soft(text):
    """Case and whitespace insensitive, punctuation kept."""
    text = unicodedata.normalize("NFKC", str(text)).casefold()
    return re.sub(r"\s+", "", text)


def _norm_exact(text):
    return " ".join(str(text).split())


def parse_mmlu_prompt(model_input):
    """Return ``(question, {letter: option text})`` from an MMLU prompt."""
    text = unwrap_prompt(model_input)
    match = re.search(r"answer\.\s*\n\n(.*?)\nPrint only", text, re.DOTALL)
    if match:
        body = match.group(1)
    else:
        body = text.split("\nPrint only")[0].split("\n\n", 1)[-1]
    options, lines = {}, []
    for line in body.split("\n"):
        option = re.match(r"^([A-D])\)\s*(.*)$", line.strip())
        if option:
            options[option.group(1)] = option.group(2).strip()
        elif line.strip():
            lines.append(line)
    return "\n".join(lines).strip(), options


def mmlu_answer_key(key_dir):
    """``norm(question) -> [(subject, answer text), ...]`` from the official
    MMLU parquet files in ``key_dir``."""
    key = {}
    for split in MMLU_KEY_SPLITS:
        frame = pd.read_parquet(
            Path(key_dir) / f"{split}-00000-of-00001.parquet"
        )
        answers = frame["answer"].astype(int).tolist()
        for question, subject, choices, answer in zip(
            frame["question"].tolist(),
            frame["subject"].tolist(),
            frame["choices"].tolist(),
            answers,
        ):
            key.setdefault(norm_text(question), []).append(
                (str(subject), str(choices[answer]))
            )
    return key


def _unique_letters(answer, options, normalize):
    """Letters whose option equals ``answer`` under ``normalize``; empty when
    the answer is empty, more than one letter only when they are ambiguous."""
    target = normalize(answer)
    if not target:
        return []
    return [
        letter for letter, text in options.items() if normalize(text) == target
    ]


def mmlu_gold_letter(key, question, options, subject=None):
    """Letter of the official answer among the prompt's (shuffled) options.

    The answer text is compared with the options under three normalizations
    of increasing strength (exact, case/whitespace, alphanumeric only) and
    must match exactly one option; a last fuzzy pass accepts a long answer
    that contains, or is contained in, exactly one option.  Same-subject key
    entries are tried first.  ``None`` when nothing matches.
    """
    candidates = key.get(norm_text(question))
    if not candidates:
        return None
    texts = [text for s, text in candidates if s == subject]
    texts += [text for s, text in candidates if s != subject]
    for normalize in (_norm_exact, _norm_soft, norm_text):
        for text in texts:
            letters = _unique_letters(text, options, normalize)
            if len(letters) == 1:
                return letters[0]
    for text in texts:
        target = norm_text(text)
        if len(target) <= 20:
            continue
        letters = [
            letter
            for letter, option in options.items()
            if target in norm_text(option) or norm_text(option) in target
        ]
        if len(letters) == 1:
            return letters[0]
    return None


def attach_mmlu_gold(queries, key_dir, subject_column="subject"):
    """Return ``(queries, unmatched_ids)`` with ``gold`` (the answer letter)
    filled for every row whose question is in the MMLU key."""
    key = mmlu_answer_key(key_dir)
    gold = (
        queries["gold"].astype(object).copy()
        if "gold" in queries.columns
        else pd.Series(
            [None] * len(queries), index=queries.index, dtype=object
        )
    )
    unmatched = []
    for index in queries.index[gold.isna()]:
        source = (
            "model_input" if "model_input" in queries.columns else "prompt"
        )
        question, options = parse_mmlu_prompt(queries.at[index, source])
        subject = (
            queries.at[index, subject_column]
            if subject_column in queries.columns
            else None
        )
        letter = mmlu_gold_letter(key, question, options, subject)
        if letter is None:
            unmatched.append(str(queries.at[index, "sample_id"]))
        gold.at[index] = letter
    result = queries.copy()
    result["gold"] = gold
    return result, unmatched
