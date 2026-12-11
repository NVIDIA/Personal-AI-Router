"""Tests of the frozen grading rules of the pool-14 experiment."""

import math
import unittest
from unittest import mock

import pandas as pd

from mf_router.experiments.pool14 import grading
from mf_router.experiments.pool14.grading import (
    Gold,
    code_candidates,
    extract_letter,
    final_number,
    grade_number,
    grade_python,
    grade_reasoned,
    to_number,
    variants,
)
from mf_router.experiments.pool14.keys import GOLD_COLUMNS

CODE = "```python\ndef is_odd(n):\n    return n % 2 == 1\n```"
TESTS = ["assert is_odd(3) == True", "assert is_odd(4) == False"]
ROWS = [
    ("q1", "B", "ok", "", "", ""),
    ("q2", None, "no_gold", "", "", ""),
    ("q3", "", "ok", "", '["assert is_odd(3) == True"]', "[]"),
]


class LetterTests(unittest.TestCase):
    def test_first_standalone_letter(self):
        self.assertEqual(extract_letter("The answer is B."), "B")
        self.assertEqual(extract_letter("D) a triangle"), "D")

    def test_no_letter(self):
        self.assertIsNone(extract_letter("Paris is the capital."))
        self.assertIsNone(extract_letter(""))

    def test_legacy_list_response(self):
        self.assertEqual(extract_letter("['B']"), "B")


class NumberTests(unittest.TestCase):
    def test_final_number_patterns(self):
        self.assertEqual(final_number("#### 42"), "42")
        self.assertEqual(final_number("So the answer is 1,234."), "1,234")
        self.assertEqual(final_number("5 minus 3 leaves 2"), "2")
        self.assertIsNone(final_number("   "))

    def test_to_number(self):
        self.assertEqual(to_number("1,234"), 1234.0)
        self.assertIsNone(to_number("twelve"))

    def test_grade_number(self):
        self.assertEqual(grade_number("#### 72", "72"), 1.0)
        self.assertEqual(grade_number("#### 71", "72"), 0.0)
        self.assertEqual(grade_number("no number here", "72"), 0.0)
        self.assertTrue(math.isnan(grade_number("x", None)))


class PythonTests(unittest.TestCase):
    def test_candidates_keep_fence_order(self):
        text = "```python\nA = 1\n```\ntext\n```python\nB = 2\n```"
        self.assertEqual(
            code_candidates(text), ["A = 1\nB = 2", "B = 2", "A = 1"]
        )

    def test_variants_rename_each_def_once(self):
        code = "def helper():\n    pass\n\ndef solve():\n    pass\n"
        renamed = variants(code, "is_odd")[1:]
        self.assertEqual(len(renamed), 2)
        self.assertIn("def is_odd():", renamed[0])
        self.assertIn("def solve():", renamed[0])
        self.assertIn("def helper():", renamed[1])
        self.assertEqual(variants(code, "helper"), [code])

    def test_pass(self):
        self.assertEqual(grade_python(CODE, TESTS), (1.0, "pass"))

    def test_pass_after_rename(self):
        code = CODE.replace("is_odd", "check_odd")
        self.assertEqual(grade_python(code, TESTS), (1.0, "pass"))

    def test_wrong_code(self):
        code = CODE.replace("n % 2 == 1", "True")
        self.assertEqual(grade_python(code, TESTS)[1], "exec_fail")

    def test_no_code(self):
        self.assertEqual(
            grade_python("I cannot help.", TESTS), (0.0, "no_code")
        )

    def test_timeout_is_reported(self):
        endless = "```python\nwhile True:\n    pass\n```\n"
        with mock.patch.object(grading, "MBPP_TIMEOUT_S", 1):
            self.assertEqual(grade_python(endless, TESTS), (0.0, "timeout"))


class GoldTests(unittest.TestCase):
    def setUp(self):
        self.gold = Gold(pd.DataFrame(ROWS, columns=GOLD_COLUMNS))

    def test_letter_grade(self):
        self.assertEqual(self.gold.grade("q1", "mmlu", "B"), 1.0)
        self.assertEqual(self.gold.grade("q1", "mmlu", "C"), 0.0)

    def test_missing_reference_is_nan(self):
        self.assertTrue(math.isnan(self.gold.grade("q2", "mmlu", "B")))
        self.assertTrue(math.isnan(self.gold.grade("q9", "mmlu", "B")))
        value, reason = grade_reasoned("mmlu", "B", None)
        self.assertTrue(math.isnan(value))
        self.assertEqual(reason, "no_gold")

    def test_python_grade(self):
        self.assertEqual(self.gold.grade("q3", "mbpp", CODE), 1.0)
        self.assertEqual(self.gold.grade("q3", "mbpp", "no code"), 0.0)


if __name__ == "__main__":
    unittest.main()
