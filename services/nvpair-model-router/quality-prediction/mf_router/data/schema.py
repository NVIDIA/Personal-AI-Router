"""Column names and validation of the two data tables.

``queries``: one row per prompt.

- ``sample_id`` (str, unique), ``dataset`` (str), ``prompt`` (str, the text MF
  embeds), optional ``model_input`` (text sent to the models; defaults to
  ``prompt``) and ``gold`` (reference answer for grading).

``executions``: one row per (query, model) run that actually happened.

- ``sample_id``, ``model_name``, ``response`` (str), ``correct`` (0.0 / 1.0),
  ``prompt_tokens``, ``completion_tokens``, ``cost_usd``, ``prefill_tps``,
  ``decode_tps``, ``ttft_s``, ``e2e_s`` (all nullable), ``error`` (str, ""
  when fine), ``collected_at``, ``endpoint``, ``gen_config``.

Missing (query, model) pairs simply have no row.
"""

from ..errors import DataError

QUERY_COLUMNS = ("sample_id", "dataset", "prompt")
QUERY_OPTIONAL = ("gold", "model_input")
EXECUTION_COLUMNS = (
    "sample_id",
    "model_name",
    "response",
    "correct",
    "prompt_tokens",
    "completion_tokens",
    "cost_usd",
    "prefill_tps",
    "decode_tps",
    "ttft_s",
    "e2e_s",
    "error",
    "collected_at",
    "endpoint",
    "gen_config",
)


def validate_queries(queries):
    _require_columns(queries, QUERY_COLUMNS, "queries")
    if queries["sample_id"].isna().any() or queries["prompt"].isna().any():
        raise DataError("queries: sample_id and prompt must not be null")
    if not queries["prompt"].map(lambda value: isinstance(value, str)).all():
        raise DataError("queries: prompt must contain strings")
    duplicated = queries["sample_id"].duplicated()
    if duplicated.any():
        ids = queries.loc[duplicated, "sample_id"].head().tolist()
        raise DataError(f"queries: duplicate sample_id {ids}")


def validate_executions(executions):
    _require_columns(executions, EXECUTION_COLUMNS, "executions")
    duplicated = executions.duplicated(subset=["sample_id", "model_name"])
    if duplicated.any():
        raise DataError("executions: duplicate (sample_id, model_name) rows")
    correct = executions["correct"].dropna()
    if not correct.isin([0.0, 1.0]).all():
        raise DataError("executions: correct must be 0.0, 1.0 or null")


def _require_columns(frame, columns, name):
    missing = [column for column in columns if column not in frame.columns]
    if missing:
        raise DataError(f"{name}: missing columns {missing}")
