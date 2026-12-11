"""Frozen grading rules of the pool-14 experiment.

The letter, final-number and code rules are those of the historical
collections (``grade_mc.py``, ``gsm8k_grading.py``, ``grade_mbpp.py``).
An answer from which no letter or number can be extracted counts as wrong.
A question without a reference answer grades to NaN and is kept out of
every denominator.

Model-written code is untrusted: it runs in a separate interpreter started
in isolated mode, with a timeout, and never imports anything from this
repository.
"""

import ast
import json
import re
import subprocess
import sys
import tempfile
from pathlib import Path

import pandas as pd

GRADER_VERSION = "pool14-1.0"
MBPP_TIMEOUT_S = 10

LETTER = re.compile(r"\b([ABCD])\b")
FENCE = re.compile(r"```(?:python|py)?\s*\n(.*?)```", re.DOTALL)
TAG = re.compile(r"\[PYTHON\](.*?)\[/PYTHON\]", re.DOTALL | re.IGNORECASE)
DEF_FALLBACK = re.compile(r"^.*?\b(def\s+\w+.*)$", re.DOTALL)
NUMBER = r"[-+]?[\d,]*\.?\d+"
NUMBER_PATTERNS = (
    r"####\s*\$?\s*([-+]?[\d,]*\.?\d+)",
    r"[Aa]nswer\s+is[^0-9\-]{0,12}([-+]?[\d,]*\.?\d+)",
    r"[Aa]nswer:?\s*\$?\s*([-+]?[\d,]*\.?\d+)",
)


def unwrap_response(raw):
    """Legacy responses are stored as list-repr strings; take element 0."""
    raw = str(raw)
    if raw.startswith("[") and raw.endswith("]"):
        try:
            value = ast.literal_eval(raw)
        except (ValueError, SyntaxError):
            return raw
        if isinstance(value, list) and value:
            return str(value[0])
    return raw


def extract_letter(response):
    """First standalone A-D letter of the answer, or None."""
    match = LETTER.search(unwrap_response(response))
    return match.group(1) if match else None


def final_number(response):
    """Final numeric answer of a free-text response, or None."""
    text = str(response)
    if not text.strip():
        return None
    for pattern in NUMBER_PATTERNS:
        hits = re.findall(pattern, text)
        if hits:
            return hits[-1]
    numbers = re.findall(NUMBER, text)
    return numbers[-1] if numbers else None


def to_number(text):
    try:
        return float(str(text).replace(",", "").replace("$", "").strip())
    except ValueError:
        return None


def code_candidates(text):
    """Code extraction candidates of a response, most likely first."""
    text = unwrap_response(text) or ""
    blocks = [b.strip("\n") for b in FENCE.findall(text)]
    blocks += [b.strip("\n") for b in TAG.findall(text)]
    candidates = []
    if blocks:
        candidates.append("\n".join(blocks))
        candidates.extend(reversed(blocks))
    match = DEF_FALLBACK.search(text)
    if match:
        candidates.append(match.group(1).strip())
    seen, ordered = set(), []
    for candidate in candidates:
        if candidate and candidate not in seen:
            seen.add(candidate)
            ordered.append(candidate)
    return ordered


def expected_fn(tests):
    match = re.search(r"assert\s+(\w+)\s*\(", str(tests[0]))
    return match.group(1) if match else None


def variants(code, target):
    """The code as is, plus one full-word rename of each ``def`` to the
    function name the tests call."""
    outs = [code]
    defs = re.findall(r"\bdef\s+(\w+)\s*\(", code)
    if target and target not in defs:
        for name in defs:
            outs.append(re.sub(r"\b" + re.escape(name) + r"\b", target, code))
    return outs


def run_tests(code, imports, tests):
    """``(passed, reason)`` of running the code against the tests."""
    source = "".join(f"{line}\n" for line in imports or [])
    source += code + "\n" + "".join(f"{test}\n" for test in tests)
    with tempfile.TemporaryDirectory(ignore_cleanup_errors=True) as workdir:
        path = Path(workdir) / "answer.py"
        path.write_text(source, encoding="utf-8")
        try:
            run = subprocess.run(
                [sys.executable, "-I", "-X", "utf8", str(path)],
                cwd=workdir,
                stdin=subprocess.DEVNULL,
                capture_output=True,
                timeout=MBPP_TIMEOUT_S,
            )
        except subprocess.TimeoutExpired:
            return False, "timeout"
    reason = run.stderr.decode("utf-8", "replace").strip()[-300:]
    return run.returncode == 0, reason


def grade_python(response, tests, imports=()):
    """``(grade, reason)``: 1.0 when any extracted candidate passes every
    test, else 0.0.  The reason is ``timeout`` when any candidate ran out of
    time, ``no_code`` without a candidate, else ``exec_fail``."""
    target = expected_fn(tests)
    timed_out, ran = False, False
    for candidate in code_candidates(response):
        for variant in variants(candidate, target):
            passed, detail = run_tests(variant, list(imports), list(tests))
            ran = True
            if passed:
                return 1.0, "pass"
            timed_out = timed_out or detail == "timeout"
    return 0.0, ("timeout" if timed_out else "exec_fail") if ran else "no_code"


def grade_letter(response, gold):
    if gold is None or not str(gold).strip():
        return float("nan")
    return float(extract_letter(response) == str(gold).strip())


def grade_number(response, gold):
    if gold is None or not str(gold).strip():
        return float("nan")
    predicted, expected = to_number(final_number(response)), to_number(gold)
    if predicted is None or expected is None:
        return 0.0
    return float(abs(predicted - expected) < 1e-6)


def grade_reasoned(dataset, response, gold_row):
    """``(grade, reason)`` of one answer under ``gold_row``, a row of the
    frozen gold table."""
    if gold_row is None:
        return float("nan"), "no_gold"
    gold = gold_row["gold"]
    if dataset == "mbpp":
        if gold_row["status"] != "ok":
            return float("nan"), "no_gold"
        return grade_python(
            response,
            json.loads(gold_row["tests"]),
            json.loads(gold_row["test_imports"]),
        )
    if gold is None or pd.isna(gold) or not str(gold).strip():
        return float("nan"), "no_gold"
    if dataset == "gsm8k":
        return grade_number(response, gold), "number"
    return grade_letter(response, gold), "letter"


def grade(dataset, response, gold_row):
    """Grade of one answer under ``gold_row``."""
    return grade_reasoned(dataset, response, gold_row)[0]


class Gold:
    """Frozen reference answers of one dataset, keyed by sample id."""

    def __init__(self, frame):
        self.frame = frame
        self.rows = frame.set_index("sample_id").to_dict("index")

    def grade(self, sample_id, dataset, response):
        return grade(dataset, response, self.rows.get(str(sample_id)))

    def grade_reasoned(self, sample_id, dataset, response):
        return grade_reasoned(dataset, response, self.rows.get(str(sample_id)))
