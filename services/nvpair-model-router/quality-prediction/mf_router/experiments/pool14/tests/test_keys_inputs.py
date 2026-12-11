"""Tests of the reference-answer mapping and the request text."""

import unittest

import pandas as pd

from mf_router.experiments.pool14.inputs import input_defects, send_text
from mf_router.experiments.pool14.keys import loose, map_letter, parse_mc_input

INPUT = "Capital of France?\nA) Paris\nB) Rome\nC) Berlin\nD) Madrid\n"


class SendTextTests(unittest.TestCase):
    def test_model_input_is_sent_as_is(self):
        self.assertEqual(send_text("mmlu", "['x']", "the input"), "the input")

    def test_gsm8k_question_is_appended_to_the_examples(self):
        prompt = repr(["Examples:\n1 + 1 = 2\n", "2 + 2 = ?"])
        self.assertEqual(
            send_text("gsm8k", prompt, "Examples:\n1 + 1 = 2\n"),
            "Examples:\n1 + 1 = 2\nQuestion: 2 + 2 = ?\nAnswer:",
        )

    def test_input_defects(self):
        queries = pd.DataFrame(
            [
                {
                    "sample_id": "a",
                    "prompt": repr(["text"]),
                    "model_input": "text",
                },
                {
                    "sample_id": "b",
                    "prompt": repr(["text"]),
                    "model_input": "other",
                },
            ]
        )
        self.assertEqual(input_defects(queries, "mmlu"), ["b"])
        gsm = pd.DataFrame(
            [
                {
                    "sample_id": "c",
                    "prompt": repr(["block", "q"]),
                    "model_input": "block",
                }
            ]
        )
        self.assertEqual(input_defects(gsm, "gsm8k"), [])


class ParseTests(unittest.TestCase):
    def test_question_and_options(self):
        question, options = parse_mc_input(
            INPUT + "Print only the letter of the correct answer."
        )
        self.assertEqual(question, "Capital of France?")
        self.assertEqual(options["A"], "Paris")
        self.assertEqual(options["D"], "Madrid")

    def test_without_options(self):
        self.assertEqual(parse_mc_input("no options here"), (None, None))

    def test_loose_key(self):
        self.assertEqual(loose("  Héllo, World!  "), "hllo world")


class MapLetterTests(unittest.TestCase):
    def test_exact(self):
        options = {"A": "Paris", "B": "Rome"}
        self.assertEqual(map_letter(options, ["Rome"]), ("B", "exact"))

    def test_case_and_whitespace(self):
        options = {"A": "rome", "B": "paris"}
        self.assertEqual(map_letter(options, ["  Rome "]), ("A", "case"))

    def test_sign_is_never_dropped(self):
        self.assertEqual(
            map_letter({"A": "-5", "B": "5"}, ["5"]), ("B", "exact")
        )

    def test_alphanumeric(self):
        options = {"A": "foo-bar", "B": "baz"}
        self.assertEqual(map_letter(options, ["foo bar"]), ("A", "alnum"))

    def test_ambiguous(self):
        options = {"A": "x-y", "B": "x y"}
        self.assertEqual(map_letter(options, ["x_y"]), (None, "ambiguous:AB"))

    def test_long_containment(self):
        options = {"A": "the powerhouse of the cell indeed", "B": "Ribosome"}
        self.assertEqual(
            map_letter(options, ["powerhouse of the cell"]), ("A", "contains")
        )

    def test_no_match(self):
        options = {"A": "Paris", "B": "Rome"}
        self.assertEqual(map_letter(options, ["Berlin"]), (None, "no_gold"))
        self.assertEqual(map_letter(options, []), (None, "no_gold"))
        self.assertEqual(map_letter(options, ["ca"]), (None, "no_gold"))


if __name__ == "__main__":
    unittest.main()
