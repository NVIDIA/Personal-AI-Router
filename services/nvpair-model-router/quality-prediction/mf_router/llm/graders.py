"""Graders turn a model response plus the query's gold into 0.0 / 1.0.

``Grader`` is a protocol: ``grade(response, query_row)``.  When a response
cannot be graded the result is NaN and the caller records it.  ``requires``
names the query columns a grader needs (``gold`` or ``tests``); ``collect``
refuses to call a model when they are missing.
"""

import ast
import json
import re
import subprocess
import sys
from typing import Protocol

import numpy as np


class Grader(Protocol):
    requires: tuple

    def grade(self, response, query) -> float: ...


def _plain(response):
    """Response text; a legacy list literal such as ``"['\\\\nC']"`` becomes
    its joined elements."""
    text = str(response or "")
    if text.startswith("[") and text.endswith("]"):
        try:
            inner = ast.literal_eval(text)
        except (ValueError, SyntaxError):
            return text
        if isinstance(inner, list):
            return "\n".join(str(item) for item in inner)
    return text


def _gold(query, key="gold"):
    value = query.get(key)
    return (
        None
        if value is None or (isinstance(value, float) and np.isnan(value))
        else str(value)
    )


class LetterGrader:
    """Multiple choice: the first standalone A-D letter versus ``gold``."""

    requires = ("gold",)

    def grade(self, response, query):
        gold = _gold(query)
        if gold is None:
            return float("nan")
        match = re.search(r"\b([ABCD])\b", _plain(response))
        if match is None:
            return float("nan")
        return 1.0 if match.group(1) == gold.strip().upper() else 0.0


class FinalNumberGrader:
    """Free-text numeric answers (GSM8K style): the final number in the
    response versus ``gold``."""

    requires = ("gold",)
    PATTERNS = (
        r"####\s*\$?\s*([-+]?[\d,]*\.?\d+)",
        r"[Aa]nswer\s+is[^0-9\-]{0,12}([-+]?[\d,]*\.?\d+)",
        r"[Aa]nswer:?\s*\$?\s*([-+]?[\d,]*\.?\d+)",
    )

    def grade(self, response, query):
        gold = _gold(query)
        if gold is None:
            return float("nan")
        predicted = self.final_number(response)
        p, g = self.to_num(predicted), self.to_num(gold)
        if p is None or g is None:
            return float("nan")
        return 1.0 if abs(p - g) < 1e-6 else 0.0

    def final_number(self, response):
        response = str(response or "")
        if not response.strip():
            return None
        for pattern in self.PATTERNS:
            hits = re.findall(pattern, response)
            if hits:
                return hits[-1]
        numbers = re.findall(r"[-+]?[\d,]*\.?\d+", response)
        return numbers[-1] if numbers else None

    @staticmethod
    def to_num(text):
        try:
            return float(str(text).replace(",", "").replace("$", "").strip())
        except ValueError:
            return None


class ExactMatchGrader:
    """Normalized string equality (case and surrounding whitespace ignored)."""

    requires = ("gold",)

    def grade(self, response, query):
        gold = _gold(query)
        if gold is None:
            return float("nan")
        return 1.0 if self._norm(response) == self._norm(gold) else 0.0

    @staticmethod
    def _norm(text):
        return " ".join(str(text or "").strip().lower().split())


class PythonExecGrader:
    """Run the response as Python against the query's ``tests`` (a JSON list
    of assert statements) in a subprocess with a timeout.

    The response is untrusted model output: it runs in a separate interpreter
    without network isolation, so only use it on data you trust.
    """

    requires = ("tests",)

    def __init__(self, timeout=10.0):
        self.timeout = timeout

    def grade(self, response, query):
        tests = query.get("tests")
        if tests is None or (isinstance(tests, float) and np.isnan(tests)):
            return float("nan")
        if isinstance(tests, str):
            try:
                tests = json.loads(tests)
            except ValueError:
                return float("nan")
        script = "\n".join(
            [str(response or ""), ""] + [f"assert ({t})" for t in tests]
        )
        try:
            run = subprocess.run(
                [sys.executable, "-I", "-c", script],
                capture_output=True,
                timeout=self.timeout,
            )
        except subprocess.TimeoutExpired:
            return 0.0
        return 1.0 if run.returncode == 0 else 0.0


GRADERS = {
    "letter": LetterGrader,
    "number": FinalNumberGrader,
    "exact": ExactMatchGrader,
    "python": PythonExecGrader,
}


def make_grader(name, **kwargs):
    try:
        return GRADERS[name](**kwargs)
    except KeyError:
        raise ValueError(
            f"unknown grader {name!r}; expected {sorted(GRADERS)}"
        ) from None
